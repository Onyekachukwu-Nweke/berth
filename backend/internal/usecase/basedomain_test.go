package usecase

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeDNS struct {
	records  map[string]string
	calls    []string
	checkErr error
}

func newFakeDNS() *fakeDNS { return &fakeDNS{records: map[string]string{}} }

func (f *fakeDNS) CheckZone(context.Context, DNSCredential) error { return f.checkErr }

func (f *fakeDNS) SetRecord(_ context.Context, cred DNSCredential, rec DNSRecord) error {
	f.calls = append(f.calls, "set "+rec.Type+" "+rec.Name+" in "+cred.Zone)
	f.records[rec.Type+" "+rec.Name] = rec.Content
	return nil
}

func (f *fakeDNS) DeleteRecord(_ context.Context, cred DNSCredential, rec DNSRecord) error {
	f.calls = append(f.calls, "delete "+rec.Type+" "+rec.Name+" in "+cred.Zone)
	delete(f.records, rec.Type+" "+rec.Name)
	return nil
}

func (f *fakeDNS) Records(_ context.Context, _ DNSCredential, kind, name string) ([]string, error) {
	if v, ok := f.records[kind+" "+name]; ok {
		return []string{v}, nil
	}
	return nil, nil
}

func (f *fakeDNS) WaitVisible(_ context.Context, rec DNSRecord) error {
	f.calls = append(f.calls, "wait "+rec.Type+" "+rec.Name)
	return nil
}

// fakeIssuer plays Let's Encrypt: it publishes and withdraws one challenge
// record per name, as the real one does, and hands back a canned certificate.
type fakeIssuer struct {
	reqs     []CertRequest
	notAfter time.Time
	err      error
}

func (f *fakeIssuer) Issue(ctx context.Context, req CertRequest, _ io.Writer) (IssuedCert, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return IssuedCert{}, f.err
	}
	for _, n := range req.Names {
		name := "_acme-challenge." + strings.TrimPrefix(n, "*.")
		if err := req.Challenger.Present(ctx, name, "proof"); err != nil {
			return IssuedCert{}, err
		}
		if err := req.Challenger.CleanUp(ctx, name, "proof"); err != nil {
			return IssuedCert{}, err
		}
	}
	account := req.AccountKey
	if account == "" {
		account = "ACCOUNT-KEY"
	}
	return IssuedCert{CertPEM: "CERT-PEM", KeyPEM: "CERT-PRIVATE-KEY", NotAfter: f.notAfter, AccountKey: account}, nil
}

// scriptRunner keeps every script run, in order. fail, when set, fails the
// scripts it returns an error for.
type scriptRunner struct {
	scripts []string
	fail    func(script string) error
}

func (r *scriptRunner) RunAsRoot(_ context.Context, _ SSHTarget, script string, _ io.Writer) error {
	r.scripts = append(r.scripts, script)
	if r.fail != nil {
		return r.fail(script)
	}
	return nil
}

func (r *scriptRunner) last() string {
	if len(r.scripts) == 0 {
		return ""
	}
	return r.scripts[len(r.scripts)-1]
}

type baseFixture struct {
	svc    *BaseDomainService
	runner *scriptRunner
	store  *memServerStore
	dns    *fakeDNS
	issuer *fakeIssuer
	vault  *fakeVault
	zones  *DNSZoneService
}

var certExpiry = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

