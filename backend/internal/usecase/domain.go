package usecase

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/nginx"
	"github.com/Onyekachukwu-Nweke/berth/internal/traefik"
)

// hostname matches a fully-qualified domain name (at least one dot, valid label
// characters). It is deliberately strict: the value flows into an nginx
// server_name and certbot -d flag, so we reject anything that is not a plain
// host before it reaches a shell.
var hostname = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,63}$`)

// isWildcard reports whether host is a wildcard domain ("*.client.example.com"),
// which serves every name exactly one label under it.
func isWildcard(host string) bool {
	return strings.HasPrefix(host, "*.")
}

// validHost accepts a plain domain or a wildcard over one.
func validHost(host string) bool {
	return hostname.MatchString(strings.TrimPrefix(host, "*."))
}

// Domain is a custom domain fronted by nginx + Let's Encrypt HTTPS on a server,
// proxying to a local app port. Host is the primary name; Aliases are extra
// names served by the same vhost and certificate (e.g. the www variant).
type Domain struct {
	Host      string    `json:"host"`
	Aliases   []string  `json:"aliases,omitempty"`
	Upstream  string    `json:"upstream"`
	Email     string    `json:"email,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	// Deployment is the id of the deployment that added the domain through its
	// own route, so only that deployment may change it. Empty for a domain an
	// admin pointed at a port, or one added before domains were tagged.
	Deployment string `json:"deployment,omitempty"`
	// ManagedDNS are the names (the host and aliases) whose DNS record Berth
	// wrote in a connected zone, so removing the domain removes them too.
	ManagedDNS []string `json:"managedDns,omitempty"`
	// Base marks a deployment's automatic address under the server's base
	// domain. Berth adds and removes it with the deployment; nobody else may.
	Base bool `json:"base,omitempty"`
	// CertExpires is when a wildcard domain's certificate, which Berth
	// obtains and renews itself, runs out. Unset for other domains.
	CertExpires *time.Time `json:"certExpires,omitempty"`
	// Staging marks a wildcard domain's certificate as from Let's Encrypt's
	// staging CA, so renewals use it too.
	Staging bool `json:"staging,omitempty"`
	// ByAdmin marks a wildcard domain an admin added. A developer's is renewed
	// only while an admin still opens its area to developers.
	ByAdmin bool `json:"byAdmin,omitempty"`
}

// wildcardCovers reports whether wildcard domain host (*.x) serves name: one
// label directly under x, which is what nginx and Traefik route to it and its
// certificate covers.
func wildcardCovers(host, name string) bool {
	suffix, ok := strings.CutPrefix(host, "*.")
	if !ok {
		return false
	}
	label, ok := strings.CutSuffix(name, "."+suffix)
	return ok && label != "" && !strings.Contains(label, ".")
}

// wildcard reports whether d is a wildcard domain.
func (d Domain) wildcard() bool {
	return isWildcard(d.Host)
}

// DomainInput is what the operator supplies to point a domain at an app. Staging
// requests an untrusted certificate from Let's Encrypt's staging CA, useful while
// testing DNS without burning the production rate limit.
type DomainInput struct {
	Host     string
	Aliases  []string
	Upstream string
	Email    string
	Staging  bool
	// ReplaceDNS lets an admin's domain replace DNS records that point
	// elsewhere. Ignored for anyone else.
	ReplaceDNS bool
}

// names is the host followed by the aliases.
func (in DomainInput) names() []string {
	return append([]string{in.Host}, in.Aliases...)
}

// DomainArtifacts is exactly what configuring a domain will write and run on the
// server, generated purely from a DomainInput so the UI can preview it. For
// nginx: the site file path, its HTTP and HTTPS vhosts, and the script. For
// Traefik: the route file path and contents (HTTPConfig), the static config
// (TLSConfig, at StaticPath), and the script.
type DomainArtifacts struct {
	Proxy      string `json:"proxy"`
	SitePath   string `json:"sitePath"`
	HTTPConfig string `json:"httpConfig"`
	TLSConfig  string `json:"tlsConfig"`
	StaticPath string `json:"staticPath,omitempty"`
	Script     string `json:"script"`
	// DNS is what adding the domain will do about each name's DNS record.
	DNS []DNSStep `json:"dns"`
}

