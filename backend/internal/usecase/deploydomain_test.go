package usecase

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type fakePortReader struct {
	ports []int
	id    string
	calls int
}

func (f *fakePortReader) DeploymentPorts(_ context.Context, _ SSHTarget, id string) ([]int, error) {
	f.id = id
	f.calls++
	return f.ports, nil
}

type fakeListening struct{ ports []int }

func (f fakeListening) ListeningPorts(context.Context, SSHTarget) ([]int, error) { return f.ports, nil }

type fakePortSetter struct {
	set map[string]int
}

func (f *fakePortSetter) SetPort(owner, repo, environment string, port int) (bool, error) {
	f.set[owner+"/"+repo+"/"+environment] = port
	return true, nil
}

// shop/dev was deployed with host ports 3000 and 3001 and publishes whatever
// the test passes; another client's app runs on 8080. The server listens on 22,
// 8080 and 3001.
func deploymentDomainSvc(t *testing.T, published ...int) (*DeploymentDomainService, *fakeRunner, *memServerStore, *fakePortSetter, *fakePortReader) {
	t.Helper()
	servers, runner, store := readyServerSvc(t)
	deps := listDeployments{
		{Owner: "acme", Repo: "shop", Environment: "dev", ServerID: "s1", DeploymentID: "mtb-shop", Port: 3000,
			Config: &DeployConfig{Ports: []DeployPort{{Value: "3000", Container: "80"}, {Container: "3001"}}}},
		{Owner: "other", Repo: "bank", Environment: "prod", ServerID: "s1", DeploymentID: "mtb-bank", Port: 8080},
	}
	setter := &fakePortSetter{set: map[string]int{}}
	reader := &fakePortReader{ports: published}
	return NewDeploymentDomainService(servers, deps, setter, reader, fakeListening{ports: []int{22, 8080, 3001}}), runner, store, setter, reader
}

func TestDeploymentDomain_AddUsesOwnPortAndTags(t *testing.T) {
	svc, runner, store, setter, reader := deploymentDomainSvc(t, 3000, 6379)

	if err := svc.Add(context.Background(), "acme", "shop", "dev", DomainInput{Host: "Shop.Example.com"}, io.Discard); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if reader.id != "mtb-shop" {
		t.Errorf("checked ports of %q, want mtb-shop", reader.id)
	}
	if !strings.Contains(runner.script, "127.0.0.1:3000") {
		t.Errorf("domain should proxy to the recorded port 3000:\n%s", runner.script)
	}
	got, _ := store.Get("s1")
	if len(got.Domains) != 1 || got.Domains[0].Deployment != "mtb-shop" || got.Domains[0].Upstream != "3000" {
		t.Fatalf("domains = %+v, want one tagged mtb-shop on 3000", got.Domains)
	}
	if len(setter.set) != 0 {
		t.Errorf("port unchanged, so the record should not be rewritten: %v", setter.set)
	}
}

