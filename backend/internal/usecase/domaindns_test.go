package usecase

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
)

var (
	adminCtx = WithUser(context.Background(), User{Login: "boss", IsAdmin: true})
	devCtx   = WithUser(context.Background(), User{Login: "dev"})
)

// dnsServerSvc is a ready server at 1.2.3.4 with example.com connected, where
// developers may use apps.example.com and everything under it.
func dnsServerSvc(t *testing.T) (*ServerService, *fakeRunner, *memServerStore, *fakeDNS) {
	t.Helper()
	svc, runner, store := readyServerSvc(t)
	dns := newFakeDNS()
	zones := NewDNSZoneService(svc.vault, dns, store)
	if _, err := zones.Add(context.Background(), "cloudflare", "example.com", "tok", []string{"apps.example.com"}); err != nil {
		t.Fatal(err)
	}
	svc.UseDNS(zones, dns)
	return svc, runner, store, dns
}

func stepsOf(ctx context.Context, t *testing.T, svc *ServerService, in DomainInput) map[string]string {
	t.Helper()
	art, err := svc.PreviewDomain(ctx, "s1", in)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, st := range art.DNS {
		out[st.Name] = st.Action
	}
	return out
}

func TestDomainDNS_AdminCreatesRecordsInAnyConnectedZone(t *testing.T) {
	svc, runner, store, dns := dnsServerSvc(t)
	in := DomainInput{Host: "example.com", Aliases: []string{"www.example.com"}, Upstream: "3000"}

	if err := svc.AddDomain(adminCtx, "s1", in, io.Discard); err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if dns.records["A example.com"] != "1.2.3.4" || dns.records["A www.example.com"] != "1.2.3.4" {
		t.Errorf("records = %v", dns.records)
	}
	if i, j := slices.Index(dns.calls, "wait A example.com"), slices.Index(dns.calls, "set A example.com in example.com"); i < j {
		t.Error("berth must wait for the record after writing it")
	}
	if runner.script == "" {
		t.Fatal("the domain must still be configured on the server")
	}
	got, _ := store.Get("s1")
	if !slices.Equal(got.Domains[0].ManagedDNS, []string{"example.com", "www.example.com"}) {
		t.Errorf("managed = %v", got.Domains[0].ManagedDNS)
	}
}

func TestDomainDNS_DevelopersOnlyWhereAnAdminAllowed(t *testing.T) {
	svc, _, _, _ := dnsServerSvc(t)
	got := stepsOf(devCtx, t, svc, DomainInput{Host: "shop.apps.example.com", Aliases: []string{"shop.example.com", "shop.other.org"}})
	want := map[string]string{
		"shop.apps.example.com": DNSCreate, // under a domain opened to developers
		"shop.example.com":      DNSManual, // in the zone, but not opened to developers
		"shop.other.org":        DNSManual, // no connected zone
	}
	for name, action := range want {
		if got[name] != action {
			t.Errorf("%s: %s, want %s", name, got[name], action)
		}
	}
	if a := stepsOf(adminCtx, t, svc, DomainInput{Host: "shop.example.com"}); a["shop.example.com"] != DNSCreate {
		t.Errorf("an admin may use the whole zone: %v", a)
	}
}

