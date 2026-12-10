package usecase

import (
	"context"
	"fmt"
	"sort"
)

// logsDefaultTail is the number of log lines returned when the caller asks for
// none; logsMaxTail caps how many they may ask for, so one request can never
// pull an unbounded log over SSH.
const (
	logsDefaultTail = 200
	logsMaxTail     = 1000
)

// ContainerLog is one container's recent output, with what is needed to name it
// for a person rather than by its docker name ("mtb-2de2337640e1-app-1").
//
// The inspector fills Name, State, Service, Project, DeploymentID and Lines from
// the box; the service fills Label, Managed and the owning repo from berth's own
// deployment records.
type ContainerLog struct {
	// Name is the docker container name.
	Name string `json:"name"`
	// Label is the human name shown in the UI: "<repo> · <environment> ·
	// <service>" on the server view, the service alone on a deployment's view,
	// and the docker name for a container berth did not deploy.
	Label string `json:"label"`
	// Service is the compose service ("app", "redis", ...); empty for a
	// container started with a plain docker run.
	Service string `json:"service,omitempty"`
	// State is docker's state ("running", "exited", "restarting", ...).
	State string `json:"state"`
	// Managed is true when the container belongs to a deployment berth knows.
	Managed     bool     `json:"managed"`
	Owner       string   `json:"owner,omitempty"`
	Repo        string   `json:"repo,omitempty"`
	Environment string   `json:"environment,omitempty"`
	Lines       []string `json:"lines"`

	// Project is the compose project label and DeploymentID the
	// mountabo.deployment label; either names the owning deployment. Kept off
	// the wire: the label above is what people read.
	Project      string `json:"-"`
	DeploymentID string `json:"-"`
}

// LogInspector reads container logs over SSH. tail is the (already bounded)
// number of trailing lines per container.
type LogInspector interface {
	// Logs returns every running container on the box.
	Logs(ctx context.Context, t SSHTarget, tail int) ([]ContainerLog, error)
	// DeploymentLogs returns only the containers of one deployment (its compose
	// project, or its ownership label), stopped ones included, so a crashed
	// app's last output is still readable.
	DeploymentLogs(ctx context.Context, t SSHTarget, deploymentID string, tail int) ([]ContainerLog, error)
}

// ServerLogsService reads container logs as the berth user with the stored
// server key. It only reads, mirroring the metrics service.
//
// It has two views. The server view (admins) shows everything running on a box,
// which on a shared server mixes several clients' apps. The deployment view
// (anyone who can read the repo) shows only that deployment's own containers:
// its app and whatever its compose file runs beside it, such as Redis or
// Postgres.
type ServerLogsService struct {
	servers     ServerStore
	vault       SecretVault
	deployments DeploymentLookup
	inspector   LogInspector
}

// NewServerLogsService wires the service to its ports.
func NewServerLogsService(servers ServerStore, vault SecretVault, deployments DeploymentLookup, inspector LogInspector) *ServerLogsService {
	return &ServerLogsService{servers: servers, vault: vault, deployments: deployments, inspector: inspector}
}

// Logs returns every running container's recent logs on server id, each named
// for the deployment it belongs to where berth knows it. tail is clamped to a
// sensible default when zero or negative and capped at logsMaxTail.
// ErrServerNotFound propagates from the store.
func (s *ServerLogsService) Logs(ctx context.Context, id string, tail int) ([]ContainerLog, error) {
	t, err := s.target(id)
	if err != nil {
		return nil, err
	}
	containers, err := s.inspector.Logs(ctx, t, clampTail(tail))
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}

	deployments, err := s.deployments.List()
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	byID := make(map[string]Deployment, len(deployments))
	for _, d := range deployments {
		byID[DeploymentIDFor(d)] = d
	}
	for i := range containers {
		c := &containers[i]
		d, ok := byID[c.DeploymentID]
		if !ok {
			d, ok = byID[c.Project]
		}
		if !ok {
			c.Label = c.Name
			continue
		}
		own(c, d)
		c.Label = d.Repo + " · " + d.Environment + " · " + serviceName(*c)
	}
	sortContainers(containers)
	return containers, nil
}

// DeploymentLogs returns the recent logs of the deployment's own containers
// only, labelled by service. ErrDeploymentNotFound when no deployment matches;
// ErrServerNotFound propagates from the store.
func (s *ServerLogsService) DeploymentLogs(ctx context.Context, owner, repo, environment string, tail int) ([]ContainerLog, error) {
	dep, err := findDeployment(s.deployments, owner, repo, environment)
	if err != nil {
		return nil, err
	}
	t, err := s.target(dep.ServerID)
	if err != nil {
		return nil, err
	}
	containers, err := s.inspector.DeploymentLogs(ctx, t, DeploymentIDFor(dep), clampTail(tail))
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	for i := range containers {
		own(&containers[i], dep)
		containers[i].Label = serviceName(containers[i])
	}
	sortContainers(containers)
	return containers, nil
}

// target resolves a ready server to the SSH target the berth user reaches it by.
func (s *ServerLogsService) target(id string) (SSHTarget, error) {
	server, err := s.servers.Get(id)
	if err != nil {
		return SSHTarget{}, err
	}
	if server.Status != StatusReady {
		return SSHTarget{}, fmt.Errorf("server must be set up before reading logs")
	}
	key, err := s.vault.LoadSecret(privateKeyKey(id))
	if err != nil {
		return SSHTarget{}, fmt.Errorf("load server key: %w", err)
	}
	return SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}, nil
}

// findDeployment returns the tracked deployment for (owner, repo, environment),
// or ErrDeploymentNotFound.
func findDeployment(store DeploymentLookup, owner, repo, environment string) (Deployment, error) {
	deployments, err := store.List()
	if err != nil {
		return Deployment{}, fmt.Errorf("list deployments: %w", err)
	}
	for _, d := range deployments {
		if d.Owner == owner && d.Repo == repo && d.Environment == environment {
			return d, nil
		}
	}
	return Deployment{}, ErrDeploymentNotFound
}

func own(c *ContainerLog, d Deployment) {
	c.Managed = true
	c.Owner, c.Repo, c.Environment = d.Owner, d.Repo, d.Environment
}

// serviceName is the compose service, or "app" for the single container a plain
// docker run deployment starts.
func serviceName(c ContainerLog) string {
	if c.Service != "" {
		return c.Service
	}
	return "app"
}

// sortContainers puts running containers first and berth's own before others,
// then orders by label, so the list reads the same on every refresh.
func sortContainers(cs []ContainerLog) {
	sort.SliceStable(cs, func(i, j int) bool {
		ri, rj := cs[i].State == "running", cs[j].State == "running"
		if ri != rj {
			return ri
		}
		if cs[i].Managed != cs[j].Managed {
			return cs[i].Managed
		}
		return cs[i].Label < cs[j].Label
	})
}

func clampTail(tail int) int {
	if tail <= 0 {
		return logsDefaultTail
	}
	if tail > logsMaxTail {
		return logsMaxTail
	}
	return tail
}
