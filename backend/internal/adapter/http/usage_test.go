package http

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

type usageServers struct{}

func (usageServers) List() ([]usecase.Server, error) { return nil, nil }
func (usageServers) Get(string) (usecase.Server, error) {
	return usecase.Server{ID: "s1", IP: "10.0.0.1", Status: usecase.StatusReady}, nil
}
func (usageServers) Save(usecase.Server) error { return nil }
func (usageServers) Delete(string) error       { return nil }

type usageDeployments struct{}

func (usageDeployments) List() ([]usecase.Deployment, error) {
	return []usecase.Deployment{{Owner: "acme", Repo: "shop", Environment: "production", DeploymentID: "acme-shop-production", ServerID: "s1"}}, nil
}

type usageVault struct{}

func (usageVault) SaveSecret(string, string) error   { return nil }
func (usageVault) LoadSecret(string) (string, error) { return "key", nil }
func (usageVault) DeleteSecret(string) error         { return nil }

type usageSource struct{}

func (usageSource) ContainerUsage(context.Context, usecase.SSHTarget) (usecase.UsageReading, error) {
	return usecase.UsageReading{}, nil
}

func (usageSource) WatchUsage(_ context.Context, _ usecase.SSHTarget, id string, each func(usecase.UsageReading)) error {
	for i := range 3 {
		each(usecase.UsageReading{Uptime: float64(100 + i), Containers: []usecase.ContainerReading{
			{ID: "c", DeploymentID: id, Service: "web", CPUMicros: uint64(i) * 500_000, MemBytes: 1 << 20},
		}})
	}
	return nil
}

type usageStore struct{}

func (usageStore) RecordUsage(context.Context, []usecase.UsagePoint) error { return nil }
func (usageStore) PruneUsage(context.Context, map[usecase.UsageResolution]time.Time) error {
	return nil
}
func (usageStore) UsageDays(_ context.Context, id string, _, _ time.Time) ([]usecase.DayUsage, error) {
	all := []usecase.DayUsage{
		{DeploymentID: "acme-shop-production", Day: time.Now().UTC().Truncate(24 * time.Hour), CPUSeconds: 7200, MemByteSeconds: 3600 << 30, Seconds: 86400},
		{DeploymentID: "=gone", Day: time.Now().UTC().Truncate(24 * time.Hour), CPUSeconds: 3600},
	}
	out := []usecase.DayUsage{}
	for _, d := range all {
		if id == "" || d.DeploymentID == id {
			out = append(out, d)
		}
	}
	return out, nil
}

func (usageStore) UsageSeries(context.Context, string, usecase.UsageResolution, time.Time) ([]usecase.UsageBucket, error) {
	return []usecase.UsageBucket{{Service: "web", Bucket: time.Now().UTC(), Seconds: 15, CPUSeconds: 3, MemByteSeconds: 15 << 20}}, nil
}

func usageMux() *nethttp.ServeMux {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	access := usecase.NewAccessService(nil, nil, nil, nil, nil)
	h := NewUsageHandler(usecase.NewUsageService(usageServers{}, usageDeployments{}, usageVault{}, usageSource{}, usageStore{}, log), access, log)
	mux := nethttp.NewServeMux()
	mux.HandleFunc("GET /d/{owner}/{repo}/{environment}/usage/daily", h.Daily)
	mux.HandleFunc("GET /usage", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		h.Summary(w, r.WithContext(usecase.WithUser(r.Context(), usecase.User{Login: "boss", IsAdmin: true})))
	})
	mux.HandleFunc("GET /d/{owner}/{repo}/{environment}/usage", h.History)
	mux.HandleFunc("GET /d/{owner}/{repo}/{environment}/usage/live", h.Live)
	return mux
}

func TestUsageHandler_History(t *testing.T) {
	mux := usageMux()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}

	rec := get("/d/acme/shop/production/usage")
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var rep usecase.UsageReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Range != "1h" || rep.Step != 15 || len(rep.Services) != 1 || rep.Services[0].Samples[0].CPU != 0.2 {
		t.Errorf("report = %+v", rep)
	}
	if rec := get("/d/acme/shop/production/usage?range=1y"); rec.Code != 400 {
		t.Errorf("bad range: status %d", rec.Code)
	}
	if rec := get("/d/acme/shop/staging/usage"); rec.Code != 404 {
		t.Errorf("unknown deployment: status %d", rec.Code)
	}
}

func TestUsageHandler_LiveStreamsEvents(t *testing.T) {
	rec := httptest.NewRecorder()
	usageMux().ServeHTTP(rec, httptest.NewRequest("GET", "/d/acme/shop/production/usage/live", nil))
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	body := rec.Body.String()
	events := strings.Split(strings.TrimSpace(body), "\n\n")
	// Three readings: the first is the baseline, so two data events, then end.
	if len(events) != 3 {
		t.Fatalf("events:\n%s", body)
	}
	var live usecase.LiveUsage
	if err := json.Unmarshal([]byte(strings.TrimPrefix(events[0], "data: ")), &live); err != nil {
		t.Fatal(err)
	}
	if len(live.Services) != 1 || live.Services[0].CPU != 0.5 || live.Services[0].Mem != 1<<20 {
		t.Errorf("live = %+v", live)
	}
	if events[2] != "event: end\ndata: paused" {
		t.Errorf("last event = %q", events[2])
	}
}

func TestUsageHandler_DailyAndSummary(t *testing.T) {
	mux := usageMux()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}

	rec := get("/d/acme/shop/production/usage/daily")
	var daily usecase.DailyUsage
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &daily) != nil {
		t.Fatalf("daily: %d %s", rec.Code, rec.Body)
	}
	if len(daily.Days) != 30 || daily.MonthTotal.CPUHours != 2 || daily.MonthTotal.GBHours != 1 {
		t.Errorf("daily = %d days, month %+v", len(daily.Days), daily.MonthTotal)
	}

	rec = get("/usage")
	var sum usecase.UsageSummary
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sum) != nil {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body)
	}
	if len(sum.Deployments) != 2 || sum.Total.CPUHours != 3 {
		t.Errorf("summary = %+v", sum)
	}

	if rec := get("/usage?month=december"); rec.Code != 400 {
		t.Errorf("bad month: status %d", rec.Code)
	}

	rec = get("/usage?month=2026-12&format=csv")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("csv content type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="berth-usage-2026-12.csv"` {
		t.Errorf("disposition %q", cd)
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) != 3 || lines[0] != "month,owner,repo,environment,deployment_id,removed,cpu_hours,gb_hours,measured_hours" {
		t.Fatalf("csv:\n%s", rec.Body)
	}
	// A removed deployment whose id looks like a formula is defused.
	if !strings.Contains(rec.Body.String(), ",'=gone,true,1.0000,") {
		t.Errorf("formula cell not defused:\n%s", rec.Body)
	}
}
