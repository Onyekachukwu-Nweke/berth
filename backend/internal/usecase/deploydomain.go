package usecase

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// DeploymentPortReader reports the host ports one deployment's running
// containers publish on its server, read from the box itself.
type DeploymentPortReader interface {
	DeploymentPorts(ctx context.Context, t SSHTarget, deploymentID string) ([]int, error)
}

// DeploymentDomainService lets anyone who can push to a repo put a domain on
// that repo's deployment, without being able to touch any other app on the
// same server.
//
// The admin domain routes point a host at any port on a server. Here the port
// is never taken on trust. It must be one this deployment's running containers
// publish, read from the box at the time (the recorded deployment port can be
// changed by anyone with write access, so it proves nothing). A deployment that
// is not running yet (the domain step right after a first deploy, before the
// workflow has run) may instead use one of the host ports it was deployed with,
// as long as nothing on the server is listening there. A host or alias
// already on the server must belong to this deployment: tagged with its id, or,
// for a domain added before tagging, pointing at one of its published ports.
type DeploymentDomainService struct {
	servers     *ServerService
	deployments DeploymentLookup
	ports       DeploymentPortSetter
	published   DeploymentPortReader
	listening   PortInspector
}

// NewDeploymentDomainService wires the service to its ports. It shares the
// server service's per-server lock, runner and store, so a deployment's domain
// change never runs alongside an admin's, a bootstrap or another domain change.
func NewDeploymentDomainService(servers *ServerService, deployments DeploymentLookup, ports DeploymentPortSetter, published DeploymentPortReader, listening PortInspector) *DeploymentDomainService {
	return &DeploymentDomainService{servers: servers, deployments: deployments, ports: ports, published: published, listening: listening}
}

// Preview renders what adding in to the deployment would write and run, with
// the deployment's recorded port as the upstream when none is given. It only
// renders: the port is checked against the box when the domain is added.
func (s *DeploymentDomainService) Preview(ctx context.Context, owner, repo, environment string, in DomainInput) (DomainArtifacts, error) {
	dep, err := findDeployment(s.deployments, owner, repo, environment)
	if err != nil {
		return DomainArtifacts{}, err
	}
	if strings.TrimSpace(in.Upstream) == "" && dep.Port > 0 {
		in.Upstream = strconv.Itoa(dep.Port)
	}
	return s.servers.PreviewDomain(ctx, dep.ServerID, in)
}

// Add serves in on the deployment's server, proxying to one of the ports the
// deployment publishes, and records the domain as the deployment's. The live
// log streams to out. When the chosen port differs from the deployment's
// recorded port, the record follows it, so health checks and the domain list
// line up with what was configured.
func (s *DeploymentDomainService) Add(ctx context.Context, owner, repo, environment string, in DomainInput, out io.Writer) error {
	in = in.normalize()
	if err := validateDomain(in); err != nil {
		return err
	}
	dep, err := findDeployment(s.deployments, owner, repo, environment)
	if err != nil {
		return err
	}
	id := DeploymentIDFor(dep)

	server, key, err := s.servers.lockReadyServer(dep.ServerID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(dep.ServerID)
	target := SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}

	progress(out, "checking which ports %s (%s) publishes", dep.Repo, dep.Environment)
	published, err := s.published.DeploymentPorts(ctx, target, id)
	if err != nil {
		return fmt.Errorf("check published ports: %w", err)
	}
	allowed := published
	if len(published) == 0 {
		if configured := configuredPorts(dep); len(configured) > 0 {
			listening, err := s.listening.ListeningPorts(ctx, target)
			if err != nil {
				return fmt.Errorf("check listening ports: %w", err)
			}
			allowed = slices.DeleteFunc(configured, func(p int) bool { return slices.Contains(listening, p) })
			progress(out, "%s is not running yet, so the domain can use a port it was deployed with that nothing on the server is using", dep.Repo)
		}
	}
	port, err := pickUpstream(in.Upstream, dep.Port, allowed)
	if err != nil {
		return err
	}
	in.Upstream = strconv.Itoa(port)
	if err := claimable(server.Domains, in, id, published); err != nil {
		return err
	}

	if err := s.servers.configureDomain(ctx, server, key, in, id, out); err != nil {
		return err
	}

	if dep.Port != port {
		if _, err := s.ports.SetPort(dep.Owner, dep.Repo, dep.Environment, port); err != nil {
			return fmt.Errorf("%s is live, but recording port %d on the deployment failed: %w", in.Host, port, err)
		}
	}
	return nil
}