// shop/dev runs on s1 on port 3000; bank/prod is on s1 with no published port;
// blog/prod is on another server.
func newBaseFixture(t *testing.T, deps ...Deployment) baseFixture {
	t.Helper()
	if deps == nil {
		deps = []Deployment{
			{Owner: "acme", Repo: "shop", Environment: "dev", ServerID: "s1", DeploymentID: "mtb-aaaaaaaaaaaa", Port: 3000},
			{Owner: "acme", Repo: "bank", Environment: "prod", ServerID: "s1", DeploymentID: "mtb-bbbbbbbbbbbb"},
			{Owner: "acme", Repo: "blog", Environment: "prod", ServerID: "s2", DeploymentID: "mtb-cccccccccccc", Port: 4000},
		}
	}
	store, vault := newMemServerStore(), newFakeVault()
	runner := &scriptRunner{}
	servers := NewServerService(store, fakeProber{}, fakeBootstrapper{}, &fakeApplier{}, runner, fakeKeyMaker{}, fakeLocalKeyProvider{}, vault)
	_ = store.Save(Server{ID: "s1", Name: "srv1", IP: "1.2.3.4", SSHPort: 22, Status: StatusReady})
	_ = vault.SaveSecret(privateKeyKey("s1"), "KEY-PEM")
	dns := newFakeDNS()
	zones := NewDNSZoneService(vault, dns, store)
	if _, err := zones.Add(context.Background(), "cloudflare", "example.com", "cf-token", nil); err != nil {
		t.Fatalf("connect zone: %v", err)
	}
	issuer := &fakeIssuer{notAfter: certExpiry}
	svc := NewBaseDomainService(servers, zones, dns, issuer, listDeployments(deps), vault, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return baseFixture{svc: svc, runner: runner, store: store, dns: dns, issuer: issuer, vault: vault, zones: zones}
}

func TestBaseDomain_SetWritesRecordCertificateAndAddresses(t *testing.T) {
	f := newBaseFixture(t)

	if err := f.svc.Set(context.Background(), "s1", BaseDomainInput{Name: " *.Apps.Example.com. "}, io.Discard); err != nil {
		t.Fatalf("Set: %v", err)
	}

	if got := f.dns.records["A *.apps.example.com"]; got != "1.2.3.4" {
		t.Errorf("wildcard record = %q, want 1.2.3.4", got)
	}
	wantCalls := []string{
		"set A *.apps.example.com in example.com",
		"set TXT _acme-challenge.apps.example.com in example.com",
		"delete TXT _acme-challenge.apps.example.com in example.com",
	}
	if !slices.Equal(f.dns.calls, wantCalls) {
		t.Errorf("DNS calls = %q, want %q", f.dns.calls, wantCalls)
	}
	if len(f.issuer.reqs) != 1 || !slices.Equal(f.issuer.reqs[0].Names, []string{"*.apps.example.com"}) {
		t.Fatalf("certificate requests = %+v, want one for *.apps.example.com", f.issuer.reqs)
	}
	if f.vault.secrets[acmeAccountKey] != "ACCOUNT-KEY" {
		t.Error("a new Let's Encrypt account key must be kept in the vault")
	}

	if len(f.runner.scripts) != 2 {
		t.Fatalf("ran %d scripts, want the certificate install and the addresses", len(f.runner.scripts))
	}
	install := f.runner.scripts[0]
	for _, want := range []string{`DIR="/etc/mountabo/certs/apps.example.com"`, "CERT-PEM", "CERT-PRIVATE-KEY", "umask 077", "systemctl reload nginx", "server_name *.apps.example.com;\n    return 404;"} {
		if !strings.Contains(install, want) {
			t.Errorf("install script missing %q:\n%s", want, install)
		}
	}
	if strings.Contains(install, "cf-token") {
		t.Fatal("the DNS token must never reach the server")
	}
	sites := f.runner.scripts[1]
	for _, want := range []string{"shop-dev.apps.example.com", "127.0.0.1:3000", "ssl_certificate     /etc/mountabo/certs/apps.example.com/fullchain.pem"} {
		if !strings.Contains(sites, want) {
			t.Errorf("address script missing %q:\n%s", want, sites)
		}
	}
	if strings.Contains(sites, "certbot certonly") || strings.Contains(sites, "bank-prod") || strings.Contains(sites, "blog-prod") {
		t.Errorf("only shop/dev on this server publishes a port, and no certbot may run:\n%s", sites)
	}

	got, _ := f.store.Get("s1")
	if got.BaseDomain == nil || got.BaseDomain.Name != "apps.example.com" || !got.BaseDomain.CertExpires.Equal(certExpiry) {
		t.Fatalf("base domain = %+v", got.BaseDomain)
	}
	want := Domain{Host: "shop-dev.apps.example.com", Upstream: "3000", Deployment: "mtb-aaaaaaaaaaaa", Base: true}
	if len(got.Domains) != 1 || got.Domains[0].Host != want.Host || got.Domains[0].Upstream != want.Upstream ||
		got.Domains[0].Deployment != want.Deployment || !got.Domains[0].Base {
		t.Fatalf("domains = %+v, want %+v", got.Domains, want)
	}
}

func TestBaseDomain_SetReusesTheAccountKey(t *testing.T) {
	f := newBaseFixture(t)
	_ = f.vault.SaveSecret(acmeAccountKey, "EXISTING")
	if err := f.svc.Set(context.Background(), "s1", BaseDomainInput{Name: "apps.example.com"}, io.Discard); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if f.issuer.reqs[0].AccountKey != "EXISTING" {
		t.Errorf("account key = %q, want the stored one", f.issuer.reqs[0].AccountKey)
	}
}

func TestBaseDomain_SetRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f baseFixture)
		input string
		want  string
	}{
		{"no zone covers it", nil, "apps.other.org", "no connected DNS zone covers apps.other.org"},
		{"not a domain", nil, "not a domain", "invalid base domain"},
		{"another name is set", func(f baseFixture) {
			s, _ := f.store.Get("s1")
			s.BaseDomain = &BaseDomain{Name: "old.example.com"}
			_ = f.store.Save(s)
		}, "apps.example.com", "already has the base domain old.example.com"},
		{"another server has it", func(f baseFixture) {
			_ = f.store.Save(Server{ID: "s2", Name: "srv2", BaseDomain: &BaseDomain{Name: "apps.example.com"}})
		}, "eu.apps.example.com", "overlaps apps.example.com, the base domain of srv2"},
		{"the server address is a hostname", func(f baseFixture) {
			s, _ := f.store.Get("s1")
			s.IP = "box.example.net"
			_ = f.store.Save(s)
		}, "apps.example.com", "not an IP address"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBaseFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			err := f.svc.Set(context.Background(), "s1", BaseDomainInput{Name: tc.input}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(f.runner.scripts) != 0 || len(f.dns.calls) != 0 || len(f.issuer.reqs) != 0 {
				t.Error("a refused base domain must touch neither the server, DNS nor Let's Encrypt")
			}
		})
	}
}

