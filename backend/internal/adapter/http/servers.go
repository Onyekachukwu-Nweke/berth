package http

import (
	"bytes"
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

// ServersHandler serves the add-server, list, live-setup, port-check,
// host-metrics, app-logs, and monitoring-dashboard endpoints.
type ServersHandler struct {
	svc     *usecase.ServerService
	ports   *usecase.ServerPortService
	metrics *usecase.ServerMetricsService
	logs    *usecase.ServerLogsService
	domains *usecase.DeploymentDomainService
	ukAdmin *usecase.UptimeKumaAdminService
	access  *usecase.AccessService
	log     *slog.Logger
}

// NewServersHandler wires the handler to the server service, the port-check,
// metrics, logs, dashboard-proxy, and uptime kuma admin services, and a logger.
func NewServersHandler(svc *usecase.ServerService, ports *usecase.ServerPortService, metrics *usecase.ServerMetricsService, logs *usecase.ServerLogsService, domains *usecase.DeploymentDomainService, ukAdmin *usecase.UptimeKumaAdminService, access *usecase.AccessService, log *slog.Logger) *ServersHandler {
	return &ServersHandler{
		svc:     svc,
		ports:   ports,
		metrics: metrics,
		logs:    logs,
		domains: domains,
		ukAdmin: ukAdmin,
		access:  access,
		log:     log,
	}
}

// UptimeKumaAdmin returns the stored admin credentials for id's Uptime Kuma,
// or {hasAdmin:false} when none have been generated yet (so the panel can show
// a "set up admin" CTA instead of an empty box).
func (h *ServersHandler) UptimeKumaAdmin(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	admin, ok, err := h.ukAdmin.Get(id)
	if err != nil {
		h.log.Error("read uptime kuma admin failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusInternalServerError, "could not read admin credentials")
		return
	}
	if !ok {
		h.writeJSON(w, nethttp.StatusOK, map[string]bool{"hasAdmin": false})
		return
	}
	h.writeJSON(w, nethttp.StatusOK, map[string]any{
		"hasAdmin": true,
		"username": admin.Username,
		"password": admin.Password,
	})
}

// ResetUptimeKumaAdmin generates a fresh admin user, seeds it into Uptime Kuma's
// SQLite from inside the container, persists it in the vault, and returns
// the credentials so the panel can reveal them.
func (h *ServersHandler) ResetUptimeKumaAdmin(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	admin, err := h.ukAdmin.Reset(r.Context(), id)
	switch {
	case errors.Is(err, usecase.ErrServerNotFound):
		h.writeError(w, nethttp.StatusNotFound, "server not found")
		return
	case errors.Is(err, usecase.ErrToolNotInstalled):
		h.writeError(w, nethttp.StatusNotFound, "uptime kuma is not installed on this server")
		return
	case err != nil:
		h.log.Error("reset uptime kuma admin failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not set the uptime kuma admin")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, map[string]any{
		"hasAdmin": true,
		"username": admin.Username,
		"password": admin.Password,
	})
}

// Metrics reports a server's live host health (cpu/load, memory, disk, uptime),
// read over SSH, so the monitor can show real numbers instead of placeholders.
func (h *ServersHandler) Metrics(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	metrics, err := h.metrics.Metrics(r.Context(), id)
	if errors.Is(err, usecase.ErrServerNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "server not found")
		return
	}
	if err != nil {
		h.log.Error("read server metrics failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not read server metrics")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, metrics)
}

// Logs reports every running container's recent logs on a server, read over
// SSH, each named for the deployment it belongs to. Admin-only: a shared server
// mixes several clients' apps. The optional ?tail= query bounds how many
// trailing lines per container (default 200, capped at 1000). Not-found is 404.
func (h *ServersHandler) Logs(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	containers, err := h.logs.Logs(r.Context(), id, tailOf(r))
	if errors.Is(err, usecase.ErrServerNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "server not found")
		return
	}
	if err != nil {
		h.log.Error("read server logs failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not read server logs")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, map[string]any{"containers": containers})
}