// Remove takes host off the deployment's server, but only when the domain is
// this deployment's. Live log to out.
func (s *DeploymentDomainService) Remove(ctx context.Context, owner, repo, environment, host string, out io.Writer) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if !validHost(host) {
		return fmt.Errorf("invalid domain %q", host)
	}
	dep, err := findDeployment(s.deployments, owner, repo, environment)
	if err != nil {
		return err
	}
	id := DeploymentIDFor(dep)

	server, key, err := s.servers.lockReadyServer(dep.ServerID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(dep.ServerID)
	target := SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}

	i := slices.IndexFunc(server.Domains, func(d Domain) bool { return strings.EqualFold(d.Host, host) })
	if i < 0 {
		return fmt.Errorf("%s is not a domain on this server", host)
	}
	if server.Domains[i].Base {
		return errBaseHost(host)
	}
	var published []int
	if server.Domains[i].Deployment == "" {
		// Added before domains were tagged: fall back to the box.
		if published, err = s.published.DeploymentPorts(ctx, target, id); err != nil {
			return fmt.Errorf("check published ports: %w", err)
		}
	}
	if !ownsDomain(server.Domains[i], id, published) {
		return fmt.Errorf("%s belongs to another app on this server; ask an admin to remove it", host)
	}

	if runErr := s.servers.runner.RunAsRoot(ctx, target, removeDomainScript(server, host), out); runErr != nil {
		return fmt.Errorf("remove domain: %w", runErr)
	}
	s.servers.releaseDNS(ctx, server, server.Domains[i], out)
	server.Domains = removeDomain(server.Domains, host)
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	return nil
}

// pickUpstream chooses the port a deployment's domain proxies to from the ports
// allowed for it. A requested port must be one of them. Without one, the
// recorded port is used when allowed, or the only allowed port.
func pickUpstream(requested string, recorded int, allowed []int) (int, error) {
	if len(allowed) == 0 {
		return 0, fmt.Errorf("there is nothing to point a domain at: no running container of this deployment publishes a port on the server, and none of the ports it was deployed with is free; deploy it (or start it) and try again")
	}
	list := joinPorts(allowed)
	if requested = strings.TrimSpace(requested); requested != "" {
		port, err := strconv.Atoi(requested)
		if err != nil || !slices.Contains(allowed, port) {
			return 0, fmt.Errorf("port %s is not one of this deployment's ports (it can use %s)", requested, list)
		}
		return port, nil
	}
	if slices.Contains(allowed, recorded) {
		return recorded, nil
	}
	if len(allowed) == 1 {
		return allowed[0], nil
	}
	return 0, fmt.Errorf("this deployment has several ports (%s); choose which one the domain serves", list)
}

// configuredPorts are the host ports the deployment was deployed with, read the
// way the generator reads them (the host value, else the container port).
// Empty for a legacy record with no stored config.
func configuredPorts(d Deployment) []int {
	if d.Config == nil {
		return nil
	}
	var ports []int
	for _, p := range d.Config.Ports {
		v := strings.TrimSpace(p.Value)
		if v == "" {
			v = strings.TrimSpace(p.Container)
		}
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 65535 && !slices.Contains(ports, n) {
			ports = append(ports, n)
		}
	}
	return ports
}

// claimable refuses in when any of its names is already served on the server by
// a domain that is not the deployment's, or by a different domain of its own
// (two vhosts claiming one name would fight over it). Re-adding the deployment's
// own host updates it in place.
func claimable(domains []Domain, in DomainInput, id string, published []int) error {
	names := append([]string{in.Host}, in.Aliases...)
	for _, d := range domains {
		// A wildcard and a name directly under it overlap: the name's own site
		// would take that name's traffic from the wildcard's app, so both
		// must be the same deployment's.
		if !d.Base && !ownsDomain(d, id, published) {
			for _, n := range names {
				if wildcardCovers(d.Host, n) {
					return fmt.Errorf("%s is served by %s, another app's wildcard domain on this server", n, d.Host)
				}
				if wildcardCovers(n, d.Host) {
					return fmt.Errorf("%s would cover %s, which another app on this server serves", n, d.Host)
				}
			}
		}
		taken := append([]string{d.Host}, d.Aliases...)
		for _, n := range names {
			if !slices.ContainsFunc(taken, func(t string) bool { return strings.EqualFold(t, n) }) {
				continue
			}
			if d.Base {
				return fmt.Errorf("%s is an automatic address under the server's base domain; pick another name", n)
			}
			if !ownsDomain(d, id, published) {
				return fmt.Errorf("%s is already in use by another app on this server", n)
			}
			if !strings.EqualFold(d.Host, in.Host) {
				return fmt.Errorf("%s is already served by this deployment's domain %s; remove that first", n, d.Host)
			}
		}
	}
	return nil
}

// ownsDomain reports whether d is deployment id's: tagged with it, or (added
// before tagging) proxying to a port the deployment publishes.
func ownsDomain(d Domain, id string, published []int) bool {
	if d.Deployment != "" {
		return d.Deployment == id
	}
	port, err := strconv.Atoi(d.Upstream)
	return err == nil && slices.Contains(published, port)
}

func joinPorts(ports []int) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ", ")
}