// normalize trims and lower-cases the host and aliases (DNS is case-insensitive),
// drops blank/duplicate aliases and any alias equal to the host, and defaults the
// upstream port. It does not validate; call validateDomain for that.
func (in DomainInput) normalize() DomainInput {
	in.Host = strings.ToLower(strings.TrimSpace(in.Host))
	in.Upstream = strings.TrimSpace(in.Upstream)
	in.Email = strings.TrimSpace(in.Email)

	seen := map[string]bool{in.Host: true}
	aliases := make([]string, 0, len(in.Aliases))
	for _, a := range in.Aliases {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		aliases = append(aliases, a)
	}
	in.Aliases = aliases
	return in
}

// email is the shape of a contact address Let's Encrypt accepts. It is kept
// strict because the address ends up in scripts run as root.
var emailPattern = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)

func validEmail(s string) bool {
	return len(s) <= 254 && emailPattern.MatchString(s)
}

// validateDomain rejects anything that is not a clean FQDN, a valid port, or a
// plausible email before it reaches the server's shell.
func validateDomain(in DomainInput) error {
	if !validHost(in.Host) {
		return fmt.Errorf("invalid domain %q", in.Host)
	}
	if isWildcard(in.Host) && len(in.Aliases) > 0 {
		return fmt.Errorf("a wildcard domain takes no extra names; add %s as a domain of its own", strings.Join(in.Aliases, ", "))
	}
	for _, a := range in.Aliases {
		if !hostname.MatchString(a) {
			return fmt.Errorf("invalid domain %q", a)
		}
	}
	if u := in.Upstream; u != "" {
		port, err := strconv.Atoi(u)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid app port %q", u)
		}
	}
	if in.Email != "" && !validEmail(in.Email) {
		return fmt.Errorf("invalid email %q", in.Email)
	}
	return nil
}

// config maps a normalized DomainInput onto the nginx generator's config.
func (in DomainInput) config() nginx.Config {
	c := nginx.Config{
		Domain:   in.Host,
		Aliases:  in.Aliases,
		Upstream: in.Upstream,
		Email:    in.Email,
		Staging:  in.Staging,
	}
	if isWildcard(in.Host) {
		// Served with the wildcard certificate Berth installs, not certbot's.
		c.CertDir = certDir(strings.TrimPrefix(in.Host, "*."))
	}
	return c
}

// traefikConfig maps a normalized DomainInput onto the Traefik generator's config.
func (in DomainInput) traefikConfig() traefik.Config {
	return traefik.Config{
		Domain:   in.Host,
		Aliases:  in.Aliases,
		Upstream: in.Upstream,
		Email:    in.Email,
		Staging:  in.Staging,
		// A wildcard uses the certificate Berth installs.
		SharedCert: isWildcard(in.Host),
	}
}

// domainScript is the script that serves in on a server behind proxy.
func domainScript(proxy string, in DomainInput) (string, error) {
	if proxy == ProxyTraefik {
		return traefik.Script(in.traefikConfig()), nil
	}
	return nginx.Script(in.config())
}

// removeDomainScript is the script that stops serving host on server.
func removeDomainScript(server Server, host string) string {
	proxy := server.ProxyOf()
	var script string
	if proxy == ProxyTraefik {
		script = traefik.RemoveScript(traefik.Config{Domain: host})
	} else {
		c := nginx.Config{Domain: host}
		if isWildcard(host) {
			c.CertDir = certDir(strings.TrimPrefix(host, "*."))
		}
		script = nginx.RemoveScript(c)
	}
	if name, ok := ownWildcardCert(server, host); ok {
		// The wildcard's own certificate goes with it, after the site that
		// used it.
		script += wildcardCertCleanup(name)
	}
	return script
}

