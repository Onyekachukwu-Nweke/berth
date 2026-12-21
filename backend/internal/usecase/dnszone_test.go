package usecase

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func zoneSvc(t *testing.T) (*DNSZoneService, *fakeDNS, *fakeVault, *memServerStore) {
	t.Helper()
	dns, vault, store := newFakeDNS(), newFakeVault(), newMemServerStore()
	return NewDNSZoneService(vault, dns, store), dns, vault, store
}

func TestDNSZone_AddListRemove(t *testing.T) {
	svc, _, vault, _ := zoneSvc(t)
	ctx := context.Background()

	z, err := svc.Add(ctx, " Cloudflare ", "Example.COM.", " tok ", nil)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if z.Provider != DNSCloudflare || z.Name != "example.com" || z.ID == "" {
		t.Errorf("zone = %+v", z)
	}
	if !strings.Contains(vault.secrets[dnsZonesKey], `"token":"tok"`) {
		t.Error("the token must be sealed in the vault")
	}
	zones, _ := svc.List()
	if len(zones) != 1 || zones[0].Name != "example.com" {
		t.Fatalf("List = %+v", zones)
	}
	if err := svc.Remove(z.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := svc.Remove(z.ID); !errors.Is(err, ErrZoneNotFound) {
		t.Errorf("second Remove = %v, want not found", err)
	}
}

func TestDNSZone_AddRefusals(t *testing.T) {
	cases := []struct {
		provider, name, token string
		checkErr              error
		want                  string
	}{
		{"route53", "example.com", "t", nil, "unknown DNS provider"},
		{"cloudflare", "localhost", "t", nil, "invalid zone"},
		{"digitalocean", "example.com", " ", nil, "token is required"},
		{"cloudflare", "example.com", "t", errors.New("Invalid API Token"), "check example.com on cloudflare: Invalid API Token"},
	}
	for _, tc := range cases {
		svc, dns, _, _ := zoneSvc(t)
		dns.checkErr = tc.checkErr
		_, err := svc.Add(context.Background(), tc.provider, tc.name, tc.token, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !IsForbidden(err) {
			t.Errorf("Add(%s, %s) = %v, want a refusal with %q", tc.provider, tc.name, err, tc.want)
		}
		if zones, _ := svc.List(); len(zones) != 0 {
			t.Errorf("a refused zone must not be saved: %+v", zones)
		}
	}
}

func TestDNSZone_RefusesDuplicatesAndZonesInUse(t *testing.T) {
	svc, _, _, store := zoneSvc(t)
	ctx := context.Background()
	z, _ := svc.Add(ctx, "cloudflare", "example.com", "t", nil)
	if _, err := svc.Add(ctx, "digitalocean", "example.com", "t2", nil); err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Errorf("duplicate: %v", err)
	}
	_ = store.Save(Server{ID: "s1", Name: "srv1", BaseDomain: &BaseDomain{Name: "apps.example.com", ZoneID: z.ID}})
	if err := svc.Remove(z.ID); err == nil || !strings.Contains(err.Error(), "srv1 uses this zone") {
		t.Errorf("in use: %v", err)
	}
}

func TestDNSZone_CoveringPicksTheClosestZone(t *testing.T) {
	svc, _, _, _ := zoneSvc(t)
	ctx := context.Background()
	_, _ = svc.Add(ctx, "cloudflare", "example.com", "outer", nil)
	_, _ = svc.Add(ctx, "digitalocean", "apps.example.com", "inner", nil)

	for name, want := range map[string]string{
		"x.apps.example.com": "apps.example.com",
		"apps.example.com":   "apps.example.com",
		"eu.example.com":     "example.com",
	} {
		z, ok, err := svc.covering(name)
		if err != nil || !ok || z.Name != want {
			t.Errorf("covering(%s) = %s, %v, %v; want %s", name, z.Name, ok, err, want)
		}
	}
	if _, ok, _ := svc.covering("badexample.com"); ok {
		t.Error("a name that only ends in the same letters is not inside the zone")
	}
}

// brokenVault fails reads, as a database outage would.
type brokenVault struct{ fakeVault }

func (brokenVault) LoadSecret(string) (string, error) { return "", errors.New("connection refused") }

func TestDNSZone_AFailedReadIsNeverSavedOver(t *testing.T) {
	vault := &brokenVault{fakeVault: fakeVault{secrets: map[string]string{dnsZonesKey: `[{"id":"z1"}]`}}}
	svc := NewDNSZoneService(vault, newFakeDNS(), newMemServerStore())
	if _, err := svc.Add(context.Background(), "cloudflare", "example.com", "t", nil); err == nil {
		t.Fatal("Add must fail when the zones can't be read")
	}
	if vault.secrets[dnsZonesKey] != `[{"id":"z1"}]` {
		t.Error("the stored zones were overwritten")
	}
}
