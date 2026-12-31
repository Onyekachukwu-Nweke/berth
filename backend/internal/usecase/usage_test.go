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
	watched  string
}

func (f *fakeUsageReader) WatchUsage(_ context.Context, t SSHTarget, id string, each func(UsageReading)) error {
	f.mu.Lock()
	f.targets = append(f.targets, t)
	f.watched = id
	rs := f.readings[t.Host]
	f.mu.Unlock()
	for _, r := range rs {
		each(r)
	}
	return nil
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
	points  []UsagePoint
	pruned  []map[UsageResolution]time.Time
	buckets []UsageBucket
	days    []DayUsage
	daysAsk struct {
		deploymentID string
		from, to     time.Time
	}
	asked struct {
		deploymentID string
		res          UsageResolution
		from         time.Time
	}
}

func (f *fakeUsageStore) UsageDays(_ context.Context, id string, from, to time.Time) ([]DayUsage, error) {
	f.daysAsk.deploymentID, f.daysAsk.from, f.daysAsk.to = id, from, to
	return f.days, nil
}

func (f *fakeUsageStore) UsageSeries(_ context.Context, id string, res UsageResolution, from time.Time) ([]UsageBucket, error) {
	f.asked.deploymentID, f.asked.res, f.asked.from = id, res, from
	return f.buckets, nil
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
	svc := NewUsageService(servers, listDeployments(nil), vault, reader, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	svc := NewUsageService(servers, listDeployments(nil), vault, reader, &fakeUsageStore{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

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

func TestUsageService_ReportReadsTheRightLevel(t *testing.T) {
	deps := listDeployments{{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "acme-shop-production", ServerID: "s1"}}
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	store := &fakeUsageStore{buckets: []UsageBucket{
		{Service: "web", Bucket: at.Add(time.Minute), Seconds: 60, CPUSeconds: 30, CPUPeak: 0.9, MemByteSeconds: 60 * 100, MemPeak: 150, MemLimit: 512},
		{Service: "db", Bucket: at, Seconds: 60, CPUSeconds: 6, MemByteSeconds: 60 * 300, MemPeak: 300},
		{Service: "web", Bucket: at, Seconds: 30, CPUSeconds: 15, MemByteSeconds: 30 * 80, MemPeak: 90},
		{Service: "web", Bucket: at.Add(2 * time.Minute)}, // covers no time: dropped
	}}
	svc := NewUsageService(newMemServerStore(), deps, newFakeVault(), &fakeUsageReader{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Date(2026, 12, 31, 12, 34, 56, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rep, err := svc.Usage(context.Background(), "acme", "shop", "production", "24h")
	if err != nil {
		t.Fatal(err)
	}
	if store.asked.deploymentID != "acme-shop-production" || store.asked.res != UsageMinute || !store.asked.from.Equal(time.Date(2026, 12, 30, 12, 34, 0, 0, time.UTC)) {
		t.Errorf("asked = %+v", store.asked)
	}
	if rep.Step != 60 || rep.Range != "24h" || !rep.To.Equal(now) {
		t.Errorf("report = %+v", rep)
	}
	if len(rep.Services) != 2 || rep.Services[0].Service != "db" || rep.Services[1].Service != "web" {
		t.Fatalf("services = %+v", rep.Services)
	}
	web := rep.Services[1].Samples
	if len(web) != 2 || !web[0].At.Equal(at) || !near(web[0].CPU, 0.5) || !near(web[0].Mem, 80) {
		t.Errorf("web samples = %+v", web)
	}
	if !near(web[1].CPU, 0.5) || web[1].CPUPeak != 0.9 || !near(web[1].Mem, 100) || web[1].MemPeak != 150 || web[1].MemLimit != 512 {
		t.Errorf("web[1] = %+v", web[1])
	}

	for rng, want := range map[string]UsageResolution{"1h": UsageRaw, "7d": UsageHour, "30d": UsageHour} {
		if _, err := svc.Usage(context.Background(), "acme", "shop", "production", rng); err != nil || store.asked.res != want {
			t.Errorf("%s read %s (err %v), want %s", rng, store.asked.res, err, want)
		}
	}
	if _, err := svc.Usage(context.Background(), "acme", "shop", "production", "1y"); !errors.Is(err, ErrUnknownUsageRange) {
		t.Errorf("1y: err = %v", err)
	}
	if _, err := svc.Usage(context.Background(), "acme", "shop", "staging", "1h"); !errors.Is(err, ErrDeploymentNotFound) {
		t.Errorf("unknown deployment: err = %v", err)
	}
}

func TestUsageService_LiveSendsWhatEachServiceUses(t *testing.T) {
	servers, vault := newMemServerStore(), newFakeVault()
	_ = servers.Save(Server{ID: "s1", IP: "10.0.0.1", Status: StatusReady})
	_ = servers.Save(Server{ID: "s2", IP: "10.0.0.2", Status: StatusProbed})
	_ = vault.SaveSecret(privateKeyKey("s1"), "key-1")
	deps := listDeployments{
		{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "acme-shop-production", ServerID: "s1"},
		{Owner: "acme", Repo: "shop", Environment: "staging", DeploymentID: "acme-shop-staging", ServerID: "s2"},
	}
	reader := &fakeUsageReader{readings: map[string][]UsageReading{"10.0.0.1": {
		{Uptime: 100, Containers: []ContainerReading{{ID: "c", DeploymentID: "acme-shop-production", Service: "web", CPUMicros: 0}}},
		{Uptime: 101, Containers: []ContainerReading{{ID: "c", DeploymentID: "acme-shop-production", Service: "web", CPUMicros: 250_000, MemBytes: 64 << 20, MemLimit: 128 << 20}}},
		{Uptime: 102}, // the app stopped
	}}}
	svc := NewUsageService(servers, deps, vault, reader, &fakeUsageStore{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	var got []LiveUsage
	if err := svc.Live(context.Background(), "acme", "shop", "production", func(l LiveUsage) { got = append(got, l) }); err != nil {
		t.Fatal(err)
	}
	if reader.watched != "acme-shop-production" || reader.targets[0].PrivateKey != "key-1" {
		t.Errorf("watched %q with %+v", reader.watched, reader.targets)
	}
	if len(got) != 2 {
		t.Fatalf("got %d live readings, want 2 (first only sets the baseline): %+v", len(got), got)
	}
	if s := got[0].Services; len(s) != 1 || s[0].Service != "web" || !near(s[0].CPU, 0.25) || s[0].Mem != 64<<20 || s[0].MemLimit != 128<<20 {
		t.Errorf("first = %+v", got[0])
	}
	if len(got[1].Services) != 0 {
		t.Errorf("stopped app still reported: %+v", got[1])
	}

	if err := svc.Live(context.Background(), "acme", "shop", "staging", func(LiveUsage) {}); err == nil {
		t.Error("watched a server that isn't set up")
	}
}

func TestUsageService_DailyFillsEveryDayAndTotalsTheMonth(t *testing.T) {
	deps := listDeployments{{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "acme-shop-production"}}
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	store := &fakeUsageStore{days: []DayUsage{
		{DeploymentID: "acme-shop-production", Day: day(2026, 11, 30), CPUSeconds: 3600, MemByteSeconds: 3600 << 30, Seconds: 86400}, // last month
		{DeploymentID: "acme-shop-production", Day: day(2026, 12, 1), CPUSeconds: 1800, MemByteSeconds: 7200 << 30, Seconds: 43200},
		{DeploymentID: "acme-shop-production", Day: day(2026, 12, 3), CPUSeconds: 5400, Seconds: 3600},
	}}
	svc := NewUsageService(newMemServerStore(), deps, newFakeVault(), &fakeUsageReader{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.now = func() time.Time { return time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC) }

	got, err := svc.DailyUsage(context.Background(), "acme", "shop", "production")
	if err != nil {
		t.Fatal(err)
	}
	if store.daysAsk.deploymentID != "acme-shop-production" || !store.daysAsk.from.Equal(day(2026, 11, 4)) || !store.daysAsk.to.Equal(day(2026, 12, 4)) {
		t.Errorf("asked = %+v", store.daysAsk)
	}
	if len(got.Days) != 30 || got.Days[0].Day != "2026-11-04" || got.Days[29].Day != "2026-12-03" {
		t.Fatalf("days = %d, %s … %s", len(got.Days), got.Days[0].Day, got.Days[len(got.Days)-1].Day)
	}
	if d := got.Days[27]; d.Day != "2026-12-01" || !near(d.CPUHours, 0.5) || !near(d.GBHours, 2) || !near(d.MeasuredHours, 12) {
		t.Errorf("Dec 1 = %+v", d)
	}
	if d := got.Days[28]; d.CPUHours != 0 || d.MeasuredHours != 0 {
		t.Errorf("Dec 2 should be empty: %+v", d)
	}
	if got.Month != "2026-12" || !near(got.MonthTotal.CPUHours, 2) || !near(got.MonthTotal.GBHours, 2) || !near(got.MonthTotal.MeasuredHours, 13) {
		t.Errorf("month = %s %+v", got.Month, got.MonthTotal)
	}
}

func TestUsageService_DailyReadsTheWholeMonthOnItsLastDay(t *testing.T) {
	deps := listDeployments{{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "d"}}
	store := &fakeUsageStore{}
	svc := NewUsageService(newMemServerStore(), deps, newFakeVault(), &fakeUsageReader{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.now = func() time.Time { return time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC) }
	if _, err := svc.DailyUsage(context.Background(), "acme", "shop", "production"); err != nil {
		t.Fatal(err)
	}
	// 30 days back is Dec 2; the month total still needs Dec 1.
	if !store.daysAsk.from.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("from = %v", store.daysAsk.from)
	}
}

func TestUsageService_SummaryShowsOnlyWhatThePersonMaySee(t *testing.T) {
	deps := listDeployments{
		{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "acme-shop-production"},
		{Owner: "acme", Repo: "secret", Environment: "production", DeploymentID: "acme-secret-production"},
	}
	day := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	store := &fakeUsageStore{days: []DayUsage{
		{DeploymentID: "acme-shop-production", Day: day, CPUSeconds: 3600, MemByteSeconds: 1 << 30 * 3600, Seconds: 3600},
		{DeploymentID: "acme-shop-production", Day: day.AddDate(0, 0, 1), CPUSeconds: 3600, Seconds: 3600},
		{DeploymentID: "acme-secret-production", Day: day, CPUSeconds: 36000},
		{DeploymentID: "old-app-production", Day: day, CPUSeconds: 1800},
	}}
	svc := NewUsageService(newMemServerStore(), deps, newFakeVault(), &fakeUsageReader{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.now = func() time.Time { return time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC) }

	all := func(string, string) bool { return true }
	sum, err := svc.Summary(context.Background(), "2026-11", all, true)
	if err != nil {
		t.Fatal(err)
	}
	if !store.daysAsk.from.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || !store.daysAsk.to.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || store.daysAsk.deploymentID != "" {
		t.Errorf("asked = %+v", store.daysAsk)
	}
	if !sum.To.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a past month should end at its end: %v", sum.To)
	}
	if len(sum.Deployments) != 3 || sum.Deployments[0].Repo != "secret" || sum.Deployments[1].Repo != "shop" || !sum.Deployments[2].Removed {
		t.Fatalf("admin sees %+v", sum.Deployments)
	}
	if shop := sum.Deployments[1]; !near(shop.CPUHours, 2) || !near(shop.GBHours, 1) || !near(shop.MeasuredHours, 2) {
		t.Errorf("shop = %+v", shop)
	}
	if !near(sum.Total.CPUHours, 12.5) {
		t.Errorf("total = %+v", sum.Total)
	}

	onlyShop := func(_, repo string) bool { return repo == "shop" }
	sum, err = svc.Summary(context.Background(), "2026-11", onlyShop, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Deployments) != 1 || sum.Deployments[0].Repo != "shop" || !near(sum.Total.CPUHours, 2) {
		t.Errorf("developer sees %+v (total %+v)", sum.Deployments, sum.Total)
	}

	sum, _ = svc.Summary(context.Background(), "", all, true)
	if sum.Month != "2026-12" || !sum.To.Equal(svc.now()) {
		t.Errorf("current month = %s to %v", sum.Month, sum.To)
	}
	for _, bad := range []string{"2026-13", "december", "2026-1"} {
		if _, err := svc.Summary(context.Background(), bad, all, true); !errors.Is(err, ErrBadMonth) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}