// ownWildcardCert returns the name whose certificate folder belongs to the
// wildcard domain host on server alone: it is a stored wildcard domain, and
// not the server's base domain, whose certificate lives in the same place.
func ownWildcardCert(server Server, host string) (string, bool) {
	if !isWildcard(host) || !slices.ContainsFunc(server.Domains, func(d Domain) bool { return d.Host == host && !d.Base }) {
		return "", false
	}
	name := strings.TrimPrefix(host, "*.")
	if server.BaseDomain != nil && server.BaseDomain.Name == name {
		return "", false
	}
	return name, true
}

// wildcardCertCleanup deletes the certificate installed for *.name.
func wildcardCertCleanup(name string) string {
	return fmt.Sprintf("rm -f %q\nrm -rf %q\n", traefik.CertificatesPath(name), certDir(name))
}

// toDomain records the input as a stored Domain (without the staging flag, which
// only affects the one-off certbot run).
func (in DomainInput) toDomain() Domain {
	return Domain{
		Host:      in.Host,
		Aliases:   in.Aliases,
		Upstream:  in.Upstream,
		Email:     in.Email,
		CreatedAt: time.Now().UTC(),
		Staging:   isWildcard(in.Host) && in.Staging,
	}
}

// PreviewDomain renders what configuring a domain on server id would write and
// run, from the input alone: no SSH, no side effects. The server only decides
// which proxy the preview is for; an unknown id previews nginx.
func (s *ServerService) PreviewDomain(ctx context.Context, id string, in DomainInput) (DomainArtifacts, error) {
	in = in.normalize()
	if err := validateDomain(in); err != nil {
		return DomainArtifacts{}, err
	}
	proxy := ProxyNginx
	var dns []DNSStep
	if id != "" {
		if server, err := s.store.Get(id); err == nil {
			proxy = server.ProxyOf()
			dns = s.previewDNS(ctx, server, in)
		}
	}
	if proxy == ProxyTraefik {
		c := in.traefikConfig()
		return DomainArtifacts{
			Proxy:      ProxyTraefik,
			SitePath:   traefik.RoutePath(c),
			HTTPConfig: traefik.Route(c),
			TLSConfig:  traefik.Static(c.Email),
			StaticPath: traefik.StaticPath,
			Script:     traefik.Script(c),
			DNS:        dns,
		}, nil
	}
	cfg := in.config()
	httpConf, err := nginx.HTTPConfig(cfg)
	if err != nil {
		return DomainArtifacts{}, err
	}
	tlsConf, err := nginx.TLSConfig(cfg)
	if err != nil {
		return DomainArtifacts{}, err
	}
	script, err := nginx.Script(cfg)
	if err != nil {
		return DomainArtifacts{}, err
	}
	return DomainArtifacts{
		Proxy:      ProxyNginx,
		SitePath:   nginx.SitePath(cfg),
		HTTPConfig: httpConf,
		TLSConfig:  tlsConf,
		Script:     script,
		DNS:        dns,
	}, nil
}

// AddDomain points a domain at a local app port on a ready server: it installs
// nginx and certbot, writes the vhost, obtains a Let's Encrypt certificate over
// the http-01 challenge, and reloads, streaming the live log to out. On success
// the domain is recorded on the server (replacing any earlier entry for the same
// host, so re-running updates it in place). DNS for the domain must already point
// at the server, that is the operator's responsibility and the http-01 challenge
// fails loudly if it does not.
func (s *ServerService) AddDomain(ctx context.Context, id string, in DomainInput, out io.Writer) error {
	in = in.normalize()
	if err := validateDomain(in); err != nil {
		return err
	}

	server, key, err := s.lockReadyServer(id)
	if err != nil {
		return err
	}
	defer s.unlock(id)

	for _, d := range server.Domains {
		if d.Base && slices.ContainsFunc(in.names(), func(n string) bool { return strings.EqualFold(n, d.Host) }) {
			return fmt.Errorf("%s is an automatic address under the server's base domain; pick another name", d.Host)
		}
	}

	return s.configureDomain(ctx, server, key, in, "", out)
}

