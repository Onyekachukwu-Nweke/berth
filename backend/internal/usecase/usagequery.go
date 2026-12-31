package usecase

// Reading usage back: the history of one deployment over a time range, and a
// live view that reads its containers every second while someone watches.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// ErrUnknownUsageRange is returned for a range that isn't one of UsageRanges.
var ErrUnknownUsageRange = errors.New("unknown usage range")

// UsageBucket is one stored row: what one service used in one bucket.
type UsageBucket struct {
	Service        string
	Bucket         time.Time
	Seconds        float64
	CPUSeconds     float64
	CPUPeak        float64
	MemByteSeconds float64
	MemPeak        int64
	MemLimit       int64
}

// UsageSeriesReader reads one deployment's buckets at one level, oldest first.
type UsageSeriesReader interface {
	UsageSeries(ctx context.Context, deploymentID string, res UsageResolution, from time.Time) ([]UsageBucket, error)
}

// ContainerUsageWatcher reads one deployment's container counters about every
// second, calling each with every reading, until ctx ends or the connection
// fails.
type ContainerUsageWatcher interface {
	WatchUsage(ctx context.Context, t SSHTarget, deploymentID string, each func(UsageReading)) error
}

// usageRange is a span a chart can show and the level it reads.
type usageRange struct {
	span time.Duration
	res  UsageResolution
	step time.Duration
}

// usageRanges are the spans offered, each read at a level that gives a few
// hundred points at most.
var usageRanges = map[string]usageRange{
	"1h":  {time.Hour, UsageRaw, 15 * time.Second},
	"24h": {24 * time.Hour, UsageMinute, time.Minute},
	"7d":  {7 * 24 * time.Hour, UsageHour, time.Hour},
	"30d": {30 * 24 * time.Hour, UsageHour, time.Hour},
}

// UsageSample is what one service used over one bucket.
type UsageSample struct {
	At time.Time `json:"t"`
	// CPU is the average number of busy cores over the bucket; CPUPeak the most
	// over any one reading in it.
	CPU     float64 `json:"cpu"`
	CPUPeak float64 `json:"cpuPeak"`
	// Mem is the average memory in use over the bucket, in bytes; MemPeak the
	// most at any reading.
	Mem      float64 `json:"mem"`
	MemPeak  int64   `json:"memPeak"`
	MemLimit int64   `json:"memLimit"`
}

// ServiceUsage is one service's samples, oldest first.
type ServiceUsage struct {
	Service string        `json:"service"`
	Samples []UsageSample `json:"samples"`
}

// UsageReport is one deployment's usage over a range.
type UsageReport struct {
	Range string    `json:"range"`
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	// Step is the bucket width in seconds. A gap between samples wider than a
	// couple of steps is time nothing was recorded.
	Step     int            `json:"step"`
	Services []ServiceUsage `json:"services"`
}

// Usage returns a deployment's usage over rng, one of the keys of usageRanges.
func (s *UsageService) Usage(ctx context.Context, owner, repo, environment, rng string) (UsageReport, error) {
	r, ok := usageRanges[rng]
	if !ok {
		return UsageReport{}, ErrUnknownUsageRange
	}
	dep, err := s.deployment(owner, repo, environment)
	if err != nil {
		return UsageReport{}, err
	}
	to := s.now().UTC()
	from := r.res.Bucket(to.Add(-r.span))
	buckets, err := s.store.UsageSeries(ctx, dep.DeploymentID, r.res, from)
	if err != nil {
		return UsageReport{}, fmt.Errorf("read usage: %w", err)
	}
	return UsageReport{Range: rng, From: from, To: to, Step: int(r.step.Seconds()), Services: groupUsage(buckets)}, nil
}

// groupUsage turns stored rows into one series per service, by service name.
func groupUsage(buckets []UsageBucket) []ServiceUsage {
	by := map[string]*ServiceUsage{}
	for _, b := range buckets {
		if b.Seconds <= 0 {
			continue
		}
		su := by[b.Service]
		if su == nil {
			su = &ServiceUsage{Service: b.Service, Samples: []UsageSample{}}
			by[b.Service] = su
		}
		su.Samples = append(su.Samples, UsageSample{
			At:       b.Bucket.UTC(),
			CPU:      b.CPUSeconds / b.Seconds,
			CPUPeak:  b.CPUPeak,
			Mem:      b.MemByteSeconds / b.Seconds,
			MemPeak:  b.MemPeak,
			MemLimit: b.MemLimit,
		})
	}
	out := make([]ServiceUsage, 0, len(by))
	for _, su := range by {
		sort.Slice(su.Samples, func(i, j int) bool { return su.Samples[i].At.Before(su.Samples[j].At) })
		out = append(out, *su)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

// LiveService is what one service is using right now.
type LiveService struct {
	Service  string  `json:"service"`
	CPU      float64 `json:"cpu"`
	Mem      int64   `json:"mem"`
	MemLimit int64   `json:"memLimit"`
}

// LiveUsage is one live reading of a deployment.
type LiveUsage struct {
	At       time.Time     `json:"t"`
	Services []LiveService `json:"services"`
}

// liveMaxGap is the longest gap between two live readings that still becomes a
// point; a reading arrives about every second.
const liveMaxGap = 10

// Live reads the deployment's containers about every second and calls each with
// what every service used since the reading before, until ctx ends or the
// connection fails. The first reading only sets the baseline.
func (s *UsageService) Live(ctx context.Context, owner, repo, environment string, each func(LiveUsage)) error {
	dep, err := s.deployment(owner, repo, environment)
	if err != nil {
		return err
	}
	server, err := s.servers.Get(dep.ServerID)
	if err != nil {
		return err
	}
	if server.Status != StatusReady {
		return fmt.Errorf("server must be set up before reading usage")
	}
	target, err := s.target(server)
	if err != nil {
		return err
	}
	var prev *UsageReading
	return s.reader.WatchUsage(ctx, target, dep.DeploymentID, func(cur UsageReading) {
		if prev != nil {
			// An empty list means no container of the deployment is running.
			at := s.now().UTC()
			points := usagePoints(*prev, cur, at, liveMaxGap)
			live := LiveUsage{At: at, Services: make([]LiveService, 0, len(points))}
			for _, p := range points {
				live.Services = append(live.Services, LiveService{
					Service:  p.Service,
					CPU:      p.CPUSeconds / p.Seconds,
					Mem:      int64(min(p.MemBytes, 1<<62)),
					MemLimit: int64(min(p.MemLimit, 1<<62)),
				})
			}
			each(live)
		}
		prev = &cur
	})
}

// deployment finds a tracked deployment by its identity.
func (s *UsageService) deployment(owner, repo, environment string) (Deployment, error) {
	deps, err := s.deployments.List()
	if err != nil {
		return Deployment{}, fmt.Errorf("list deployments: %w", err)
	}
	for _, d := range deps {
		if d.Owner == owner && d.Repo == repo && d.Environment == environment {
			if d.DeploymentID == "" {
				d.DeploymentID = DeriveDeploymentID(d.Owner, d.Repo, d.Environment)
			}
			return d, nil
		}
	}
	return Deployment{}, ErrDeploymentNotFound
}
