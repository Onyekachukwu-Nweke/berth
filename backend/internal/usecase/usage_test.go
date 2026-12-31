package usecase

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestUsagePoints_CPUTimeAndMemoryPerService(t *testing.T) {
	at := time.Date(2026, 12, 31, 10, 0, 15, 0, time.UTC)
	prev := UsageReading{Uptime: 1000, Containers: []ContainerReading{
		{ID: "a1", DeploymentID: "shop-prod", Service: "web", CPUMicros: 1_000_000},
		{ID: "a2", DeploymentID: "shop-prod", Service: "web", CPUMicros: 5_000_000},
		{ID: "b1", DeploymentID: "shop-prod", Service: "db", CPUMicros: 0},
	}}
	cur := UsageReading{Uptime: 1015, Containers: []ContainerReading{
		// Two replicas of web: CPU and memory add up.
		{ID: "a1", DeploymentID: "shop-prod", Service: "web", CPUMicros: 4_000_000, MemBytes: 100 << 20, MemLimit: 512 << 20},
		{ID: "a2", DeploymentID: "shop-prod", Service: "web", CPUMicros: 8_000_000, MemBytes: 50 << 20, MemLimit: 512 << 20},
		// db has no limit.
		{ID: "b1", DeploymentID: "shop-prod", Service: "db", CPUMicros: 1_500_000, MemBytes: 300 << 20},
	}}

	got := usagePoints(prev, cur, at, 60)
	if len(got) != 2 {
		t.Fatalf("got %d points, want 2: %+v", len(got), got)
	}
	db, web := got[0], got[1]
	if db.Service != "db" || web.Service != "web" {
		t.Fatalf("services = %q, %q", db.Service, web.Service)
	}
	if !near(web.CPUSeconds, 6) || !near(web.Seconds, 15) || web.MemBytes != 150<<20 || web.MemLimit != 1024<<20 {
		t.Errorf("web = %+v", web)
	}
	if !near(db.CPUSeconds, 1.5) || db.MemBytes != 300<<20 || db.MemLimit != 0 {
		t.Errorf("db = %+v", db)
	}
	if !web.At.Equal(at) {
		t.Errorf("At = %v", web.At)
	}
}

func TestUsagePoints_SkipsWhatCannotBeMeasured(t *testing.T) {
	at := time.Now()
	prev := UsageReading{Uptime: 1000, Containers: []ContainerReading{
		{ID: "old", DeploymentID: "d", Service: "web", CPUMicros: 9_000_000},
		{ID: "restarted", DeploymentID: "d", Service: "worker", CPUMicros: 9_000_000},
	}}
	cur := UsageReading{Uptime: 1015, Containers: []ContainerReading{
		// Started after the last reading: no baseline yet.
		{ID: "new", DeploymentID: "d", Service: "web", CPUMicros: 1_000_000, MemBytes: 1},
		// Counter went backwards: the container restarted.
		{ID: "restarted", DeploymentID: "d", Service: "worker", CPUMicros: 10, MemBytes: 1},
	}}
	if got := usagePoints(prev, cur, at, 60); len(got) != 0 {
		t.Errorf("got %+v, want nothing", got)
	}

	same := UsageReading{Uptime: 1015, Containers: prev.Containers}
	cases := map[string]UsageReading{
		"server rebooted": {Uptime: 5, Containers: prev.Containers},
		"same moment":     {Uptime: 1000, Containers: prev.Containers},
		"too far apart":   {Uptime: 1061, Containers: prev.Containers},
	}
	for name, c := range cases {
		if got := usagePoints(prev, c, at, 60); len(got) != 0 {
			t.Errorf("%s: got %+v, want nothing", name, got)
		}
	}
	if got := usagePoints(prev, same, at, 60); len(got) != 2 {
		t.Errorf("idle containers should still give points (0 CPU): %+v", got)
	}
}

func TestUsageResolution_Bucket(t *testing.T) {
	lagos := time.FixedZone("WAT", 3600)
	at := time.Date(2026, 12, 31, 0, 30, 45, 500, lagos) // 23:30:45 on the 30th in UTC
	want := map[UsageResolution]time.Time{
		UsageRaw:    time.Date(2026, 12, 30, 23, 30, 45, 500, time.UTC),
		UsageMinute: time.Date(2026, 12, 30, 23, 30, 0, 0, time.UTC),
		UsageHour:   time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC),
		UsageDay:    time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC),
	}
	for res, w := range want {
		if got := res.Bucket(at); !got.Equal(w) || got.Location() != time.UTC {
			t.Errorf("%s: Bucket = %v, want %v", res, got, w)
		}
	}
}

