package http

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	nethttp "net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// liveUsageLimit ends a live usage stream after this long, so a tab left open
// doesn't keep an SSH session to the server forever. The page offers to resume.
const liveUsageLimit = 15 * time.Minute

// UsageHandler serves a deployment's CPU and memory usage: its history over a
// range, and a live stream that updates about every second.
type UsageHandler struct {
	svc    *usecase.UsageService
	access *usecase.AccessService
	log    *slog.Logger
}

// NewUsageHandler wires the handler to the usage service, and to the access
// service that decides whose deployments the monthly summary shows.
func NewUsageHandler(svc *usecase.UsageService, access *usecase.AccessService, log *slog.Logger) *UsageHandler {
	return &UsageHandler{svc: svc, access: access, log: log}
}

// Daily returns the deployment's CPU-hours and GB-hours for each of the last 30
// UTC days and the month so far.
func (h *UsageHandler) Daily(w nethttp.ResponseWriter, r *nethttp.Request) {
	daily, err := h.svc.DailyUsage(r.Context(), r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment"))
	switch {
	case errors.Is(err, usecase.ErrDeploymentNotFound):
		h.writeJSON(w, nethttp.StatusNotFound, map[string]string{"error": "deployment not found"})
	case err != nil:
		h.log.Error("read daily usage failed", "err", err)
		h.writeJSON(w, nethttp.StatusInternalServerError, map[string]string{"error": "could not read usage"})
	default:
		h.writeJSON(w, nethttp.StatusOK, daily)
	}
}

// Summary returns each deployment's total for ?month=YYYY-MM (the current
// month when omitted), limited to the repos the person can read. With
// ?format=csv it is a CSV download.
func (h *UsageHandler) Summary(w nethttp.ResponseWriter, r *nethttp.Request) {
	u, _ := usecase.UserFrom(r.Context())
	keep, err := h.access.RepoFilter(u)
	if err != nil {
		h.log.Error("read repo access failed", "err", err)
		h.writeJSON(w, nethttp.StatusInternalServerError, map[string]string{"error": "could not read usage"})
		return
	}
	sum, err := h.svc.Summary(r.Context(), r.URL.Query().Get("month"), keep, u.IsAdmin)
	switch {
	case errors.Is(err, usecase.ErrBadMonth):
		h.writeJSON(w, nethttp.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case err != nil:
		h.log.Error("read usage summary failed", "err", err)
		h.writeJSON(w, nethttp.StatusInternalServerError, map[string]string{"error": "could not read usage"})
		return
	}
	if r.URL.Query().Get("format") != "csv" {
		h.writeJSON(w, nethttp.StatusOK, sum)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="berth-usage-`+sum.Month+`.csv"`)
	w.WriteHeader(nethttp.StatusOK)
	if err := writeUsageCSV(w, sum); err != nil {
		h.log.Warn("write usage csv", "err", err)
	}
}

// writeUsageCSV writes one row per deployment. Hours carry four decimals.
func writeUsageCSV(w io.Writer, sum usecase.UsageSummary) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"month", "owner", "repo", "environment", "deployment_id", "removed", "cpu_hours", "gb_hours", "measured_hours"})
	hours := func(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }
	for _, d := range sum.Deployments {
		_ = cw.Write([]string{
			sum.Month, csvCell(d.Owner), csvCell(d.Repo), csvCell(d.Environment), csvCell(d.DeploymentID),
			strconv.FormatBool(d.Removed), hours(d.CPUHours), hours(d.GBHours), hours(d.MeasuredHours),
		})
	}
	cw.Flush()
	return cw.Error()
}

// csvCell stops a spreadsheet from reading a cell as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// History returns the deployment's usage over ?range= (1h, 24h, 7d or 30d;
// 1h when omitted).
func (h *UsageHandler) History(w nethttp.ResponseWriter, r *nethttp.Request) {
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "1h"
	}
	rep, err := h.svc.Usage(r.Context(), r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment"), rng)
	switch {
	case errors.Is(err, usecase.ErrUnknownUsageRange):
		h.writeJSON(w, nethttp.StatusBadRequest, map[string]string{"error": "range must be 1h, 24h, 7d or 30d"})
	case errors.Is(err, usecase.ErrDeploymentNotFound):
		h.writeJSON(w, nethttp.StatusNotFound, map[string]string{"error": "deployment not found"})
	case err != nil:
		h.log.Error("read usage failed", "err", err)
		h.writeJSON(w, nethttp.StatusInternalServerError, map[string]string{"error": "could not read usage"})
	default:
		h.writeJSON(w, nethttp.StatusOK, rep)
	}
}

// Live streams what each service of the deployment is using as Server-Sent
// Events: a `data:` event with a usecase.LiveUsage about every second, and an
// `end` event when the stream stops (its data says why).
func (h *UsageHandler) Live(w nethttp.ResponseWriter, r *nethttp.Request) {
	flusher, ok := w.(nethttp.Flusher)
	if !ok {
		h.writeJSON(w, nethttp.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	if err := nethttp.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		h.log.Warn("clear write deadline", "err", err)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(nethttp.StatusOK)
	flusher.Flush()

	ctx, cancel := context.WithTimeout(r.Context(), liveUsageLimit)
	defer cancel()
	err := h.svc.Live(ctx, r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment"), func(l usecase.LiveUsage) {
		raw, err := json.Marshal(l)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
	})

	reason := "paused"
	switch {
	case r.Context().Err() != nil:
		return // the page closed
	case errors.Is(err, usecase.ErrDeploymentNotFound):
		reason = "deployment not found"
	case errors.Is(err, usecase.ErrServerNotFound):
		reason = "server not found"
	case err != nil:
		h.log.Warn("live usage ended", "err", err)
		reason = "lost the connection to the server"
	}
	_, _ = fmt.Fprintf(w, "event: end\ndata: %s\n\n", reason)
	flusher.Flush()
}

func (h *UsageHandler) writeJSON(w nethttp.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		h.log.Error("encode response", "err", err)
	}
}
