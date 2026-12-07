package http

import (
	"errors"
	"log/slog"
	nethttp "net/http"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// AuthHandler serves sign-in, the current user, and the deploy-target lookup.
type AuthHandler struct {
	auth    *usecase.AuthService
	access  *usecase.AccessService
	app     AppInfo
	targets *usecase.TargetResolver
	log     *slog.Logger
}

// AppInfo is the public side of the GitHub App, read on every request because
// first-run setup can configure it after start-up.
type AppInfo struct {
	ClientID   func() string
	Slug       func() string
	Configured func() bool
}

// NewAuthHandler builds the auth endpoints. The client id and slug are public:
// the web app needs them to start sign-in and to link to the App's install page.
func NewAuthHandler(auth *usecase.AuthService, access *usecase.AccessService, app AppInfo, targets *usecase.TargetResolver, log *slog.Logger) *AuthHandler {
	return &AuthHandler{auth: auth, access: access, app: app, targets: targets, log: log}
}

// Config returns the public sign-in settings, and whether setup is still due.
func (h *AuthHandler) Config(w nethttp.ResponseWriter, _ *nethttp.Request) {
	slug, install := h.app.Slug(), ""
	if slug != "" {
		install = "https://github.com/apps/" + slug + "/installations/new"
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, map[string]any{
		"clientId": h.app.ClientID(), "appSlug": slug, "installUrl": install, "configured": h.app.Configured(),
	})
}

// Login completes GitHub sign-in and returns a session for the web app to keep
// in an httpOnly cookie. The token never reaches browser JavaScript.
func (h *AuthHandler) Login(w nethttp.ResponseWriter, r *nethttp.Request) {
	var req struct {
		Code        string `json:"code"`
		RedirectURI string `json:"redirectUri"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Code == "" {
		writeErrorTo(w, h.log, nethttp.StatusBadRequest, "missing authorization code")
		return
	}
	session, err := h.auth.Login(r.Context(), req.Code, req.RedirectURI)
	if errors.Is(err, usecase.ErrNoAccess) {
		writeErrorTo(w, h.log, nethttp.StatusForbidden, "no_access")
		return
	}
	if errors.Is(err, usecase.ErrRevoked) {
		writeErrorTo(w, h.log, nethttp.StatusForbidden, "removed")
		return
	}
	if err != nil {
		h.log.Error("sign-in failed", "err", err)
		writeErrorTo(w, h.log, nethttp.StatusBadGateway, "could not complete sign-in with GitHub")
		return
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, session)
}

// Me returns the signed-in user.
func (h *AuthHandler) Me(w nethttp.ResponseWriter, r *nethttp.Request) {
	u, _ := usecase.UserFrom(r.Context())
	writeJSONTo(w, h.log, nethttp.StatusOK, u)
}

// Logout ends the caller's session.
func (h *AuthHandler) Logout(w nethttp.ResponseWriter, r *nethttp.Request) {
	if err := h.auth.Logout(bearer(r)); err != nil {
		h.log.Error("logout failed", "err", err)
	}
	w.WriteHeader(nethttp.StatusNoContent)
}

// Targets resolves where each configured environment of a repo deploys, so the
// deploy form can offer environments instead of servers.
func (h *AuthHandler) Targets(w nethttp.ResponseWriter, r *nethttp.Request) {
	u, _ := usecase.UserFrom(r.Context())
	view, err := h.targets.Resolve(r.Context(), u, r.PathValue("owner"), r.PathValue("repo"))
	if usecase.IsForbidden(err) {
		writeErrorTo(w, h.log, nethttp.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		h.log.Error("resolve targets failed", "err", err)
		writeErrorTo(w, h.log, nethttp.StatusInternalServerError, "could not resolve targets")
		return
	}
	if view.Targets == nil {
		view.Targets = []usecase.Target{}
	}
	writeJSONTo(w, h.log, nethttp.StatusOK, view)
}
