package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"
)

type fakeAppCfg struct {
	id   int64
	slug string
	key  string
}

func (f *fakeAppCfg) Configure(id int64, slug, key string) error {
	if id == 0 || key == "" {
		return errors.New("missing")
	}
	f.id, f.slug, f.key = id, slug, key
	return nil
}
func (f *fakeAppCfg) Configured() bool { return f.key != "" }

type fakeOAuthCfg struct{ id, secret string }

func (f *fakeOAuthCfg) Configure(id, secret string) { f.id, f.secret = id, secret }

type fakeConverter struct {
	creds AppCredentials
	err   error
	codes []string
}

func (f *fakeConverter) Convert(_ context.Context, code string) (AppCredentials, error) {
	f.codes = append(f.codes, code)
	return f.creds, f.err
}

type fakeGranter struct{ logins []string }

func (f *fakeGranter) GrantAdmins(l []string) { f.logins = append(f.logins, l...) }

type setupFixture struct {
	svc   *SetupService
	app   *fakeAppCfg
	oauth *fakeOAuthCfg
	conv  *fakeConverter
	vault *fakeVault
	admin *fakeGranter
}

func newSetup(token string) *setupFixture {
	f := &setupFixture{app: &fakeAppCfg{}, oauth: &fakeOAuthCfg{}, vault: newFakeVault(), admin: &fakeGranter{}}
	f.conv = &fakeConverter{creds: AppCredentials{ID: 42, Slug: "berth-acme", ClientID: "Iv1.abc", ClientSecret: "shh", PrivateKey: "PEM", Owner: "acme"}}
	f.svc = NewSetupService(f.app, f.oauth, f.conv, f.vault, f.admin, token, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

var okStart = SetupStart{Token: "tok", Origin: "https://berth.example.com", Org: "Acme", Name: "Berth Acme", Admins: []string{"boss", " "}}

func TestSetupStart_RefusesWithoutTheRightToken(t *testing.T) {
	for _, tc := range []struct{ server, given string }{{"tok", "wrong"}, {"tok", ""}, {"", ""}} {
		f := newSetup(tc.server)
		in := okStart
		in.Token = tc.given
		if _, err := f.svc.Start(in); !IsForbidden(err) {
			t.Errorf("server token %q, given %q: err = %v, want a refusal", tc.server, tc.given, err)
		}
	}
}

func TestSetupStart_ValidatesInput(t *testing.T) {
	f := newSetup("tok")
	bad := []func(*SetupStart){
		func(s *SetupStart) { s.Origin = "https://berth.example.com/path" },
		func(s *SetupStart) { s.Origin = "javascript:alert(1)" },
		func(s *SetupStart) { s.Org = "not an org" },
		func(s *SetupStart) { s.Name = "" },
		func(s *SetupStart) { s.Name = strings.Repeat("x", 35) },
		func(s *SetupStart) { s.Admins = nil },
		func(s *SetupStart) { s.Admins = []string{"bad login"} },
	}
	for i, mutate := range bad {
		in := okStart
		mutate(&in)
		if _, err := f.svc.Start(in); !IsForbidden(err) {
			t.Errorf("case %d: err = %v, want a refusal", i, err)
		}
	}
}

// The form posts to the org's "new App" page with a state, and the manifest
// points GitHub back at this Berth with the permissions deploys need.
func TestSetupStart_BuildsTheManifestForm(t *testing.T) {
	f := newSetup("tok")
	form, err := f.svc.Start(okStart)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(form.Action)
	if err != nil || u.Host != "github.com" || u.Path != "/organizations/acme/settings/apps/new" || len(u.Query().Get("state")) != 64 {
		t.Fatalf("action = %q", form.Action)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(form.Manifest), &m); err != nil {
		t.Fatal(err)
	}
	if m["redirect_url"] != "https://berth.example.com/setup/github/callback" || m["public"] != true || m["name"] != "Berth Acme" {
		t.Errorf("manifest = %v", m)
	}
	cb, ok := m["callback_urls"].([]any)
	if !ok || len(cb) != 1 || cb[0] != "https://berth.example.com/api/auth/callback" {
		t.Errorf("callback_urls = %v", cb)
	}
	perms, ok := m["default_permissions"].(map[string]any)
	if !ok {
		t.Fatalf("default_permissions = %v", m["default_permissions"])
	}
	for k, want := range map[string]string{"administration": "write", "contents": "write", "secrets": "write", "environments": "write", "workflows": "write", "actions": "read", "metadata": "read"} {
		if perms[k] != want {
			t.Errorf("permission %s = %v, want %s", k, perms[k], want)
		}
	}
	if hook, ok := m["hook_attributes"].(map[string]any); !ok || hook["active"] != false {
		t.Errorf("webhook should be off: %v", hook)
	}

	// A personal account posts to the user's own "new App" page.
	in := okStart
	in.Org = ""
	form, _ = f.svc.Start(in)
	if !strings.HasPrefix(form.Action, "https://github.com/settings/apps/new?state=") {
		t.Errorf("personal action = %q", form.Action)
	}
}

func stateOf(t *testing.T, form SetupForm) string {
	t.Helper()
	u, _ := url.Parse(form.Action)
	return u.Query().Get("state")
}

// Completing saves the App sealed, switches sign-in on, makes the named
// admins, and points at the App's install page. It can't run twice.
func TestSetupComplete_SavesConfiguresAndLocks(t *testing.T) {
	f := newSetup("tok")
	form, _ := f.svc.Start(okStart)

	done, err := f.svc.Complete(context.Background(), "code-1", stateOf(t, form))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if done.InstallURL != "https://github.com/apps/berth-acme/installations/new" || done.Owner != "acme" {
		t.Errorf("done = %+v", done)
	}
	if f.app.id != 42 || f.app.key != "PEM" || f.oauth.id != "Iv1.abc" || f.oauth.secret != "shh" {
		t.Errorf("not configured: app %+v oauth %+v", f.app, f.oauth)
	}
	if len(f.admin.logins) != 1 || f.admin.logins[0] != "boss" {
		t.Errorf("admins granted = %v", f.admin.logins)
	}
	if _, ok := f.vault.secrets[setupAppKey]; !ok {
		t.Error("App credentials not saved to the vault")
	}
	if !f.svc.Configured() {
		t.Error("not configured after Complete")
	}
	if _, err := f.svc.Start(okStart); !errors.Is(err, ErrSetupDone) {
		t.Errorf("Start after setup = %v, want ErrSetupDone", err)
	}
	if _, err := f.svc.Complete(context.Background(), "code-2", stateOf(t, form)); !errors.Is(err, ErrSetupDone) {
		t.Errorf("Complete after setup = %v, want ErrSetupDone", err)
	}
}

func TestSetupComplete_StateIsSingleUseAndExpires(t *testing.T) {
	f := newSetup("tok")
	if _, err := f.svc.Complete(context.Background(), "code", "made-up"); !IsForbidden(err) {
		t.Errorf("unknown state = %v, want a refusal", err)
	}

	// Single use: a failed exchange still spends the state.
	form, _ := f.svc.Start(okStart)
	f.conv.err = errors.New("github said no")
	if _, err := f.svc.Complete(context.Background(), "code", stateOf(t, form)); err == nil {
		t.Fatal("want the converter's error")
	}
	f.conv.err = nil
	if _, err := f.svc.Complete(context.Background(), "code", stateOf(t, form)); !IsForbidden(err) {
		t.Errorf("reused state = %v, want a refusal", err)
	}
	if f.app.Configured() {
		t.Error("configured after a failed exchange")
	}

	// Expired: older than GitHub's hour.
	form, _ = f.svc.Start(okStart)
	start := time.Now()
	f.svc.now = func() time.Time { return start.Add(setupStateTTL + time.Minute) }
	if _, err := f.svc.Complete(context.Background(), "code", stateOf(t, form)); !IsForbidden(err) {
		t.Errorf("expired state = %v, want a refusal", err)
	}
}

// After a restart, Load brings back the App and the admins setup saved.
func TestSetupLoad_RestoresAfterRestart(t *testing.T) {
	f := newSetup("tok")
	form, _ := f.svc.Start(okStart)
	if _, err := f.svc.Complete(context.Background(), "code", stateOf(t, form)); err != nil {
		t.Fatal(err)
	}

	again := &setupFixture{app: &fakeAppCfg{}, oauth: &fakeOAuthCfg{}, vault: f.vault, admin: &fakeGranter{}}
	again.svc = NewSetupService(again.app, again.oauth, &fakeConverter{}, again.vault, again.admin, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := again.svc.Load(); err != nil {
		t.Fatal(err)
	}
	if again.app.id != 42 || again.oauth.secret != "shh" || len(again.admin.logins) != 1 {
		t.Errorf("after restart: app %+v oauth %+v admins %v", again.app, again.oauth, again.admin.logins)
	}
}

// An App configured from the environment wins over a saved one, and setup is
// closed.
func TestSetupLoad_EnvironmentAppWins(t *testing.T) {
	f := newSetup("tok")
	_ = f.app.Configure(7, "from-env", "ENVPEM")
	_ = f.vault.SaveSecret(setupAppKey, `{"id":42,"slug":"saved","clientId":"x","clientSecret":"y","privateKey":"PEM"}`)
	if err := f.svc.Load(); err != nil {
		t.Fatal(err)
	}
	if f.app.id != 7 {
		t.Errorf("app id = %d, want the environment's 7", f.app.id)
	}
	if _, err := f.svc.Start(okStart); !errors.Is(err, ErrSetupDone) {
		t.Errorf("Start = %v, want ErrSetupDone", err)
	}
}
