package http

import (
	"errors"
	"io"
	"log/slog"
	nethttp "net/http"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// DNSHandler serves the DNS zones admins connect and the base domains servers
// get from them. Every route is admin-only.
type DNSHandler struct {
	zones *usecase.DNSZoneService
	base  *usecase.BaseDomainService
	log   *slog.Logger
}

// NewDNSHandler builds the DNS endpoints.
func NewDNSHandler(zones *usecase.DNSZoneService, base *usecase.BaseDomainService, log *slog.Logger) *DNSHandler {
	return &DNSHandler{zones: zones, base: base, log: log}
}

// ListZones returns the connected zones, never their tokens.
func (h *DNSHandler) ListZones(w nethttp.ResponseWriter, _ *nethttp.Request) {
	zones, err := h.zones.List()
	if err != nil {
		h.log.Error("list dns zones", "err", err)
		writeErrorTo(w, h.log, nethttp.StatusInternalServerError, "could not read the DNS zones")
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, map[string][]usecase.DNSZone{"zones": zones})
}

type addZoneRequest struct {
	Provider         string   `json:"provider"`
	Name             string   `json:"name"`
	Token            string   `json:"token"`
	DeveloperDomains []string `json:"developerDomains"`
}

// AddZone connects a zone after checking its token with the provider.
func (h *DNSHandler) AddZone(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req addZoneRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	zone, err := h.zones.Add(r.Context(), req.Provider, req.Name, req.Token, req.DeveloperDomains)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusCreated, zone)
}

type zoneUpdateRequest struct {
	DeveloperDomains []string `json:"developerDomains"`
}

// UpdateZone sets the domains in a zone where developers' own domains get
// their DNS record from Berth.
func (h *DNSHandler) UpdateZone(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req zoneUpdateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	zone, err := h.zones.SetDeveloperDomains(r.PathValue("id"), req.DeveloperDomains)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, zone)
}

// RemoveZone disconnects a zone and forgets its token.
func (h *DNSHandler) RemoveZone(w nethttp.ResponseWriter, r *nethttp.Request) {
	if err := h.zones.Remove(r.PathValue("id")); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(nethttp.StatusNoContent)
}

func (h *DNSHandler) fail(w nethttp.ResponseWriter, err error) {
	switch {
	case usecase.IsForbidden(err):
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, err.Error())
	case errors.Is(err, usecase.ErrZoneNotFound):
		writeErrorTo(w, h.log, nethttp.StatusNotFound, "dns zone not found")
	default:
		h.log.Error("dns zone change failed", "err", err)
		writeErrorTo(w, h.log, nethttp.StatusInternalServerError, "could not save the change")
	}
}

type baseDomainRequest struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Staging bool   `json:"staging"`
}

// SetBaseDomain gives the server a base domain, streaming the live log as SSE.
// It is a POST, which browsers never retry on their own, so a dropped
// connection can't request a second certificate.
func (h *DNSHandler) SetBaseDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req baseDomainRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	id := r.PathValue("id")
	in := usecase.BaseDomainInput{Name: req.Name, Email: req.Email, Staging: req.Staging}
	streamSSE(w, h.log, "base domain is live", func(out io.Writer) error {
		return h.base.Set(r.Context(), id, in, out)
	})
}

// RemoveBaseDomain takes the server's base domain away, streaming the live log
// as SSE.
func (h *DNSHandler) RemoveBaseDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	id := r.PathValue("id")
	streamSSE(w, h.log, "base domain removed", func(out io.Writer) error {
		return h.base.Remove(r.Context(), id, out)
	})
}
