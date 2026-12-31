package usecase

// Per-container CPU and memory usage. Every interval berth reads each ready
// server's container counters over SSH, turns the change since the last reading
// into the CPU time and memory each deployment's services used, and adds that to
// four levels of detail: every reading, per minute, per hour and per day.

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ContainerReading is one running container's usage counters at one moment.
type ContainerReading struct {
	ID           string
	DeploymentID string
	// Service is the compose service, or the container name for a deployment
	// run without compose.
	Service string
	// CPUMicros is the CPU time the container has used since it started. It only
	// grows, so the difference between two readings is exactly the CPU time used
	// in between, however short a spike was.
	CPUMicros uint64
	// MemBytes is the memory in use, without the file cache the kernel can drop.
	MemBytes uint64
	// MemLimit is the container's memory limit; 0 when it has none.
	MemLimit uint64
}

// UsageReading is one read of a server: its own clock and its berth containers.
type UsageReading struct {
	// Uptime is the server's seconds since boot. The time between two readings
	// is measured with it rather than with berth's clock, so a slow SSH
	// connection doesn't stretch or squeeze an interval.
	Uptime     float64
	Containers []ContainerReading
}

// ContainerUsageReader reads a server's container usage counters over SSH.
type ContainerUsageReader interface {
	ContainerUsage(ctx context.Context, t SSHTarget) (UsageReading, error)
}

// UsagePoint is what one deployment service used over one interval.
type UsagePoint struct {
	DeploymentID string
	Service      string
	// At is when the interval ended.
	At time.Time
	// Seconds is how long the interval was.
	Seconds float64
	// CPUSeconds is the CPU time used in the interval. CPUSeconds/Seconds is
	// how many cores were busy on average.
	CPUSeconds float64
	// MemBytes is the memory in use when the interval ended.
	MemBytes uint64
	// MemLimit is the summed limit of the service's containers; 0 when any of
	// them has none.
	MemLimit uint64
}

// UsageResolution is one level of detail usage is kept at.
type UsageResolution string

// The levels of detail: every reading, then per minute, hour and UTC day.
const (
	UsageRaw    UsageResolution = "raw"
	UsageMinute UsageResolution = "minute"
	UsageHour   UsageResolution = "hour"
	UsageDay    UsageResolution = "day"
)

// UsageResolutions lists every level, finest first.
var UsageResolutions = []UsageResolution{UsageRaw, UsageMinute, UsageHour, UsageDay}

// usageRetention is how long each level is kept. Days are kept for good.
var usageRetention = map[UsageResolution]time.Duration{
	UsageRaw:    24 * time.Hour,
	UsageMinute: 7 * 24 * time.Hour,
	UsageHour:   90 * 24 * time.Hour,
}

// Bucket is the start of the bucket t falls in, in UTC. A raw reading is its
// own bucket.
func (r UsageResolution) Bucket(t time.Time) time.Time {
	t = t.UTC()
	switch r {
	case UsageMinute:
		return t.Truncate(time.Minute)
	case UsageHour:
		return t.Truncate(time.Hour)
	case UsageDay:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	default:
		return t
	}
}

// UsageRecorder adds usage points to every level of detail.
type UsageRecorder interface {
	RecordUsage(ctx context.Context, points []UsagePoint) error
}

// UsagePruner deletes each level's buckets older than its cutoff.
type UsagePruner interface {
	PruneUsage(ctx context.Context, before map[UsageResolution]time.Time) error
}

// UsageStore keeps usage points and reads them back.
type UsageStore interface {
	UsageRecorder
	UsagePruner
	UsageSeriesReader
	UsageDaysReader
}

// ContainerUsageSource reads container counters once, or every second.
type ContainerUsageSource interface {
	ContainerUsageReader
	ContainerUsageWatcher
}

// usagePruneEvery is how often old buckets are deleted.
const usagePruneEvery = time.Hour

// UsageService collects container usage from every ready server.
type UsageService struct {
	servers     ServerStore
	deployments DeploymentLookup
	vault       SecretVault
	reader      ContainerUsageSource
	store       UsageStore
	log         *slog.Logger
	now         func() time.Time

	mu        sync.Mutex
	last      map[string]UsageReading // by server id
	lastPrune time.Time
}

// NewUsageService wires the service to its ports.
func NewUsageService(servers ServerStore, deployments DeploymentLookup, vault SecretVault, reader ContainerUsageSource, store UsageStore, log *slog.Logger) *UsageService {
	return &UsageService{servers: servers, deployments: deployments, vault: vault, reader: reader, store: store, log: log, now: time.Now, last: map[string]UsageReading{}}
}