type fakeUsageReader struct {
	mu       sync.Mutex
	readings map[string][]UsageReading // by host, consumed in order
	fail     map[string]bool
	targets  []SSHTarget
}

func (f *fakeUsageReader) ContainerUsage(_ context.Context, t SSHTarget) (UsageReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets = append(f.targets, t)
	if f.fail[t.Host] {
		return UsageReading{}, errors.New("unreachable")
	}
	rs := f.readings[t.Host]
	if len(rs) == 0 {
		return UsageReading{}, errors.New("no reading")
	}
	f.readings[t.Host] = rs[1:]
	return rs[0], nil
}

type fakeUsageStore struct {
	points []UsagePoint
	pruned []map[UsageResolution]time.Time
}

func (f *fakeUsageStore) RecordUsage(_ context.Context, p []UsagePoint) error {
	f.points = append(f.points, p...)
	return nil
}

func (f *fakeUsageStore) PruneUsage(_ context.Context, before map[UsageResolution]time.Time) error {
	f.pruned = append(f.pruned, before)
	return nil
}

func reading(uptime float64, cpu uint64) UsageReading {
	return UsageReading{Uptime: uptime, Containers: []ContainerReading{{ID: "c", DeploymentID: "d", Service: "web", CPUMicros: cpu, MemBytes: 64 << 20}}}
}

func TestUsageService_CollectsReadyServersAndPrunes(t *testing.T) {
	servers, vault := newMemServerStore(), newFakeVault()
	_ = servers.Save(Server{ID: "s1", IP: "10.0.0.1", SSHPort: 22, Status: StatusReady, Fingerprint: "fp"})
	_ = servers.Save(Server{ID: "s2", IP: "10.0.0.2", SSHPort: 22, Status: StatusReady})
	_ = servers.Save(Server{ID: "s3", IP: "10.0.0.3", SSHPort: 22, Status: StatusProbed})
	_ = vault.SaveSecret(privateKeyKey("s1"), "key-1")

	reader := &fakeUsageReader{
		readings: map[string][]UsageReading{"10.0.0.1": {reading(100, 0), reading(115, 3_000_000)}},
		fail:     map[string]bool{"10.0.0.2": true},
	}
	store := &fakeUsageStore{}
	svc := NewUsageService(servers, vault, reader, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	// First round only sets the baseline.
	svc.collect(context.Background(), 15*time.Second)
	if len(store.points) != 0 {
		t.Fatalf("first round recorded %+v", store.points)
	}
	if len(store.pruned) != 1 {
		t.Fatalf("prune ran %d times on the first round, want 1", len(store.pruned))
	}
	if got := store.pruned[0][UsageRaw]; !got.Equal(now.Add(-24 * time.Hour)) {
		t.Errorf("raw cutoff = %v", got)
	}
	if _, ok := store.pruned[0][UsageDay]; ok {
		t.Error("days must be kept for good")
	}

	now = now.Add(15 * time.Second)
	svc.collect(context.Background(), 15*time.Second)
	if len(store.points) != 1 {
		t.Fatalf("second round recorded %+v", store.points)
	}
	p := store.points[0]
	if p.DeploymentID != "d" || !near(p.CPUSeconds, 3) || !near(p.Seconds, 15) || !p.At.Equal(now) {
		t.Errorf("point = %+v", p)
	}
	if len(store.pruned) != 1 {
		t.Errorf("pruned again within the hour")
	}

	for _, tg := range reader.targets {
		if tg.Host == "10.0.0.3" {
			t.Error("read a server that isn't set up")
		}
		if tg.Host == "10.0.0.1" && (tg.User != BootstrapUser || tg.PrivateKey != "key-1" || tg.Fingerprint != "fp") {
			t.Errorf("target = %+v", tg)
		}
	}
}

func TestUsageService_ForgetsRemovedServers(t *testing.T) {
	servers, vault := newMemServerStore(), newFakeVault()
	_ = servers.Save(Server{ID: "s1", IP: "10.0.0.1", Status: StatusReady})
	reader := &fakeUsageReader{readings: map[string][]UsageReading{"10.0.0.1": {reading(100, 0)}}}
	svc := NewUsageService(servers, vault, reader, &fakeUsageStore{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	svc.collect(context.Background(), 15*time.Second)
	if _, ok := svc.last["s1"]; !ok {
		t.Fatal("baseline not kept")
	}
	_ = servers.Delete("s1")
	svc.collect(context.Background(), 15*time.Second)
	if _, ok := svc.last["s1"]; ok {
		t.Error("baseline of a removed server was kept")
	}
}