func TestBaseDomain_RemoveTakesEverythingDown(t *testing.T) {
	f := newBaseFixture(t)
	ctx := context.Background()
	if err := f.svc.Set(ctx, "s1", BaseDomainInput{Name: "apps.example.com"}, io.Discard); err != nil {
		t.Fatalf("Set: %v", err)
	}
	s, _ := f.store.Get("s1")
	s.Domains = append(s.Domains, Domain{Host: "shop.com", Upstream: "3000", Deployment: "mtb-aaaaaaaaaaaa"})
	_ = f.store.Save(s)

	if err := f.svc.Remove(ctx, "s1", io.Discard); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	script := f.runner.last()
	for _, want := range []string{"/etc/nginx/sites-available/shop-dev.apps.example.com.conf", "/etc/nginx/sites-available/_wildcard.apps.example.com.conf", `rm -rf "/etc/mountabo/certs/apps.example.com"`} {
		if !strings.Contains(script, want) {
			t.Errorf("remove script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "shop.com") {
		t.Error("a custom domain must stay")
	}
	if strings.Index(script, "sites-available") > strings.Index(script, "rm -rf") {
		t.Error("sites must go before the certificate they use, or nginx refuses its config")
	}
	if _, ok := f.dns.records["A *.apps.example.com"]; ok {
		t.Error("the wildcard record must be deleted")
	}
	got, _ := f.store.Get("s1")
	if got.BaseDomain != nil || len(got.Domains) != 1 || got.Domains[0].Host != "shop.com" {
		t.Fatalf("after removal: base %+v, domains %+v", got.BaseDomain, got.Domains)
	}
}

func TestBaseDomain_SyncIsQuietWhenNothingChanged(t *testing.T) {
	f := newBaseFixture(t)
	ctx := context.Background()
	if err := f.svc.Set(ctx, "s1", BaseDomainInput{Name: "apps.example.com"}, io.Discard); err != nil {
		t.Fatalf("Set: %v", err)
	}
	ran := len(f.runner.scripts)
	if err := f.svc.SyncBaseHosts(ctx, "s1", io.Discard); err != nil {
		t.Fatalf("SyncBaseHosts: %v", err)
	}
	if len(f.runner.scripts) != ran {
		t.Error("nothing changed, so nothing may run on the server")
	}
}

func TestBaseDomain_SyncSkipsServersWithoutOne(t *testing.T) {
	f := newBaseFixture(t)
	if err := f.svc.SyncBaseHosts(context.Background(), "s1", io.Discard); err != nil {
		t.Fatalf("SyncBaseHosts: %v", err)
	}
	if len(f.runner.scripts) != 0 {
		t.Error("a server with no base domain must be left alone")
	}
}

func TestBaseDomain_MaintainRenewsAndBacksOff(t *testing.T) {
	f := newBaseFixture(t)
	ctx := context.Background()
	if err := f.svc.Set(ctx, "s1", BaseDomainInput{Name: "apps.example.com"}, io.Discard); err != nil {
		t.Fatalf("Set: %v", err)
	}
	now := certExpiry.Add(-40 * 24 * time.Hour)
	f.svc.now = func() time.Time { return now }

	f.svc.maintain(ctx)
	if len(f.issuer.reqs) != 1 {
		t.Fatal("40 days before expiry is too early to renew")
	}

	now = certExpiry.Add(-10 * 24 * time.Hour)
	f.issuer.err = errors.New("rate limited")
	f.svc.maintain(ctx)
	f.svc.maintain(ctx)
	if len(f.issuer.reqs) != 2 {
		t.Fatalf("issued %d times, want one failed attempt and then a pause", len(f.issuer.reqs)-1)
	}

	now = now.Add(retryAfter)
	f.issuer.err = nil
	f.issuer.notAfter = certExpiry.Add(90 * 24 * time.Hour)
	f.svc.maintain(ctx)
	if len(f.issuer.reqs) != 3 {
		t.Fatal("the renewal must be retried once the pause is over")
	}
	got, _ := f.store.Get("s1")
	if !got.BaseDomain.CertExpires.Equal(f.issuer.notAfter) {
		t.Errorf("expiry = %v, want the renewed %v", got.BaseDomain.CertExpires, f.issuer.notAfter)
	}
	if !strings.Contains(f.runner.last(), "CERT-PEM") {
		t.Error("the renewed certificate must be installed")
	}
}

func TestPlanBaseHosts(t *testing.T) {
	base := &BaseDomain{Name: "apps.example.com"}
	dep := func(owner, repo, env, id string, port int) Deployment {
		return Deployment{Owner: owner, Repo: repo, Environment: env, ServerID: "s1", DeploymentID: id, Port: port}
	}

	t.Run("names collide", func(t *testing.T) {
		server := Server{ID: "s1", BaseDomain: base, Domains: []Domain{{Host: "web-prod.apps.example.com", Upstream: "9000"}}}
		write, remove := planBaseHosts(server, []Deployment{
			dep("acme", "web", "prod", "mtb-111111aaaaaa", 3000),
			dep("acme", "api", "prod", "mtb-222222bbbbbb", 3001),
			dep("other", "api", "prod", "mtb-333333cccccc", 3002),
		})
		hosts := map[string]string{}
		for _, d := range write {
			hosts[d.Deployment] = d.Host
		}
		want := map[string]string{
			"mtb-111111aaaaaa": "web-prod-111111.apps.example.com", // a custom domain holds the plain name
			"mtb-222222bbbbbb": "api-prod.apps.example.com",
			"mtb-333333cccccc": "api-prod-333333.apps.example.com", // same repo name under another account
		}
		if len(remove) != 0 || len(hosts) != len(want) {
			t.Fatalf("write %+v remove %+v", write, remove)
		}
		for id, h := range want {
			if hosts[id] != h {
				t.Errorf("%s = %q, want %q", id, hosts[id], h)
			}
		}
	})

	t.Run("addresses follow their deployment", func(t *testing.T) {
		server := Server{ID: "s1", BaseDomain: base, Domains: []Domain{
			{Host: "keep.apps.example.com", Upstream: "3000", Deployment: "mtb-keep", Base: true},
			{Host: "moved.apps.example.com", Upstream: "3000", Deployment: "mtb-moved", Base: true},
			{Host: "gone.apps.example.com", Upstream: "3000", Deployment: "mtb-gone", Base: true},
			{Host: "noport.apps.example.com", Upstream: "3000", Deployment: "mtb-noport", Base: true},
		}}
		write, remove := planBaseHosts(server, []Deployment{
			dep("a", "keep", "prod", "mtb-keep", 3000),
			dep("a", "moved", "prod", "mtb-moved", 4000),
			dep("a", "noport", "prod", "mtb-noport", 0),
		})
		if len(write) != 1 || write[0].Host != "moved.apps.example.com" || write[0].Upstream != "4000" {
			t.Errorf("write = %+v, want only the moved address on 4000", write)
		}
		var removed []string
		for _, d := range remove {
			removed = append(removed, d.Host)
		}
		slices.Sort(removed)
		if !slices.Equal(removed, []string{"gone.apps.example.com", "noport.apps.example.com"}) {
			t.Errorf("remove = %v", removed)
		}
	})
}

func TestBaseLabel(t *testing.T) {
	cases := map[string]string{
		"crunchies-ui-dev":      "crunchies-ui-dev",
		"My_Repo.v2--Staging":   "my-repo-v2-staging",
		"--x--":                 "x",
		"___":                   "",
		strings.Repeat("a", 70): strings.Repeat("a", 56),
	}
	for in, want := range cases {
		if got := baseLabel(in); got != want {
			t.Errorf("baseLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWildcardRecord(t *testing.T) {
	if r, err := wildcardRecord("a.example.com", "203.0.113.7"); err != nil || r.Type != "A" || r.Name != "*.a.example.com" || r.Content != "203.0.113.7" {
		t.Errorf("IPv4: %+v, %v", r, err)
	}
	if r, err := wildcardRecord("a.example.com", "2001:db8::1"); err != nil || r.Type != "AAAA" {
		t.Errorf("IPv6: %+v, %v", r, err)
	}
	if _, err := wildcardRecord("a.example.com", "box.example.net"); err == nil {
		t.Error("a hostname is not an address a record can hold")
	}
}

func TestDomainFor_PrefersCustomOverBase(t *testing.T) {
	dep := Deployment{Owner: "acme", Repo: "shop", Environment: "dev", DeploymentID: "mtb-shop", Port: 3000}
	server := Server{Domains: []Domain{
		{Host: "shop-dev.apps.example.com", Upstream: "3000", Deployment: "mtb-shop", Base: true},
		{Host: "legacy.example.com", Upstream: "3000"},
	}}
	if d, _ := domainFor(server, dep); d.Host != "legacy.example.com" {
		t.Errorf("got %s, want the custom domain over the automatic address", d.Host)
	}
	server.Domains = append(server.Domains, Domain{Host: "shop.example.com", Upstream: "3000", Deployment: "mtb-shop"})
	if d, _ := domainFor(server, dep); d.Host != "shop.example.com" {
		t.Errorf("got %s, want the tagged custom domain", d.Host)
	}
	server.Domains = server.Domains[:1]
	if d, ok := domainFor(server, dep); !ok || d.Host != "shop-dev.apps.example.com" {
		t.Errorf("got %s, want the automatic address when it is the only one", d.Host)
	}
}

func TestBaseHosts_CannotBeTakenOrRemovedByHand(t *testing.T) {
	ctx := context.Background()
	baseHost := Domain{Host: "shop-dev.apps.example.com", Upstream: "3000", Deployment: "mtb-shop", Base: true}

	svc, runner, store, _, _ := deploymentDomainSvc(t, 3000)
	s, _ := store.Get("s1")
	s.Domains = []Domain{baseHost}
	_ = store.Save(s)

	if err := svc.Remove(ctx, "acme", "shop", "dev", baseHost.Host, io.Discard); err == nil || !strings.Contains(err.Error(), "automatic address") {
		t.Errorf("deployment remove: %v", err)
	}
	if err := svc.Add(ctx, "acme", "shop", "dev", DomainInput{Host: baseHost.Host}, io.Discard); err == nil || !strings.Contains(err.Error(), "automatic address") {
		t.Errorf("deployment add: %v", err)
	}
	if err := svc.servers.RemoveDomain(ctx, "s1", baseHost.Host, io.Discard); err == nil || !strings.Contains(err.Error(), "automatic address") {
		t.Errorf("admin remove: %v", err)
	}
	if err := svc.servers.AddDomain(ctx, "s1", DomainInput{Host: "x.example.com", Aliases: []string{baseHost.Host}, Upstream: "3000"}, io.Discard); err == nil || !strings.Contains(err.Error(), "automatic address") {
		t.Errorf("admin add: %v", err)
	}
	if runner.script != "" {
		t.Error("nothing may run on the server")
	}
}

func TestSetProxy_KeepsTheBaseCertificate(t *testing.T) {
	svc, runner, store := readyServerSvc(t)
	s, _ := store.Get("s1")
	s.BaseDomain = &BaseDomain{Name: "apps.example.com"}
	s.Domains = []Domain{
		{Host: "shop-dev.apps.example.com", Upstream: "3000", Deployment: "mtb-shop", Base: true},
		{Host: "shop.com", Upstream: "3000"},
	}
	_ = store.Save(s)

	if err := svc.SetProxy(context.Background(), "s1", ProxyTraefik, io.Discard); err != nil {
		t.Fatalf("to traefik: %v", err)
	}
	for _, want := range []string{"/etc/mountabo/traefik/dynamic/certs-apps.example.com.yml", "certFile: /etc/traefik/certs/apps.example.com/fullchain.pem", "tls: {}", "certResolver: letsencrypt"} {
		if !strings.Contains(runner.script, want) {
			t.Errorf("traefik switch missing %q", want)
		}
	}

	if err := svc.SetProxy(context.Background(), "s1", ProxyNginx, io.Discard); err != nil {
		t.Fatalf("to nginx: %v", err)
	}
	if !strings.Contains(runner.script, "ssl_certificate     /etc/mountabo/certs/apps.example.com/fullchain.pem") {
		t.Error("nginx must serve the automatic address with the base certificate")
	}
	if strings.Count(runner.script, "certbot certonly") != 1 {
		t.Error("only the custom domain may ask certbot for a certificate")
	}
}
