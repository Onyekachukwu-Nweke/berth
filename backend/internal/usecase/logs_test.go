package usecase

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeLogInspector struct {
	containers   []ContainerLog
	tail         int
	deploymentID string
	t            SSHTarget
}

func (f *fakeLogInspector) Logs(_ context.Context, t SSHTarget, tail int) ([]ContainerLog, error) {
	f.t, f.tail = t, tail
	return f.containers, nil
}

func (f *fakeLogInspector) DeploymentLogs(_ context.Context, t SSHTarget, id string, tail int) ([]ContainerLog, error) {
	f.t, f.tail, f.deploymentID = t, tail, id
	return f.containers, nil
}

type listDeployments []Deployment

func (l listDeployments) List() ([]Deployment, error) { return l, nil }

func readyLogsServer(t *testing.T) (*memServerStore, *fakeVault) {
	t.Helper()
	store, vault := newMemServerStore(), newFakeVault()
	_ = store.Save(Server{ID: "s1", IP: "5.6.7.8", SSHPort: 22, Status: StatusReady, Fingerprint: "fp"})
	_ = vault.SaveSecret(privateKeyKey("s1"), "KEY-PEM")
	return store, vault
}

func labels(cs []ContainerLog) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Label
	}
	return out
}

func TestServerLogsService_DefaultsAndCapsTail(t *testing.T) {
	store, vault := readyLogsServer(t)
	insp := &fakeLogInspector{}
	svc := NewServerLogsService(store, vault, listDeployments{}, insp)

	if _, err := svc.Logs(context.Background(), "s1", 0); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if insp.tail != logsDefaultTail {
		t.Errorf("tail = %d, want default %d", insp.tail, logsDefaultTail)
	}
	if _, err := svc.Logs(context.Background(), "s1", 999999); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if insp.tail != logsMaxTail {
		t.Errorf("tail = %d, want capped %d", insp.tail, logsMaxTail)
	}
}

func TestServerLogsService_RequiresReadyServer(t *testing.T) {
	store, vault := newMemServerStore(), newFakeVault()
	_ = store.Save(Server{ID: "s1", Status: StatusProbed})
	svc := NewServerLogsService(store, vault, listDeployments{}, &fakeLogInspector{})

	if _, err := svc.Logs(context.Background(), "s1", 100); err == nil {
		t.Fatal("expected an error for a server that is not ready")
	}
}

func TestServerLogsService_NotFound(t *testing.T) {
	svc := NewServerLogsService(newMemServerStore(), newFakeVault(), listDeployments{}, &fakeLogInspector{})
	if _, err := svc.Logs(context.Background(), "missing", 100); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("want ErrServerNotFound, got %v", err)
	}
}

// The server view names berth's containers by repo, environment and service,
// matched by either the ownership label or the compose project, and leaves
// containers berth did not deploy under their docker name, after its own.
func TestServerLogsService_LabelsContainersByDeployment(t *testing.T) {
	store, vault := readyLogsServer(t)
	deps := listDeployments{
		{Owner: "acme", Repo: "shop", Environment: "dev", ServerID: "s1", DeploymentID: "mtb-aaa"},
		{Owner: "acme", Repo: "api", Environment: "prod", ServerID: "s1", DeploymentID: "mtb-bbb"},
	}
	insp := &fakeLogInspector{containers: []ContainerLog{
		{Name: "crunchies-ui", State: "running"},
		{Name: "mtb-aaa-redis-1", State: "running", Project: "mtb-aaa", Service: "redis"},
		{Name: "mtb-bbb", State: "running", DeploymentID: "mtb-bbb"},
		{Name: "mtb-aaa-app-1", State: "running", Project: "mtb-aaa", Service: "app", DeploymentID: "mtb-aaa"},
	}}
	svc := NewServerLogsService(store, vault, deps, insp)

	got, err := svc.Logs(context.Background(), "s1", 0)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	want := []string{"api · prod · app", "shop · dev · app", "shop · dev · redis", "crunchies-ui"}
	if !reflect.DeepEqual(labels(got), want) {
		t.Errorf("labels = %v, want %v", labels(got), want)
	}
	if got[3].Managed || !got[0].Managed || got[0].Repo != "api" {
		t.Errorf("ownership not set as expected: %+v", got)
	}
}

// The deployment view asks the box for exactly this deployment's id, on this
// deployment's server, and names containers by service, stopped ones last.
func TestServerLogsService_DeploymentLogs(t *testing.T) {
	store, vault := readyLogsServer(t)
	deps := listDeployments{
		{Owner: "acme", Repo: "shop", Environment: "prod", ServerID: "other", DeploymentID: "mtb-zzz"},
		{Owner: "acme", Repo: "shop", Environment: "dev", ServerID: "s1", DeploymentID: "mtb-aaa"},
	}
	insp := &fakeLogInspector{containers: []ContainerLog{
		{Name: "mtb-aaa-worker-1", State: "exited", Service: "worker"},
		{Name: "mtb-aaa-redis-1", State: "running", Service: "redis"},
		{Name: "mtb-aaa", State: "running"},
	}}
	svc := NewServerLogsService(store, vault, deps, insp)

	got, err := svc.DeploymentLogs(context.Background(), "acme", "shop", "dev", 50)
	if err != nil {
		t.Fatalf("DeploymentLogs: %v", err)
	}
	if insp.deploymentID != "mtb-aaa" || insp.t.Host != "5.6.7.8" || insp.tail != 50 {
		t.Errorf("inspector got id=%q host=%q tail=%d", insp.deploymentID, insp.t.Host, insp.tail)
	}
	want := []string{"app", "redis", "worker"}
	if !reflect.DeepEqual(labels(got), want) {
		t.Errorf("labels = %v, want %v", labels(got), want)
	}
	for _, c := range got {
		if !c.Managed || c.Repo != "shop" || c.Environment != "dev" {
			t.Errorf("container %s not owned by the deployment: %+v", c.Name, c)
		}
	}
}

func TestServerLogsService_DeploymentLogsNotFound(t *testing.T) {
	store, vault := readyLogsServer(t)
	svc := NewServerLogsService(store, vault, listDeployments{}, &fakeLogInspector{})
	if _, err := svc.DeploymentLogs(context.Background(), "acme", "shop", "dev", 0); !errors.Is(err, ErrDeploymentNotFound) {
		t.Fatalf("want ErrDeploymentNotFound, got %v", err)
	}
}
