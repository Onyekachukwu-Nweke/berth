package usecase

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// wildcardFixture is the base fixture with domain DNS and wildcard
// certificates wired in, and apps.example.com opened to developers.
func wildcardFixture(t *testing.T) baseFixture {
	t.Helper()
	f := newBaseFixture(t)
	f.svc.servers.UseDNS(f.zones, f.dns)
	f.svc.servers.UseCertificates(f.svc)
	zones, err := f.zones.List()
	if err != nil || len(zones) != 1 {
		t.Fatalf("zones = %v, %v", zones, err)
	}
	if _, err := f.zones.SetDeveloperDomains(zones[0].ID, []string{"apps.example.com"}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWildcard_AddsRecordCertificateAndSite(t *testing.T) {
	f := wildcardFixture(t)
	in := DomainInput{Host: "*.Client.Apps.Example.com", Upstream: "3000", Email: "ops@example.com"}

	if err := f.svc.servers.AddDomain(devCtx, "s1", in, io.Discard); err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if f.dns.records["A *.client.apps.example.com"] != "1.2.3.4" {
		t.Errorf("records = %v", f.dns.records)
	}
	if len(f.issuer.reqs) != 1 || f.issuer.reqs[0].Names[0] != "*.client.apps.example.com" {
		t.Fatalf("certificate requests = %+v", f.issuer.reqs)
	}
	if len(f.runner.scripts) != 2 {
		t.Fatalf("scripts = %d, want the certificate then the site", len(f.runner.scripts))
	}
	cert, site := f.runner.scripts[0], f.runner.scripts[1]
	if !strings.Contains(cert, `DIR="/etc/mountabo/certs/client.apps.example.com"`) || strings.Contains(cert, "_wildcard.") {
		t.Errorf("certificate script installs no fallback site and writes the cert:\n%s", cert)
	}
	if !strings.Contains(site, "server_name *.client.apps.example.com") || !strings.Contains(site, "star.client.apps.example.com.conf") {
		t.Errorf("site script:\n%s", site)
	}
	if strings.Contains(site, "certbot certonly") {
		t.Error("a wildcard site must not ask certbot for a certificate")
	}
	got, _ := f.store.Get("s1")
	d := got.Domains[0]
	if d.Host != "*.client.apps.example.com" || d.CertExpires == nil || !d.CertExpires.Equal(certExpiry) {
		t.Errorf("domain = %+v", d)
	}
	if _, ok := domainFor(got, Deployment{Port: 3000}); ok {
		t.Error("a wildcard is no deployment's address")
	}
}

func TestWildcard_Refusals(t *testing.T) {
	f := wildcardFixture(t)
	if err := f.svc.Set(context.Background(), "s1", BaseDomainInput{Name: "base.example.com"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		ctx  context.Context
		host string
		want string
	}{
		{"developer outside the opened domains", devCtx, "*.shop.example.com", "hasn't opened"},
		{"no connected zone", adminCtx, "*.other.org", "connected to berth"},
		{"the server's own base domain", adminCtx, "*.base.example.com", "base domain already"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := f.svc.servers.AddDomain(c.ctx, "s1", DomainInput{Host: c.host, Upstream: "3000"}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			art, err := f.svc.servers.PreviewDomain(c.ctx, "s1", DomainInput{Host: c.host, Upstream: "3000"})
			if err != nil || len(art.DNS) != 1 || art.DNS[0].Action != DNSConflict {
				t.Errorf("preview must block: %+v, %v", art.DNS, err)
			}
		})
	}
	if err := f.svc.servers.AddDomain(adminCtx, "s1", DomainInput{Host: "*.shop.example.com", Upstream: "3000"}, io.Discard); err != nil {
		t.Errorf("an admin may use the whole zone: %v", err)
	}
	if err := validateDomain(DomainInput{Host: "*.x.example.com", Aliases: []string{"y.example.com"}, Upstream: "3000"}); err == nil {
		t.Error("a wildcard takes no aliases")
	}
}

func TestWildcard_RemoveDeletesCertificate(t *testing.T) {
	f := wildcardFixture(t)
	if err := f.svc.servers.AddDomain(adminCtx, "s1", DomainInput{Host: "*.c.example.com", Upstream: "3000"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.servers.RemoveDomain(adminCtx, "s1", "*.c.example.com", io.Discard); err != nil {
		t.Fatalf("RemoveDomain: %v", err)
	}
	if s := f.runner.last(); !strings.Contains(s, "rm -rf \"/etc/mountabo/certs/c.example.com\"") && !strings.Contains(s, "rm -rf /etc/mountabo/certs/c.example.com") {
		t.Errorf("remove script:\n%s", s)
	}
	if _, ok := f.dns.records["A *.c.example.com"]; ok {
		t.Error("berth's own record must be released")
	}
	got, _ := f.store.Get("s1")
	if len(got.Domains) != 0 {
		t.Errorf("domains = %+v", got.Domains)
	}
}

func TestWildcard_RenewedBeforeExpiry(t *testing.T) {
	f := wildcardFixture(t)
	if err := f.svc.servers.AddDomain(adminCtx, "s1", DomainInput{Host: "*.c.example.com", Upstream: "3000"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	now := certExpiry.Add(-40 * 24 * time.Hour)
	f.svc.now = func() time.Time { return now }
	f.svc.maintain(context.Background())
	if len(f.issuer.reqs) != 1 {
		t.Fatalf("renewed too early: %d requests", len(f.issuer.reqs))
	}

	now = certExpiry.Add(-10 * 24 * time.Hour)
	f.issuer.notAfter = certExpiry.Add(90 * 24 * time.Hour)
	f.svc.maintain(context.Background())
	if len(f.issuer.reqs) != 2 {
		t.Fatalf("requests = %d, want a renewal", len(f.issuer.reqs))
	}
	got, _ := f.store.Get("s1")
	if !got.Domains[0].CertExpires.Equal(f.issuer.notAfter) {
		t.Errorf("expiry = %v", got.Domains[0].CertExpires)
	}
	if !strings.Contains(f.runner.last(), `DIR="/etc/mountabo/certs/c.example.com"`) {
		t.Errorf("renewal must install the new certificate:\n%s", f.runner.last())
	}
}