// Run collects every interval until ctx ends.
func (s *UsageService) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.collect(ctx, interval)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// collect reads every ready server at once, records what was used since the
// last reading, and now and then deletes buckets past their retention. A server
// that can't be read is logged and skipped; the others are still recorded.
func (s *UsageService) collect(ctx context.Context, interval time.Duration) {
	servers, err := s.servers.List()
	if err != nil {
		s.log.Warn("usage: list servers", "err", err)
		return
	}

	// Each read gets most of an interval, so a hung server can't hold up the
	// next round.
	timeout := interval * 4 / 5
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	// Readings further apart than this are not turned into a point: berth was
	// down or the server unreachable, and one point spanning the gap would put
	// all of it in a single bucket.
	maxGap := (4 * interval).Seconds()

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		points []UsagePoint
		ready  = map[string]bool{}
	)
	for _, server := range servers {
		if server.Status != StatusReady {
			continue
		}
		ready[server.ID] = true
		wg.Add(1)
		go func(server Server) {
			defer wg.Done()
			cur, err := s.read(ctx, server, timeout)
			if err != nil {
				s.log.Warn("usage: read server", "server", server.ID, "err", err)
				return
			}
			at := s.now()
			s.mu.Lock()
			prev, seen := s.last[server.ID]
			s.last[server.ID] = cur
			s.mu.Unlock()
			if !seen {
				return
			}
			got := usagePoints(prev, cur, at, maxGap)
			mu.Lock()
			points = append(points, got...)
			mu.Unlock()
		}(server)
	}
	wg.Wait()

	s.mu.Lock()
	for id := range s.last {
		if !ready[id] {
			delete(s.last, id)
		}
	}
	s.mu.Unlock()

	if len(points) > 0 {
		if err := s.store.RecordUsage(ctx, points); err != nil {
			s.log.Warn("usage: record", "points", len(points), "err", err)
		}
	}
	s.prune(ctx)
}

// read connects to a server and reads its container counters.
func (s *UsageService) read(ctx context.Context, server Server, timeout time.Duration) (UsageReading, error) {
	target, err := s.target(server)
	if err != nil {
		return UsageReading{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.reader.ContainerUsage(ctx, target)
}

// target is how berth connects to a server.
func (s *UsageService) target(server Server) (SSHTarget, error) {
	key, err := s.vault.LoadSecret(privateKeyKey(server.ID))
	if err != nil {
		return SSHTarget{}, fmt.Errorf("load server key: %w", err)
	}
	return SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}, nil
}

// prune deletes buckets past their retention, at most once per usagePruneEvery.
func (s *UsageService) prune(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	due := now.Sub(s.lastPrune) >= usagePruneEvery
	if due {
		s.lastPrune = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	before := map[UsageResolution]time.Time{}
	for res, keep := range usageRetention {
		before[res] = now.Add(-keep)
	}
	if err := s.store.PruneUsage(ctx, before); err != nil {
		s.log.Warn("usage: prune", "err", err)
	}
}

// usagePoints turns two readings of one server into one point per deployment
// service. A container counts only when it was in both readings and its counter
// didn't go backwards (it restarted), so every CPU second recorded was really
// used inside the interval. Readings that aren't in order, or are more than
// maxGap seconds apart, give nothing.
func usagePoints(prev, cur UsageReading, at time.Time, maxGap float64) []UsagePoint {
	elapsed := cur.Uptime - prev.Uptime
	if elapsed <= 0 || elapsed > maxGap {
		return nil
	}
	before := make(map[string]uint64, len(prev.Containers))
	for _, c := range prev.Containers {
		before[c.ID] = c.CPUMicros
	}

	type key struct{ deployment, service string }
	sums := map[key]*UsagePoint{}
	unlimited := map[key]bool{}
	for _, c := range cur.Containers {
		was, ok := before[c.ID]
		if !ok || c.CPUMicros < was || c.DeploymentID == "" {
			continue
		}
		k := key{c.DeploymentID, c.Service}
		p := sums[k]
		if p == nil {
			p = &UsagePoint{DeploymentID: c.DeploymentID, Service: c.Service, At: at, Seconds: elapsed}
			sums[k] = p
		}
		p.CPUSeconds += float64(c.CPUMicros-was) / 1e6
		p.MemBytes += c.MemBytes
		p.MemLimit += c.MemLimit
		if c.MemLimit == 0 {
			unlimited[k] = true
		}
	}

	out := make([]UsagePoint, 0, len(sums))
	for k, p := range sums {
		if unlimited[k] {
			p.MemLimit = 0
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DeploymentID != out[j].DeploymentID {
			return out[i].DeploymentID < out[j].DeploymentID
		}
		return out[i].Service < out[j].Service
	})
	return out
}