func TestDeploymentDomain_AddRefusesAnotherAppsPort(t *testing.T) {
	svc, runner, store, _, _ := deploymentDomainSvc(t, 3000)

	err := svc.Add(context.Background(), "acme", "shop", "dev", DomainInput{Host: "evil.example.com", Upstream: "8080"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not one of this deployment's ports") {
		t.Fatalf("want a not-published error, got %v", err)
	}
	if runner.script != "" {
		t.Error("nothing may run on the server when the port is refused")
	}
	if got, _ := store.Get("s1"); len(got.Domains) != 0 {
		t.Errorf("nothing may be recorded: %+v", got.Domains)
	}
}

func TestDeploymentDomain_AddFollowsTheChosenPort(t *testing.T) {
	svc, runner, _, setter, _ := deploymentDomainSvc(t, 3000, 4000)

	if err := svc.Add(context.Background(), "acme", "shop", "dev", DomainInput{Host: "api.example.com", Upstream: "4000"}, io.Discard); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if !strings.Contains(runner.script, "127.0.0.1:4000") {
		t.Error("domain should proxy to the chosen port")
	}
	if setter.set["acme/shop/dev"] != 4000 {
		t.Errorf("deployment port should follow the domain: %v", setter.set)
	}
}

func TestDeploymentDomain_AddRefusesAHostInUseByAnotherApp(t *testing.T) {
	svc, runner, store, _, _ := deploymentDomainSvc(t, 3000)
	srv, _ := store.Get("s1")
	srv.Domains = []Domain{
		{Host: "bank.example.com", Aliases: []string{"www.bank.example.com"}, Upstream: "8080", Deployment: "mtb-bank"},
		{Host: "legacy.example.com", Upstream: "9000"}, // admin-added, not ours
	}
	_ = store.Save(srv)

	for _, in := range []DomainInput{
		{Host: "bank.example.com"},
		{Host: "shop.example.com", Aliases: []string{"www.bank.example.com"}},
		{Host: "legacy.example.com"},
	} {
		if err := svc.Add(context.Background(), "acme", "shop", "dev", in, io.Discard); err == nil || !strings.Contains(err.Error(), "another app") {
			t.Errorf("Add(%+v) = %v, want refused as another app's", in, err)
		}
	}
	if runner.script != "" {
		t.Error("nothing may run on the server")
	}
}

func TestDeploymentDomain_ReAddOwnHostUpdatesInPlace(t *testing.T) {
	svc, _, store, _, _ := deploymentDomainSvc(t, 3000)
	ctx := context.Background()
	if err := svc.Add(ctx, "acme", "shop", "dev", DomainInput{Host: "shop.example.com"}, io.Discard); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if err := svc.Add(ctx, "acme", "shop", "dev", DomainInput{Host: "shop.example.com", Aliases: []string{"www.shop.example.com"}}, io.Discard); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	got, _ := store.Get("s1")
	if len(got.Domains) != 1 || len(got.Domains[0].Aliases) != 1 {
		t.Errorf("want one updated domain, got %+v", got.Domains)
	}
}

// Right after a first deploy nothing runs yet: a configured port nothing is
// listening on may be used, but not one something else holds, nor a port the
// deployment was never deployed with.
func TestDeploymentDomain_NotRunningYetUsesAFreeConfiguredPort(t *testing.T) {
	svc, runner, _, _, _ := deploymentDomainSvc(t)
	ctx := context.Background()

	for _, port := range []string{"3001", "8080"} {
		err := svc.Add(ctx, "acme", "shop", "dev", DomainInput{Host: "shop.example.com", Upstream: port}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "not one of this deployment's ports") {
			t.Errorf("port %s: want refused, got %v", port, err)
		}
	}
	if runner.script != "" {
		t.Fatal("nothing may run when the port is refused")
	}
	if err := svc.Add(ctx, "acme", "shop", "dev", DomainInput{Host: "shop.example.com"}, io.Discard); err != nil {
		t.Fatalf("Add on the free configured port: %v", err)
	}
	if !strings.Contains(runner.script, "127.0.0.1:3000") {
		t.Error("domain should proxy to the free configured port 3000")
	}
}

func TestDeploymentDomain_AddNeedsAPort(t *testing.T) {
	servers, _, _ := readyServerSvc(t)
	deps := listDeployments{{Owner: "acme", Repo: "shop", Environment: "dev", ServerID: "s1", DeploymentID: "mtb-shop"}}
	svc := NewDeploymentDomainService(servers, deps, &fakePortSetter{set: map[string]int{}}, &fakePortReader{}, fakeListening{})
	if err := svc.Add(context.Background(), "acme", "shop", "dev", DomainInput{Host: "shop.example.com"}, io.Discard); err == nil || !strings.Contains(err.Error(), "nothing to point a domain at") {
		t.Fatalf("want a nothing-to-point-at error, got %v", err)
	}
}

func TestDeploymentDomain_AddNotFound(t *testing.T) {
	svc, _, _, _, _ := deploymentDomainSvc(t, 3000)
	if err := svc.Add(context.Background(), "acme", "nope", "dev", DomainInput{Host: "x.example.com"}, io.Discard); !errors.Is(err, ErrDeploymentNotFound) {
		t.Fatalf("want ErrDeploymentNotFound, got %v", err)
	}
}

func TestDeploymentDomain_Remove(t *testing.T) {
	svc, runner, store, _, reader := deploymentDomainSvc(t, 3000)
	srv, _ := store.Get("s1")
	srv.Domains = []Domain{
		{Host: "shop.example.com", Upstream: "3000", Deployment: "mtb-shop"},
		{Host: "old-shop.example.com", Upstream: "3000"}, // admin-added on our port
		{Host: "bank.example.com", Upstream: "8080", Deployment: "mtb-bank"},
		{Host: "legacy.example.com", Upstream: "9000"},
	}
	_ = store.Save(srv)
	ctx := context.Background()

	for _, host := range []string{"bank.example.com", "legacy.example.com"} {
		if err := svc.Remove(ctx, "acme", "shop", "dev", host, io.Discard); err == nil || !strings.Contains(err.Error(), "another app") {
			t.Errorf("Remove(%s) = %v, want refused", host, err)
		}
	}
	if runner.script != "" {
		t.Fatal("nothing may run when removal is refused")
	}

	reader.calls = 0
	if err := svc.Remove(ctx, "acme", "shop", "dev", "shop.example.com", io.Discard); err != nil {
		t.Fatalf("Remove own tagged: %v", err)
	}
	if reader.calls != 0 {
		t.Error("a tagged domain needs no port check")
	}
	if err := svc.Remove(ctx, "acme", "shop", "dev", "old-shop.example.com", io.Discard); err != nil {
		t.Fatalf("Remove own untagged: %v", err)
	}
	got, _ := store.Get("s1")
	if len(got.Domains) != 2 {
		t.Errorf("want the two other apps' domains left, got %+v", got.Domains)
	}
}

func TestPickUpstream(t *testing.T) {
	cases := []struct {
		requested string
		recorded  int
		published []int
		want      int
		wantErr   bool
	}{
		{"", 3000, []int{3000, 6379}, 3000, false},
		{"", 0, []int{5000}, 5000, false},
		{"", 3000, []int{5000}, 5000, false},
		{"", 0, []int{3000, 6379}, 0, true},
		{"6379", 3000, []int{3000, 6379}, 6379, false},
		{"8080", 3000, []int{3000}, 0, true},
		{"abc", 3000, []int{3000}, 0, true},
		{"", 3000, nil, 0, true},
	}
	for _, c := range cases {
		got, err := pickUpstream(c.requested, c.recorded, c.published)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("pickUpstream(%q, %d, %v) = %d, %v", c.requested, c.recorded, c.published, got, err)
		}
	}
}

// An admin re-adding a deployment's host on the same port keeps its owner.
func TestUpsertDomain_KeepsOwnerOnSamePort(t *testing.T) {
	got := upsertDomain([]Domain{{Host: "a.example.com", Upstream: "3000", Deployment: "mtb-a"}}, Domain{Host: "a.example.com", Upstream: "3000"})
	if got[0].Deployment != "mtb-a" {
		t.Errorf("owner lost on same-port update: %+v", got[0])
	}
	got = upsertDomain(got, Domain{Host: "a.example.com", Upstream: "4000"})
	if got[0].Deployment != "" {
		t.Errorf("owner kept after the admin repointed the port: %+v", got[0])
	}
}
