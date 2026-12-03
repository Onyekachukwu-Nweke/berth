package http

import (
	"errors"
	"log/slog"
	nethttp "net/http"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// SetupHandler serves first-run setup: registering Berth's GitHub App from a
// manifest. Every route refuses once an App is configured.
type SetupHandler struct {
	setup *usecase.SetupService
	log   *slog.Logger
}

// NewSetupHandler builds the setup endpoints.
func NewSetupHandler(setup *usecase.SetupService, log *slog.Logger) *SetupHandler {
	return &SetupHandler{setup: setup, log: log}
}

// Status says whether setup is still needed: GET /api/setup/status.
func (h *SetupHandler) Status(w nethttp.ResponseWriter, _ *nethttp.Request) {
	writeJSONTo(w, h.log, nethttp.StatusOK, map[string]bool{"configured": h.setup.Configured()})
}

// Start checks the setup token and returns the manifest form to POST to
// GitHub: POST /api/setup/start {token, origin, org, name, admins}.
func (h *SetupHandler) Start(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req struct {
		Token  string   `json:"token"`
		Origin string   `json:"origin"`
		Org    string   `json:"org"`
		Name   string   `json:"name"`
		Admins []string `json:"admins"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	form, err := h.setup.Start(usecase.SetupStart{Token: req.Token, Origin: req.Origin, Org: req.Org, Name: req.Name, Admins: req.Admins})
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, form)
}

// Complete trades GitHub's code for the App: POST /api/setup/complete
// {code, state}. Only the web app's callback route calls it.
func (h *SetupHandler) Complete(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "invalid request body")
		return
	}
	done, err := h.setup.Complete(r.Context(), req.Code, req.State)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, done)
}

func (h *SetupHandler) fail(w nethttp.ResponseWriter, err error) {
	switch {
	case errors.Is(err, usecase.ErrSetupDone):
		writeErrorTo(w, h.log, nethttp.StatusConflict, err.Error())
	case usecase.IsForbidden(err):
		writeErrorTo(w, h.log, nethttp.StatusForbidden, err.Error())
	default:
		h.log.Error("setup failed", "err", err)
		writeErrorTo(w, h.log, nethttp.StatusBadGateway, "couldn't finish registering the GitHub App; start setup again")
	}
}