// DeploymentLogs reports the recent logs of one deployment's own containers:
// its app and the services its compose file runs beside it, nothing else on the
// server. Anyone who can read the repo may see them. ?tail= as for Logs.
func (h *ServersHandler) DeploymentLogs(w nethttp.ResponseWriter, r *nethttp.Request) {
	owner, repo, environment := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment")
	containers, err := h.logs.DeploymentLogs(r.Context(), owner, repo, environment, tailOf(r))
	if errors.Is(err, usecase.ErrDeploymentNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "deployment not found")
		return
	}
	if errors.Is(err, usecase.ErrServerNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "server not found")
		return
	}
	if err != nil {
		h.log.Error("read deployment logs failed", "repo", owner+"/"+repo, "environment", environment, "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not read deployment logs")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, map[string]any{"containers": containers})
}

// tailOf reads ?tail=, zero when absent or not a number (the service defaults it).
func tailOf(r *nethttp.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	return n
}

// Ports reports the ports already listening on a server so the configure UI can
// flag a deploy port that would collide. The port stays editable; berth
// never changes it.
func (h *ServersHandler) Ports(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	view, err := h.ports.Ports(r.Context(), id, q.Get("owner"), q.Get("repo"), q.Get("environment"))
	if errors.Is(err, usecase.ErrServerNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "server not found")
		return
	}
	if err != nil {
		h.log.Error("list server ports failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not check server ports")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, view)
}