// RemoveDomain tears a domain's nginx vhost and certificate back down on the
// server and drops it from the server's record, streaming progress to out.
// Removing a host that is not (or no longer) configured still succeeds, the
// teardown script tolerates missing files.
func (s *ServerService) RemoveDomain(ctx context.Context, id, host string, out io.Writer) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if !validHost(host) {
		return fmt.Errorf("invalid domain %q", host)
	}

	server, key, err := s.lockReadyServer(id)
	if err != nil {
		return err
	}
	defer s.unlock(id)

	if slices.ContainsFunc(server.Domains, func(d Domain) bool { return d.Base && strings.EqualFold(d.Host, host) }) {
		return errBaseHost(host)
	}

	target := SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}
	if runErr := s.runner.RunAsRoot(ctx, target, removeDomainScript(server, host), out); runErr != nil {
		return fmt.Errorf("remove domain: %w", runErr)
	}
	if i := slices.IndexFunc(server.Domains, func(d Domain) bool { return strings.EqualFold(d.Host, host) }); i >= 0 {
		s.releaseDNS(ctx, server, server.Domains[i], out)
	}

	server.Domains = removeDomain(server.Domains, host)
	if err := s.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	return nil
}

// SetProxy moves a ready server's domains to another reverse proxy, streaming
// the log to out. To Traefik: nginx is stopped, Traefik started, and every
// domain routed (Traefik issues fresh certificates). Back to nginx: Traefik is
// stopped and each domain set up with nginx again. The server records the new
// proxy only when every step succeeded, so a failed switch can be retried.
func (s *ServerService) SetProxy(ctx context.Context, id, proxy string, out io.Writer) error {
	if proxy != ProxyNginx && proxy != ProxyTraefik {
		return fmt.Errorf("unknown proxy %q (use %q or %q)", proxy, ProxyNginx, ProxyTraefik)
	}
	server, key, err := s.lockReadyServer(id)
	if err != nil {
		return err
	}
	defer s.unlock(id)

	if server.ProxyOf() == proxy {
		progress(out, "%s already fronts %s; nothing to do", proxy, server.Name)
		return nil
	}

	// Automatic addresses keep the base domain's wildcard certificate, which is
	// already on the server; Traefik is told about it, nginx reads it directly.
	certs := ""
	if server.BaseDomain != nil {
		certs = certDir(server.BaseDomain.Name)
	}
	var script string
	if proxy == ProxyTraefik {
		configs := make([]traefik.Config, 0, len(server.Domains))
		for _, d := range server.Domains {
			configs = append(configs, traefik.Config{Domain: d.Host, Aliases: d.Aliases, Upstream: d.Upstream, Email: d.Email, SharedCert: d.Base || d.wildcard()})
		}
		script = traefik.SwitchScript(configs)
		// Traefik is told about every certificate Berth installed.
		var names []string
		if server.BaseDomain != nil {
			names = append(names, server.BaseDomain.Name)
		}
		for _, d := range server.Domains {
			if d.wildcard() {
				names = append(names, strings.TrimPrefix(d.Host, "*."))
			}
		}
		for _, name := range names {
			script += fmt.Sprintf("cat > %q <<'MOUNTABO_TRAEFIK_CERTS'\n%sMOUNTABO_TRAEFIK_CERTS\n",
				traefik.CertificatesPath(name), traefik.CertificatesFile(name, time.Now().UTC().Format(time.RFC3339)))
		}
	} else {
		var b strings.Builder
		b.WriteString(traefik.StopScript())
		for _, d := range server.Domains {
			cfg := nginx.Config{Domain: d.Host, Aliases: d.Aliases, Upstream: d.Upstream, Email: d.Email}
			if d.Base {
				cfg.CertDir = certs
			}
			if d.wildcard() {
				cfg.CertDir = certDir(strings.TrimPrefix(d.Host, "*."))
			}
			ns, err := nginx.Script(cfg)
			if err != nil {
				return err
			}
			// Each nginx script is a whole script; run them in subshells so
			// one's `set -e` scope and variables don't leak into the next.
			b.WriteString("\n(\n")
			b.WriteString(ns)
			b.WriteString("\n)\n")
		}
		script = b.String()
	}

	target := SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}
	if runErr := s.runner.RunAsRoot(ctx, target, script, out); runErr != nil {
		return fmt.Errorf("switch to %s: %w", proxy, runErr)
	}
	server.Proxy = proxy
	if err := s.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	return nil
}

