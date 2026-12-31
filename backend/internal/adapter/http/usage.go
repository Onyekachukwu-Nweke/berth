package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// liveUsageLimit ends a live usage stream after this long, so a tab left open
// doesn't keep an SSH session to the server forever. The page offers to resume.
const liveUsageLimit = 15 * time.Minute

// UsageHandler serves a deployment's CPU and memory usage: its history over a
// range, and a live stream that updates about every second.
type UsageHandler struct {
	svc *usecase.UsageService
	log *slog.Logger
}

// NewUsageHandler wires the handler to the usage service.
func NewUsageHandler(svc *usecase.UsageService, log *slog.Logger) *UsageHandler {
	return &UsageHandler{svc: svc, log: log}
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
