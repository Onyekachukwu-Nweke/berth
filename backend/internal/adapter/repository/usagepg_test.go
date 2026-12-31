package repository

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

type usageRow struct {
	seconds, cpu, cpuPeak, memByteSeconds float64
	memPeak, memLimit                     int64
}

func usageRows(t *testing.T, s *UsageSQL, res usecase.UsageResolution) map[time.Time]usageRow {
	t.Helper()
	rows, err := s.db.Query(`SELECT bucket, seconds, cpu_seconds, cpu_peak, mem_byte_seconds, mem_peak, mem_limit
		FROM container_usage WHERE resolution = $1 AND deployment_id = 'shop-prod' AND service = 'web'`, string(res))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[time.Time]usageRow{}
	for rows.Next() {
		var at time.Time
		var r usageRow
		if err := rows.Scan(&at, &r.seconds, &r.cpu, &r.cpuPeak, &r.memByteSeconds, &r.memPeak, &r.memLimit); err != nil {
			t.Fatal(err)
		}
		out[at.UTC()] = r
	}
	return out
}

func TestUsageSQL_AddsUpEveryLevel(t *testing.T) {
	s := NewUsageSQL(testDB(t))
	ctx := context.Background()
	t0 := time.Date(2026, 12, 31, 10, 0, 50, 0, time.UTC)
	point := func(at time.Time, cpu float64, mem, limit uint64) usecase.UsagePoint {
		return usecase.UsagePoint{DeploymentID: "shop-prod", Service: "web", At: at, Seconds: 15, CPUSeconds: cpu, MemBytes: mem, MemLimit: limit}
	}
	// Two readings in the 10:00 minute, one in 10:01; all in the same hour and day.
	if err := s.RecordUsage(ctx, []usecase.UsagePoint{
		point(t0, 3, 100, 512),
		point(t0.Add(5*time.Second), 15, 300, 512),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(ctx, []usecase.UsagePoint{point(t0.Add(20*time.Second), 0, 200, 1024)}); err != nil {
		t.Fatal(err)
	}

	if raw := usageRows(t, s, usecase.UsageRaw); len(raw) != 3 {
		t.Errorf("raw rows = %d, want 3", len(raw))
	}

	minutes := usageRows(t, s, usecase.UsageMinute)
	m0 := minutes[time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)]
	if m0.seconds != 30 || m0.cpu != 18 || m0.cpuPeak != 1 || m0.memByteSeconds != 400*15 || m0.memPeak != 300 || m0.memLimit != 512 {
		t.Errorf("10:00 minute = %+v", m0)
	}
	if len(minutes) != 2 {
		t.Errorf("minute rows = %d, want 2", len(minutes))
	}

	for _, res := range []usecase.UsageResolution{usecase.UsageHour, usecase.UsageDay} {
		rows := usageRows(t, s, res)
		if len(rows) != 1 {
			t.Fatalf("%s rows = %d, want 1", res, len(rows))
		}
		for _, r := range rows {
			if r.seconds != 45 || r.cpu != 18 || math.Abs(r.cpuPeak-1) > 1e-9 || r.memPeak != 300 || r.memLimit != 1024 {
				t.Errorf("%s = %+v", res, r)
			}
		}
	}
}

func TestUsageSQL_PruneKeepsWhatIsNotNamed(t *testing.T) {
	s := NewUsageSQL(testDB(t))
	ctx := context.Background()
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{old, recent} {
		if err := s.RecordUsage(ctx, []usecase.UsagePoint{{DeploymentID: "shop-prod", Service: "web", At: at, Seconds: 15, CPUSeconds: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := recent.Add(-time.Hour)
	if err := s.PruneUsage(ctx, map[usecase.UsageResolution]time.Time{
		usecase.UsageRaw: cutoff, usecase.UsageMinute: cutoff, usecase.UsageHour: cutoff,
	}); err != nil {
		t.Fatal(err)
	}
	for _, res := range []usecase.UsageResolution{usecase.UsageRaw, usecase.UsageMinute, usecase.UsageHour} {
		if rows := usageRows(t, s, res); len(rows) != 1 {
			t.Errorf("%s rows after prune = %d, want 1", res, len(rows))
		}
	}
	if rows := usageRows(t, s, usecase.UsageDay); len(rows) != 2 {
		t.Errorf("day rows after prune = %d, want 2 (days are kept)", len(rows))
	}
}

func TestUsageSQL_SeriesReadsOneDeploymentFromAPoint(t *testing.T) {
	s := NewUsageSQL(testDB(t))
	ctx := context.Background()
	t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	var points []usecase.UsagePoint
	for i := range 3 {
		at := t0.Add(time.Duration(i) * time.Minute)
		points = append(points,
			usecase.UsagePoint{DeploymentID: "shop-prod", Service: "web", At: at, Seconds: 15, CPUSeconds: float64(i + 1), MemBytes: 100},
			usecase.UsagePoint{DeploymentID: "shop-prod", Service: "db", At: at, Seconds: 15, CPUSeconds: 1, MemBytes: 200},
			usecase.UsagePoint{DeploymentID: "other-prod", Service: "web", At: at, Seconds: 15, CPUSeconds: 9},
		)
	}
	if err := s.RecordUsage(ctx, points); err != nil {
		t.Fatal(err)
	}
	got, err := s.UsageSeries(ctx, "shop-prod", usecase.UsageMinute, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d buckets, want 4: %+v", len(got), got)
	}
	if got[0].Service != "db" || got[1].Service != "web" || !got[1].Bucket.Equal(t0.Add(time.Minute)) || got[1].CPUSeconds != 2 || got[1].MemByteSeconds != 1500 {
		t.Errorf("buckets = %+v", got)
	}
	if got[3].Bucket.Location() != time.UTC {
		t.Error("bucket not in UTC")
	}
}