func TestDomainDNS_NeverReplacesARecordPointingElsewhere(t *testing.T) {
	svc, runner, store, dns := dnsServerSvc(t)
	dns.records["A shop.apps.example.com"] = "9.9.9.9"
	dns.records["CNAME www.example.com"] = "other.host.net"

	err := svc.AddDomain(devCtx, "s1", DomainInput{Host: "shop.apps.example.com", Upstream: "3000"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "already points at A 9.9.9.9") || !strings.Contains(err.Error(), "ask an admin") {
		t.Fatalf("developer: %v", err)
	}
	err = svc.AddDomain(adminCtx, "s1", DomainInput{Host: "www.example.com", Upstream: "3000", ReplaceDNS: false}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "replace the existing record") {
		t.Fatalf("admin without replace: %v", err)
	}
	// A developer asking to replace is ignored.
	if err := svc.AddDomain(devCtx, "s1", DomainInput{Host: "shop.apps.example.com", Upstream: "3000", ReplaceDNS: true}, io.Discard); err == nil {
		t.Fatal("only an admin may replace a record")
	}
	if runner.script != "" || dns.records["A shop.apps.example.com"] != "9.9.9.9" {
		t.Fatal("a refused domain must change neither DNS nor the server")
	}

	if err := svc.AddDomain(adminCtx, "s1", DomainInput{Host: "www.example.com", Upstream: "3000", ReplaceDNS: true}, io.Discard); err != nil {
		t.Fatalf("admin with replace: %v", err)
	}
	if _, ok := dns.records["CNAME www.example.com"]; ok || dns.records["A www.example.com"] != "1.2.3.4" {
		t.Errorf("records = %v", dns.records)
	}
	got, _ := store.Get("s1")
	if len(got.Domains) != 1 {
		t.Fatalf("domains = %+v", got.Domains)
	}
}

func TestDomainDNS_ReadyAndBaseDomainNames(t *testing.T) {
	svc, _, store, dns := dnsServerSvc(t)
	dns.records["A ok.apps.example.com"] = "1.2.3.4"
	s, _ := store.Get("s1")
	s.BaseDomain = &BaseDomain{Name: "srv1.apps.example.com"}
	_ = store.Save(s)
	_ = store.Save(Server{ID: "s2", Name: "srv2", BaseDomain: &BaseDomain{Name: "srv2.apps.example.com"}})

	got := stepsOf(devCtx, t, svc, DomainInput{Host: "ok.apps.example.com", Aliases: []string{"nice.srv1.apps.example.com", "x.srv2.apps.example.com"}})
	if got["ok.apps.example.com"] != DNSReady || got["nice.srv1.apps.example.com"] != DNSCovered || got["x.srv2.apps.example.com"] != DNSConflict {
		t.Errorf("steps = %v", got)
	}
}

func TestDomainDNS_FailedSetupRemovesTheNewRecord(t *testing.T) {
	svc, runner, _, dns := dnsServerSvc(t)
	runner.err = io.ErrUnexpectedEOF
	if err := svc.AddDomain(adminCtx, "s1", DomainInput{Host: "new.example.com", Upstream: "3000"}, io.Discard); err == nil {
		t.Fatal("want the script's failure")
	}
	if _, ok := dns.records["A new.example.com"]; ok {
		t.Error("a record created for a domain that failed must be removed")
	}
}

func TestDomainDNS_RemovingTheDomainReleasesOnlyItsOwnRecords(t *testing.T) {
	svc, _, store, dns := dnsServerSvc(t)
	in := DomainInput{Host: "example.com", Aliases: []string{"www.example.com"}, Upstream: "3000"}
	if err := svc.AddDomain(adminCtx, "s1", in, io.Discard); err != nil {
		t.Fatal(err)
	}
	dns.records["A www.example.com"] = "5.5.5.5" // someone repointed it since

	if err := svc.RemoveDomain(adminCtx, "s1", "example.com", io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, ok := dns.records["A example.com"]; ok {
		t.Error("the record berth wrote must go with the domain")
	}
	if dns.records["A www.example.com"] != "5.5.5.5" {
		t.Error("a record now pointing elsewhere must be left alone")
	}
	if got, _ := store.Get("s1"); len(got.Domains) != 0 {
		t.Errorf("domains = %+v", got.Domains)
	}
}

func TestDomainDNS_DeploymentDomainGetsItsRecord(t *testing.T) {
	svc, _, store, _, _ := deploymentDomainSvc(t, 3000)
	dns := newFakeDNS()
	zones := NewDNSZoneService(svc.servers.vault, dns, store)
	if _, err := zones.Add(context.Background(), "digitalocean", "example.com", "tok", []string{"example.com"}); err != nil {
		t.Fatal(err)
	}
	svc.servers.UseDNS(zones, dns)

	if err := svc.Add(devCtx, "acme", "shop", "dev", DomainInput{Host: "shop.example.com"}, io.Discard); err != nil {
		t.Fatalf("Add: %v", err)
	}
	got, _ := store.Get("s1")
	if dns.records["A shop.example.com"] != "1.2.3.4" || got.Domains[0].Deployment != "mtb-shop" || !slices.Equal(got.Domains[0].ManagedDNS, []string{"shop.example.com"}) {
		t.Fatalf("records %v, domain %+v", dns.records, got.Domains[0])
	}
	if err := svc.Remove(devCtx, "acme", "shop", "dev", "shop.example.com", io.Discard); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := dns.records["A shop.example.com"]; ok {
		t.Error("removing the domain must remove its record")
	}
}

func TestDomainDNS_WithoutZonesEverythingIsManual(t *testing.T) {
	svc, runner, _ := readyServerSvc(t)
	got := stepsOf(adminCtx, t, svc, DomainInput{Host: "app.example.com"})
	if got["app.example.com"] != DNSManual {
		t.Errorf("steps = %v", got)
	}
	if err := svc.AddDomain(adminCtx, "s1", DomainInput{Host: "app.example.com", Upstream: "3000"}, io.Discard); err != nil || runner.script == "" {
		t.Fatalf("the manual way must keep working: %v", err)
	}
}

func TestDNSZone_DeveloperDomains(t *testing.T) {
	svc, _, _, _ := zoneSvc(t)
	z, _ := svc.Add(context.Background(), "cloudflare", "example.com", "t", []string{" *.Apps.Example.com ", "apps.example.com", ""})
	if !slices.Equal(z.DeveloperDomains, []string{"apps.example.com"}) {
		t.Errorf("normalized = %v", z.DeveloperDomains)
	}
	if _, err := svc.SetDeveloperDomains(z.ID, []string{"evil.org"}); err == nil || !IsForbidden(err) {
		t.Errorf("a domain outside the zone: %v", err)
	}
	z, err := svc.SetDeveloperDomains(z.ID, nil)
	if err != nil || len(z.DeveloperDomains) != 0 {
		t.Errorf("clear: %+v, %v", z, err)
	}
}
