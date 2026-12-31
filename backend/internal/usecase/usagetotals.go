package usecase

// Daily totals: CPU-hours and GB-hours per deployment per UTC day, the units
// hosting platforms bill in, for one deployment's last 30 days and for every
// deployment over a month.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// ErrBadMonth is returned for a month that isn't written YYYY-MM.
var ErrBadMonth = errors.New("month must be YYYY-MM")

// DayUsage is what one deployment used over one UTC day, all services added.
type DayUsage struct {
	DeploymentID   string
	Day            time.Time
	CPUSeconds     float64
	MemByteSeconds float64
	// Seconds is the longest any of its services was measured that day.
	Seconds float64
}

// UsageDaysReader reads per-day totals for days starting in [from, to). An
// empty deploymentID reads every deployment.
type UsageDaysReader interface {
	UsageDays(ctx context.Context, deploymentID string, from, to time.Time) ([]DayUsage, error)
}

// UsageTotal is usage added up over some span. CPUHours is CPU time used, in
// hours: one core busy for an hour is 1. GBHours is memory held over time: 1 GB
// (1024 MB) in use for an hour is 1. MeasuredHours is how long berth was
// reading the app's containers; less than the span means the app wasn't
// running, or berth couldn't reach the server, for the rest.
type UsageTotal struct {
	CPUHours      float64 `json:"cpuHours"`
	GBHours       float64 `json:"gbHours"`
	MeasuredHours float64 `json:"measuredHours"`
}

func (t *UsageTotal) add(d DayUsage) {
	t.CPUHours += d.CPUSeconds / 3600
	t.GBHours += d.MemByteSeconds / (1 << 30) / 3600
	t.MeasuredHours += d.Seconds / 3600
}

// DayTotal is one UTC day's total.
type DayTotal struct {
	Day string `json:"day"` // YYYY-MM-DD
	UsageTotal
}

// DailyUsage is one deployment's totals for each of the last days, oldest
// first and with no day missing, and for the month so far.
type DailyUsage struct {
	Days  []DayTotal `json:"days"`
	Month string     `json:"month"` // YYYY-MM
	// MonthTotal is the current UTC month up to now.
	MonthTotal UsageTotal `json:"monthTotal"`
}

// dailyDays is how many days the daily view shows, today included.
const dailyDays = 30

const dayLayout, monthLayout = "2006-01-02", "2006-01"

// DailyUsage returns the deployment's totals for each of the last 30 UTC days
// and for the current month.
func (s *UsageService) DailyUsage(ctx context.Context, owner, repo, environment string) (DailyUsage, error) {
	dep, err := s.deployment(owner, repo, environment)
	if err != nil {
		return DailyUsage{}, err
	}
	today := UsageDay.Bucket(s.now())
	first := today.AddDate(0, 0, -(dailyDays - 1))
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	from := first
	if monthStart.Before(from) {
		from = monthStart
	}
	days, err := s.store.UsageDays(ctx, dep.DeploymentID, from, today.AddDate(0, 0, 1))
	if err != nil {
		return DailyUsage{}, fmt.Errorf("read usage days: %w", err)
	}

	byDay := map[string]DayUsage{}
	out := DailyUsage{Month: today.Format(monthLayout), Days: make([]DayTotal, 0, dailyDays)}
	for _, d := range days {
		byDay[d.Day.Format(dayLayout)] = d
		if !d.Day.Before(monthStart) {
			out.MonthTotal.add(d)
		}
	}
	for day := first; !day.After(today); day = day.AddDate(0, 0, 1) {
		t := DayTotal{Day: day.Format(dayLayout)}
		if d, ok := byDay[t.Day]; ok {
			t.add(d)
		}
		out.Days = append(out.Days, t)
	}
	return out, nil
}

// DeploymentUsageTotal is one deployment's total over a month.
type DeploymentUsageTotal struct {
	Owner        string `json:"owner"`
	Repo         string `json:"repo"`
	Environment  string `json:"environment"`
	DeploymentID string `json:"deploymentId"`
	// Removed marks usage of a deployment berth no longer tracks. Its usage
	// still happened, so admins see it; owner, repo and environment are empty.
	Removed bool `json:"removed"`
	UsageTotal
}

// UsageSummary is every visible deployment's total over one UTC month.
type UsageSummary struct {
	Month string    `json:"month"` // YYYY-MM
	From  time.Time `json:"from"`
	// To is the end of the month, or now while the month is running.
	To          time.Time              `json:"to"`
	Deployments []DeploymentUsageTotal `json:"deployments"`
	Total       UsageTotal             `json:"total"`
}

// Summary returns each deployment's total for month (YYYY-MM; the current
// month when empty), busiest first. keep says which repos the person may see;
// usage of removed deployments is included only for admins.
func (s *UsageService) Summary(ctx context.Context, month string, keep func(owner, repo string) bool, admin bool) (UsageSummary, error) {
	now := s.now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	if month != "" {
		m, err := time.Parse(monthLayout, month)
		if err != nil {
			return UsageSummary{}, ErrBadMonth
		}
		start = m.UTC()
	}
	end := start.AddDate(0, 1, 0)

	deps, err := s.deployments.List()
	if err != nil {
		return UsageSummary{}, fmt.Errorf("list deployments: %w", err)
	}
	known := map[string]Deployment{}
	for _, d := range deps {
		if d.DeploymentID == "" {
			d.DeploymentID = DeriveDeploymentID(d.Owner, d.Repo, d.Environment)
		}
		known[d.DeploymentID] = d
	}

	days, err := s.store.UsageDays(ctx, "", start, end)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("read usage days: %w", err)
	}
	totals := map[string]*DeploymentUsageTotal{}
	for _, day := range days {
		t := totals[day.DeploymentID]
		if t == nil {
			d, ok := known[day.DeploymentID]
			switch {
			case ok && !keep(d.Owner, d.Repo):
				continue
			case !ok && !admin:
				continue
			}
			t = &DeploymentUsageTotal{DeploymentID: day.DeploymentID, Owner: d.Owner, Repo: d.Repo, Environment: d.Environment, Removed: !ok}
			totals[day.DeploymentID] = t
		}
		t.add(day)
	}

	to := end
	if now.Before(end) {
		to = now
	}
	out := UsageSummary{Month: start.Format(monthLayout), From: start, To: to, Deployments: make([]DeploymentUsageTotal, 0, len(totals))}
	for _, t := range totals {
		out.Total.CPUHours += t.CPUHours
		out.Total.GBHours += t.GBHours
		out.Total.MeasuredHours += t.MeasuredHours
		out.Deployments = append(out.Deployments, *t)
	}
	sort.Slice(out.Deployments, func(i, j int) bool {
		a, b := out.Deployments[i], out.Deployments[j]
		if a.CPUHours != b.CPUHours {
			return a.CPUHours > b.CPUHours
		}
		return a.DeploymentID < b.DeploymentID
	})
	return out, nil
}