type addServerRequest struct {
	Name          string `json:"name"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	Timezone      string `json:"timezone"`
	RootPassword  string `json:"rootPassword"`
	UserPublicKey string `json:"userPublicKey"`
}

// Add probes a server over SSH with the root password and records it. The root
// password is consumed here and stored only in the vault, never echoed back.
func (h *ServersHandler) Add(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req addServerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.IP == "" || req.RootPassword == "" || req.Timezone == "" {
		h.writeError(w, nethttp.StatusBadRequest, "name, ip, timezone, and rootPassword are required")
		return
	}

	server, err := h.svc.Add(r.Context(), usecase.AddServerInput{
		Name:          req.Name,
		IP:            req.IP,
		Port:          req.Port,
		Timezone:      req.Timezone,
		RootPassword:  req.RootPassword,
		UserPublicKey: req.UserPublicKey,
	})
	if err != nil {
		h.log.Error("add server failed", "err", err)
		h.writeError(w, nethttp.StatusBadGateway, "could not reach the server, check the ip and root password")
		return
	}
	h.writeJSON(w, nethttp.StatusCreated, server)
}

// Options returns the catalog of opt-in hardening steps so the UI can let the
// operator choose which to apply.
func (h *ServersHandler) Options(w nethttp.ResponseWriter, _ *nethttp.Request) {
	h.writeJSON(w, nethttp.StatusOK, h.svc.Options())
}

// List returns all added servers (without secrets).
func (h *ServersHandler) List(w nethttp.ResponseWriter, r *nethttp.Request) {
	servers, err := h.svc.List()
	if err == nil {
		u, _ := usecase.UserFrom(r.Context())
		servers, err = h.access.VisibleServers(u, servers)
	}
	if err != nil {
		h.log.Error("list servers failed", "err", err)
		h.writeError(w, nethttp.StatusInternalServerError, "could not list servers")
		return
	}
	h.writeJSON(w, nethttp.StatusOK, servers)
}

// Setup runs the bootstrap on a server, streaming progress as Server-Sent Events.
func (h *ServersHandler) Setup(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	var options []string
	if raw := r.URL.Query().Get("options"); raw != "" {
		options = strings.Split(raw, ",")
	}
	streamSSE(w, h.log, "server is ready", func(out io.Writer) error {
		return h.svc.Setup(r.Context(), id, options, out)
	})
}

// ApplyOptions enables/disables hardening options on a server to match the
// ?set=… selection, streaming the live log as SSE.
func (h *ServersHandler) ApplyOptions(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	var desired []string
	if raw := q.Get("set"); raw != "" {
		desired = strings.Split(raw, ",")
	}
	// Per-option params arrive as param.<optionID>.<key>=value. Option ids use
	// hyphens (never dots), so splitting on the first dot is unambiguous.
	params := map[string]map[string]string{}
	for key, vals := range q {
		rest, ok := strings.CutPrefix(key, "param.")
		if !ok || len(vals) == 0 {
			continue
		}
		optID, pKey, ok := strings.Cut(rest, ".")
		if !ok {
			continue
		}
		if params[optID] == nil {
			params[optID] = map[string]string{}
		}
		params[optID][pKey] = vals[0]
	}
	streamSSE(w, h.log, "settings applied", func(out io.Writer) error {
		return h.svc.ApplyOptions(r.Context(), id, desired, params, out)
	})
}

// domainInput reads a DomainInput from the query string, shared by the preview
// and add handlers. aliases is a comma-separated list; staging is truthy when
// "1" or "true".
func domainInput(r *nethttp.Request) usecase.DomainInput {
	q := r.URL.Query()
	in := usecase.DomainInput{
		Host:     q.Get("host"),
		Upstream: q.Get("upstream"),
		Email:    q.Get("email"),
		Staging:  q.Get("staging") == "1" || q.Get("staging") == "true",
		// Honored only for admins; the service checks.
		ReplaceDNS: q.Get("replaceDns") == "1" || q.Get("replaceDns") == "true",
	}
	if raw := q.Get("aliases"); raw != "" {
		in.Aliases = strings.Split(raw, ",")
	}
	return in
}

// DomainsPreview renders the proxy config and setup script for a domain without
// touching a server, so the UI can show exactly what configuring it would do.
// ?server= picks which proxy (nginx or Traefik) the preview is for.
func (h *ServersHandler) DomainsPreview(w nethttp.ResponseWriter, r *nethttp.Request) {
	artifacts, err := h.svc.PreviewDomain(r.Context(), r.URL.Query().Get("server"), domainInput(r))
	if err != nil {
		h.writeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	h.writeJSON(w, nethttp.StatusOK, artifacts)
}

// AddDomain points a domain at a local app port on the server (nginx + HTTPS),
// streaming the live setup log as SSE.
func (h *ServersHandler) AddDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	in := domainInput(r)
	streamSSE(w, h.log, "domain is live", func(out io.Writer) error {
		return h.svc.AddDomain(r.Context(), id, in, out)
	})
}

// RemoveDomain tears a domain's nginx vhost and certificate back down, streaming
// the live log as SSE.
func (h *ServersHandler) RemoveDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	host := r.URL.Query().Get("host")
	streamSSE(w, h.log, "domain removed", func(out io.Writer) error {
		return h.svc.RemoveDomain(r.Context(), id, host, out)
	})
}

// deploymentDomainRequest is the body of a deployment's add or remove domain
// call. Upstream is optional: the service picks the deployment's port.
type deploymentDomainRequest struct {
	Host     string   `json:"host"`
	Aliases  []string `json:"aliases"`
	Email    string   `json:"email"`
	Staging  bool     `json:"staging"`
	Upstream string   `json:"upstream"`
	// ReplaceDNS is honored only for admins; the service checks.
	ReplaceDNS bool `json:"replaceDns"`
}

// DeploymentDomainPreview renders what adding a domain to the deployment would
// write and run, from ?host=&aliases=&email=&upstream=. No server is touched.
func (h *ServersHandler) DeploymentDomainPreview(w nethttp.ResponseWriter, r *nethttp.Request) {
	owner, repo, environment := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment")
	artifacts, err := h.domains.Preview(r.Context(), owner, repo, environment, domainInput(r))
	if errors.Is(err, usecase.ErrDeploymentNotFound) {
		h.writeError(w, nethttp.StatusNotFound, "deployment not found")
		return
	}
	if err != nil {
		h.writeError(w, nethttp.StatusBadRequest, err.Error())
		return
	}
	h.writeJSON(w, nethttp.StatusOK, artifacts)
}

// AddDeploymentDomain points a domain at the deployment's own app, streaming the
// live log as SSE. It is a POST, which browsers never retry on their own, so a
// dropped connection cannot run it twice.
func (h *ServersHandler) AddDeploymentDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	owner, repo, environment := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment")
	var req deploymentDomainRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	in := usecase.DomainInput{Host: req.Host, Aliases: req.Aliases, Email: req.Email, Staging: req.Staging, Upstream: req.Upstream, ReplaceDNS: req.ReplaceDNS}
	streamSSE(w, h.log, "domain is live", func(out io.Writer) error {
		return h.domains.Add(r.Context(), owner, repo, environment, in, out)
	})
}

// RemoveDeploymentDomain takes one of the deployment's own domains down,
// streaming the live log as SSE.
func (h *ServersHandler) RemoveDeploymentDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	owner, repo, environment := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("environment")
	var req deploymentDomainRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	streamSSE(w, h.log, "domain removed", func(out io.Writer) error {
		return h.domains.Remove(r.Context(), owner, repo, environment, req.Host, out)
	})
}

// SetProxy moves the server's domains to another reverse proxy (?to=nginx or
// ?to=traefik), streaming the live log as SSE.
func (h *ServersHandler) SetProxy(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	to := r.URL.Query().Get("to")
	streamSSE(w, h.log, "proxy switched", func(out io.Writer) error {
		return h.svc.SetProxy(r.Context(), id, to, out)
	})
}

// streamSSE runs a long, output-producing operation and relays it as Server-Sent
// Events: each output line is a `data:` event, ending with a terminal `done`
// (with successMsg) or `error` event. The per-response write deadline is
// cleared because these can run for many minutes. Shared by every streaming
// handler (setup, apply-options, deploy).
func streamSSE(w nethttp.ResponseWriter, log *slog.Logger, successMsg string, run func(io.Writer) error) {
	flusher, ok := w.(nethttp.Flusher)
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(nethttp.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "streaming unsupported"})
		return
	}
	if err := nethttp.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		log.Warn("clear write deadline", "err", err)
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(nethttp.StatusOK)
	flusher.Flush()

	sw := &sseWriter{w: w, flusher: flusher}
	err := run(sw)
	sw.flushPartial()

	switch {
	case err == nil:
		sw.event("done", successMsg)
	case errors.Is(err, usecase.ErrServerNotFound):
		sw.event("error", "server not found")
	case errors.Is(err, usecase.ErrNotConnected):
		sw.event("error", "the berth GitHub App is not installed on this repository's account")
	case errors.Is(err, usecase.ErrSetupInProgress):
		sw.event("error", "another setup/apply is already running for this server")
	case errors.Is(err, usecase.ErrDeployInProgress):
		sw.event("error", "another deploy is already running for this app")
	case errors.Is(err, usecase.ErrRunInProgress):
		sw.event("error", "a deploy run is in flight for this deployment; wait for it or force the rollback")
	case errors.Is(err, usecase.ErrArtifactNotRetained):
		sw.event("error", "that release is no longer on the server; berth keeps the active release and the one before it")
	case errors.Is(err, usecase.ErrNoPreviousRelease):
		sw.event("error", "there is no earlier retained release to roll back to")
	case errors.Is(err, usecase.ErrApprovalStale):
		sw.event("error", "that approval is for a superseded release; review the current one and approve again")
	case errors.Is(err, usecase.ErrDeploymentBlocked):
		sw.event("error", "this deployment is blocked on an unresolved migration outcome; resolve it first")
	case errors.Is(err, usecase.ErrDeploymentNotFound):
		sw.event("error", "deployment not found")
	case errors.Is(err, usecase.ErrLegacyDeployment):
		sw.event("error", "this deployment predates release tracking; deploy once from configure first")
	default:
		log.Error("stream operation failed", "err", err)
		// Surface the (secret-free) reason, then the terminal error event.
		sw.data("✗ " + strings.ReplaceAll(err.Error(), "\n", " "))
		sw.event("error", "failed")
	}
}

// Delete removes a server and destroys its vault secrets.
func (h *ServersHandler) Delete(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	if err := h.svc.Remove(id); err != nil {
		if errors.Is(err, usecase.ErrServerNotFound) {
			h.writeError(w, nethttp.StatusNotFound, "server not found")
			return
		}
		h.log.Error("remove server failed", "id", id, "err", err)
		h.writeError(w, nethttp.StatusInternalServerError, "could not remove server")
		return
	}
	w.WriteHeader(nethttp.StatusNoContent)
}

func (h *ServersHandler) writeJSON(w nethttp.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		h.log.Error("encode response", "err", err)
	}
}

func (h *ServersHandler) writeError(w nethttp.ResponseWriter, status int, message string) {
	h.writeJSON(w, status, map[string]string{"error": message})
}

// sseWriter adapts an io.Writer (the bootstrap's combined output) to Server-Sent
// Events: it buffers partial writes and emits one `data:` event per line.
type sseWriter struct {
	w       nethttp.ResponseWriter
	flusher nethttp.Flusher
	buf     []byte
}

func (s *sseWriter) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		line := string(s.buf[:i])
		s.buf = s.buf[i+1:]
		s.data(line)
	}
	return len(p), nil
}

func (s *sseWriter) data(line string) {
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", strings.TrimRight(line, "\r"))
	s.flusher.Flush()
}

func (s *sseWriter) flushPartial() {
	if len(s.buf) > 0 {
		s.data(string(s.buf))
		s.buf = nil
	}
}

func (s *sseWriter) event(name, data string) {
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data)
	s.flusher.Flush()
}