// lockReadyServer claims the per-server work lock, loads the server, checks it is
// ready, and loads berth's key for the SSH connection. The caller must defer
// s.unlock(id). It mirrors the guard ApplyOptions uses so domain changes never
// run concurrently with a bootstrap, an apply, or each other.
func (s *ServerService) lockReadyServer(id string) (Server, string, error) {
	s.mu.Lock()
	if s.settingUp[id] {
		s.mu.Unlock()
		return Server{}, "", ErrSetupInProgress
	}
	s.settingUp[id] = true
	s.mu.Unlock()

	server, err := s.store.Get(id)
	if err != nil {
		s.unlock(id)
		return Server{}, "", err
	}
	if server.Status != StatusReady {
		s.unlock(id)
		return Server{}, "", fmt.Errorf("server must be set up before managing domains")
	}
	key, err := s.vault.LoadSecret(privateKeyKey(id))
	if err != nil {
		s.unlock(id)
		return Server{}, "", fmt.Errorf("load berth key: %w", err)
	}
	return server, key, nil
}

func (s *ServerService) unlock(id string) {
	s.mu.Lock()
	delete(s.settingUp, id)
	s.mu.Unlock()
}

// upsertDomain replaces an existing entry for the same host (case-insensitive) or
// appends a new one, so configuring a domain twice updates it rather than
// duplicating it. An untagged update (an admin re-adding the host) keeps the
// owning deployment when it still proxies to the same port.
func upsertDomain(domains []Domain, d Domain) []Domain {
	for i, existing := range domains {
		if strings.EqualFold(existing.Host, d.Host) {
			if d.Deployment == "" && existing.Upstream == d.Upstream {
				d.Deployment = existing.Deployment
			}
			domains[i] = d
			return domains
		}
	}
	return append(domains, d)
}

// domainBelongsTo reports whether d is dep's own domain: the one it is tagged
// with, or, for an untagged domain (an admin's, or one added before tagging),
// one proxying to dep's recorded port. A tagged domain never belongs to another
// deployment, whatever port that deployment records.
func domainBelongsTo(d Domain, dep Deployment) bool {
	if d.Deployment != "" {
		return d.Deployment == DeploymentIDFor(dep)
	}
	return dep.Port > 0 && d.Upstream == strconv.Itoa(dep.Port)
}

// domainFor returns dep's domain on server: one tagged with it first, then an
// untagged one on its port, and its automatic address under the base domain
// last, since a custom domain is the name people chose. ok is false when it
// has none.
func domainFor(server Server, dep Deployment) (Domain, bool) {
	best, rank := Domain{}, 0
	for _, d := range server.Domains {
		// A wildcard is no single address to link to or probe.
		if !domainBelongsTo(d, dep) || d.wildcard() {
			continue
		}
		r := 2 // untagged, on its port
		if d.Base {
			r = 1
		} else if d.Deployment != "" {
			r = 3
		}
		if r > rank {
			best, rank = d, r
		}
	}
	return best, rank > 0
}

// errBaseHost refuses removing a deployment's automatic address by hand.
func errBaseHost(host string) error {
	return fmt.Errorf("%s is an automatic address under the server's base domain; it goes when the deployment or the base domain does", host)
}

// removeDomain drops the entry for host (case-insensitive), preserving order.
func removeDomain(domains []Domain, host string) []Domain {
	out := make([]Domain, 0, len(domains))
	for _, d := range domains {
		if !strings.EqualFold(d.Host, host) {
			out = append(out, d)
		}
	}
	return out
}
