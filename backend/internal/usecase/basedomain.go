package usecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/nginx"
	"github.com/Onyekachukwu-Nweke/berth/internal/traefik"
)

// BaseDomain is a server's wildcard domain. A DNS record sends every name under
// it to the server, and one wildcard certificate covers them all, so each
// deployment on the server gets an https address the moment it is deployed,
// with no DNS change and no certificate request of its own.
type BaseDomain struct {
	// Name is the domain the wildcard sits under: "srv1.apps.example.com"
	// serves "crunchies-ui-dev.srv1.apps.example.com".
	Name string `json:"name"`
	// ZoneID is the connected DNS zone the record and the certificate's
	// challenge are written in.
	ZoneID string `json:"zoneId"`
	// Email is the Let's Encrypt contact address, if one was given.
	Email string `json:"email,omitempty"`
	// Staging marks a certificate from Let's Encrypt's staging CA (untrusted,
	// for trying the setup out without the production rate limits).
	Staging bool `json:"staging,omitempty"`
	// CertExpires is when the installed wildcard certificate runs out.
	CertExpires time.Time `json:"certExpires"`
}

// BaseDomainInput is what an admin supplies to give a server a base domain.
type BaseDomainInput struct {
	Name    string
	Email   string
	Staging bool
}

// CertIssuer obtains a certificate from Let's Encrypt over the DNS-01
// challenge, which is the only way to get a wildcard. It proves control of each
// name through the request's Challenger, which writes the TXT records.
type CertIssuer interface {
	Issue(ctx context.Context, req CertRequest, out io.Writer) (IssuedCert, error)
}

// CertRequest asks for one certificate covering Names.
type CertRequest struct {
	Names   []string
	Email   string
	Staging bool
	// AccountKey is the PEM private key of Berth's Let's Encrypt account. Empty
	// asks the issuer to create an account; the key comes back on IssuedCert.
	AccountKey string
	Challenger DNSChallenger
}

// DNSChallenger publishes and withdraws the TXT records of a DNS-01 challenge.
// name is the fully qualified record name ("_acme-challenge.example.com").
type DNSChallenger interface {
	Present(ctx context.Context, name, value string) error
	CleanUp(ctx context.Context, name, value string) error
}

// IssuedCert is a certificate and its private key, both PEM.
type IssuedCert struct {
	CertPEM  string
	KeyPEM   string
	NotAfter time.Time
	// AccountKey is the account key used, so a newly created one can be kept.
	AccountKey string
}

// BaseHostSyncer brings a server's automatic deployment addresses in line with
// the deployments on it. The deploy and delete flows call it.
type BaseHostSyncer interface {
	SyncBaseHosts(ctx context.Context, serverID string, out io.Writer) error
}

// The vault entries holding Berth's Let's Encrypt account keys.
const (
	acmeAccountKey        = "acme-account"
	acmeStagingAccountKey = "acme-account-staging"
)

// renewBefore is how long before expiry a base domain's certificate is renewed,
// and retryAfter how long a failed renewal waits before trying again (Let's
// Encrypt limits failed validations, so a broken token must not be hammered).
const (
	renewBefore = 30 * 24 * time.Hour
	retryAfter  = 6 * time.Hour
)

// BaseDomainService gives servers a base domain and keeps it working: it
// writes the wildcard DNS record, obtains and renews the wildcard certificate
// itself (so the DNS token never leaves Berth), installs it on the server, and
// gives each deployment on the server its own address under it.
type BaseDomainService struct {
	servers     *ServerService
	zones       *DNSZoneService
	dns         DNSProvider
	issuer      CertIssuer
	deployments DeploymentLookup
	vault       SecretVault
	log         *slog.Logger
	now         func() time.Time

	mu       sync.Mutex
	failedAt map[string]time.Time
}

// NewBaseDomainService wires the service. It shares the server service's
// per-server lock, runner and store, so its changes never run alongside a
// domain change, a proxy switch or a bootstrap on the same server.
func NewBaseDomainService(servers *ServerService, zones *DNSZoneService, dns DNSProvider, issuer CertIssuer, deployments DeploymentLookup, vault SecretVault, log *slog.Logger) *BaseDomainService {
	return &BaseDomainService{
		servers:     servers,
		zones:       zones,
		dns:         dns,
		issuer:      issuer,
		deployments: deployments,
		vault:       vault,
		log:         log,
		now:         time.Now,
		failedAt:    map[string]time.Time{},
	}
}

// Set gives a server its base domain, streaming progress to out: it points the
// wildcard at the server, obtains the wildcard certificate, installs it, and
// gives every deployment on the server its address. Running it again with the
// same name repairs a half-finished setup. A different name is refused while
// one is set; remove the current one first.
func (s *BaseDomainService) Set(ctx context.Context, serverID string, in BaseDomainInput, out io.Writer) error {
	name := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in.Name)), "."), "*.")
	email := strings.TrimSpace(in.Email)
	if !hostname.MatchString(name) {
		return fmt.Errorf("invalid base domain %q", name)
	}
	if email != "" && !validEmail(email) {
		return fmt.Errorf("invalid email %q", email)
	}

	server, key, err := s.servers.lockReadyServer(serverID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(serverID)

	if server.BaseDomain != nil && server.BaseDomain.Name != name {
		return fmt.Errorf("%s already has the base domain %s; remove it first", server.Name, server.BaseDomain.Name)
	}
	if err := s.checkUnused(server.ID, name); err != nil {
		return err
	}
	zone, ok, err := s.zones.covering(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no connected DNS zone covers %s; connect its domain under Admin → DNS first", name)
	}
	record, err := wildcardRecord(name, server.IP)
	if err != nil {
		return err
	}

	progress(out, "pointing %s at %s in %s (%s)", record.Name, record.Content, zone.Name, zone.Provider)
	if err := s.dns.SetRecord(ctx, zone.credential(), record); err != nil {
		return fmt.Errorf("write the DNS record: %w", err)
	}

	base := BaseDomain{Name: name, ZoneID: zone.ID, Email: email, Staging: in.Staging}
	cert, err := s.issue(ctx, zone, base, out)
	if err != nil {
		return err
	}
	if err := s.install(ctx, server, key, name, cert, out); err != nil {
		return err
	}
	base.CertExpires = cert.NotAfter
	server.BaseDomain = &base
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}

	if err := s.syncLocked(ctx, server, key, out); err != nil {
		return err
	}
	progress(out, "done, deployments on %s are served under https://<app>.%s", server.Name, name)
	return nil
}

// Remove takes a server's base domain away, streaming progress to out: the
// deployments' automatic addresses, the certificate and the wildcard record.
// Custom domains are untouched.
func (s *BaseDomainService) Remove(ctx context.Context, serverID string, out io.Writer) error {
	server, key, err := s.servers.lockReadyServer(serverID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(serverID)

	base := server.BaseDomain
	if base == nil {
		progress(out, "%s has no base domain; nothing to do", server.Name)
		return nil
	}

	var hosts []Domain
	for _, d := range server.Domains {
		if d.Base {
			hosts = append(hosts, d)
		}
	}
	target := sshTargetFor(server, key)
	if err := s.servers.runner.RunAsRoot(ctx, target, removeBaseScript(server.ProxyOf(), base.Name, hosts), out); err != nil {
		return fmt.Errorf("remove the base domain: %w", err)
	}

	// The server no longer serves the names, so the record goes last. A zone
	// that can't be reached leaves a record pointing at a server that answers
	// nothing for it, which is noted rather than undoing the removal.
	if zone, err := s.zones.zone(base.ZoneID); err != nil {
		progress(out, "note: could not remove the DNS record for *.%s: %v", base.Name, err)
	} else if record, err := wildcardRecord(base.Name, server.IP); err == nil {
		if err := s.dns.DeleteRecord(ctx, zone.credential(), record); err != nil {
			progress(out, "note: could not remove the DNS record for *.%s: %v", base.Name, err)
		}
	}

	server.Domains = slices.DeleteFunc(server.Domains, func(d Domain) bool { return d.Base })
	server.BaseDomain = nil
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	progress(out, "done, %s no longer has a base domain", server.Name)
	return nil
}

// SyncBaseHosts gives every deployment on the server its address under the
// base domain, moves an address whose deployment changed port, and drops those
// of deployments that are gone. A server with no base domain is left alone.
func (s *BaseDomainService) SyncBaseHosts(ctx context.Context, serverID string, out io.Writer) error {
	server, err := s.servers.store.Get(serverID)
	if err != nil {
		return err
	}
	if server.BaseDomain == nil {
		return nil
	}
	server, key, err := s.servers.lockReadyServer(serverID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(serverID)
	return s.syncLocked(ctx, server, key, out)
}

// Run keeps every base domain working until ctx ends: every interval it renews
// certificates close to expiry and catches up deployment addresses a deploy or
// delete could not write (say, because the server was busy).
func (s *BaseDomainService) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.maintain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// maintain renews what is due and syncs addresses, for every server with a base
// domain. Each failure is logged and the rest go ahead.
func (s *BaseDomainService) maintain(ctx context.Context) {
	servers, err := s.servers.store.List()
	if err != nil {
		s.log.Warn("base domains: list servers", "err", err)
		return
	}
	deps, err := s.deployments.List()
	if err != nil {
		s.log.Warn("base domains: list deployments", "err", err)
		return
	}
	for _, server := range servers {
		if server.Status != StatusReady {
			continue
		}
		if server.BaseDomain != nil && s.due(server.ID, server.BaseDomain.CertExpires) {
			if err := s.renew(ctx, server.ID); errors.Is(err, ErrSetupInProgress) {
				// The server is busy; the next pass tries again.
				continue
			} else if err != nil {
				s.markFailed(server.ID)
				s.log.Warn("base domains: renew certificate", "server", server.Name, "domain", server.BaseDomain.Name, "err", err)
			} else {
				s.log.Info("base domains: renewed certificate", "server", server.Name, "domain", server.BaseDomain.Name)
			}
		}
		for _, d := range server.Domains {
			if !d.wildcard() || d.CertExpires == nil || !s.due(server.ID+"|"+d.Host, *d.CertExpires) {
				continue
			}
			if err := s.renewWildcard(ctx, server.ID, d.Host); errors.Is(err, ErrSetupInProgress) {
				continue
			} else if err != nil {
				s.markFailed(server.ID + "|" + d.Host)
				s.log.Warn("wildcard domains: renew certificate", "server", server.Name, "domain", d.Host, "err", err)
			} else {
				s.log.Info("wildcard domains: renewed certificate", "server", server.Name, "domain", d.Host)
			}
		}
		if server.BaseDomain == nil {
			continue
		}
		if write, remove := planBaseHosts(server, deps); len(write)+len(remove) > 0 {
			if err := s.SyncBaseHosts(ctx, server.ID, io.Discard); err != nil && !errors.Is(err, ErrSetupInProgress) {
				s.log.Warn("base domains: sync addresses", "server", server.Name, "err", err)
			}
		}
	}
}

// due reports whether a certificate expiring at expires should be renewed:
// close to expiry, and no renewal of it (key) failed recently.
func (s *BaseDomainService) due(key string, expires time.Time) bool {
	if s.now().Add(renewBefore).Before(expires) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, ok := s.failedAt[key]
	return !ok || s.now().Sub(failed) >= retryAfter
}

func (s *BaseDomainService) markFailed(key string) {
	s.mu.Lock()
	s.failedAt[key] = s.now()
	s.mu.Unlock()
}

// Certify obtains a wildcard certificate for *.name through the connected zone
// that covers name, for a wildcard domain. It sends no contact email: Berth's
// Let's Encrypt account is shared, and its contact is the admins' (set with a
// base domain), not whoever added a domain first.
func (s *BaseDomainService) Certify(ctx context.Context, name string, staging bool, out io.Writer) (IssuedCert, error) {
	zone, ok, err := s.zones.covering(name)
	if err != nil {
		return IssuedCert{}, err
	}
	if !ok {
		return IssuedCert{}, fmt.Errorf("no connected DNS zone covers %s", name)
	}
	return s.issue(ctx, zone, BaseDomain{Name: name, Staging: staging}, out)
}

// renewWildcard renews a wildcard domain's certificate and installs it.
func (s *BaseDomainService) renewWildcard(ctx context.Context, serverID, host string) error {
	server, key, err := s.servers.lockReadyServer(serverID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(serverID)
	i := slices.IndexFunc(server.Domains, func(d Domain) bool { return d.Host == host })
	if i < 0 {
		return nil
	}
	d := server.Domains[i]
	name := strings.TrimPrefix(host, "*.")
	if !d.ByAdmin {
		// A developer's wildcard stays only while its area is open to them.
		zone, ok, err := s.zones.covering(name)
		if err != nil {
			return err
		}
		if !ok || !zone.allowsDevelopers(name) {
			return fmt.Errorf("%s is no longer in a DNS zone an admin opened to developers; an admin can re-add it, or remove it", host)
		}
	}
	cert, err := s.Certify(ctx, name, d.Staging, io.Discard)
	if err != nil {
		return err
	}
	script := installCertScript(server.ProxyOf(), name, cert, s.now(), false)
	if err := s.servers.runner.RunAsRoot(ctx, sshTargetFor(server, key), script, io.Discard); err != nil {
		return fmt.Errorf("install the certificate: %w", err)
	}
	server.Domains[i].CertExpires = &cert.NotAfter
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	s.mu.Lock()
	delete(s.failedAt, serverID+"|"+host)
	s.mu.Unlock()
	return nil
}

// renew obtains a fresh wildcard certificate for the server's base domain and
// installs it.
func (s *BaseDomainService) renew(ctx context.Context, serverID string) error {
	server, key, err := s.servers.lockReadyServer(serverID)
	if err != nil {
		return err
	}
	defer s.servers.unlock(serverID)
	base := server.BaseDomain
	if base == nil {
		return nil
	}
	zone, err := s.zones.zone(base.ZoneID)
	if err != nil {
		return err
	}
	cert, err := s.issue(ctx, zone, *base, io.Discard)
	if err != nil {
		return err
	}
	if err := s.install(ctx, server, key, base.Name, cert, io.Discard); err != nil {
		return err
	}
	base.CertExpires = cert.NotAfter
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	s.mu.Lock()
	delete(s.failedAt, serverID)
	s.mu.Unlock()
	return nil
}

var _ WildcardCertifier = (*BaseDomainService)(nil)

// issue obtains the wildcard certificate for base, writing the challenge's TXT
// record in zone, and keeps a newly created account key.
func (s *BaseDomainService) issue(ctx context.Context, zone storedZone, base BaseDomain, out io.Writer) (IssuedCert, error) {
	vaultKey := acmeAccountKey
	if base.Staging {
		vaultKey = acmeStagingAccountKey
	}
	account, err := s.vault.LoadSecret(vaultKey)
	if err != nil && !errors.Is(err, ErrSecretNotFound) {
		return IssuedCert{}, fmt.Errorf("load the Let's Encrypt account: %w", err)
	}

	ca := "Let's Encrypt"
	if base.Staging {
		ca += " staging"
	}
	progress(out, "requesting a certificate for *.%s from %s", base.Name, ca)
	cert, err := s.issuer.Issue(ctx, CertRequest{
		Names:      []string{"*." + base.Name},
		Email:      base.Email,
		Staging:    base.Staging,
		AccountKey: account,
		Challenger: zoneChallenger{dns: s.dns, cred: zone.credential()},
	}, out)
	if err != nil {
		return IssuedCert{}, fmt.Errorf("obtain the certificate: %w", err)
	}
	if account == "" && cert.AccountKey != "" {
		if err := s.vault.SaveSecret(vaultKey, cert.AccountKey); err != nil {
			return IssuedCert{}, fmt.Errorf("save the Let's Encrypt account: %w", err)
		}
	}
	progress(out, "certificate issued, valid until %s", cert.NotAfter.UTC().Format("2 Jan 2006"))
	return cert, nil
}

// install writes the certificate to the server and has its proxy serve it.
func (s *BaseDomainService) install(ctx context.Context, server Server, key, name string, cert IssuedCert, out io.Writer) error {
	script := installCertScript(server.ProxyOf(), name, cert, s.now(), true)
	if err := s.servers.runner.RunAsRoot(ctx, sshTargetFor(server, key), script, out); err != nil {
		return fmt.Errorf("install the certificate: %w", err)
	}
	return nil
}

// syncLocked writes the addresses planBaseHosts asks for and records them. The
// caller holds the server's lock.
func (s *BaseDomainService) syncLocked(ctx context.Context, server Server, key string, out io.Writer) error {
	deps, err := s.deployments.List()
	if err != nil {
		return fmt.Errorf("list deployments: %w", err)
	}
	write, remove := planBaseHosts(server, deps)
	if len(write)+len(remove) == 0 {
		return nil
	}
	script, err := baseHostsScript(server.ProxyOf(), server.BaseDomain.Name, write, remove)
	if err != nil {
		return err
	}
	for _, d := range write {
		progress(out, "https://%s → localhost:%s", d.Host, d.Upstream)
	}
	if err := s.servers.runner.RunAsRoot(ctx, sshTargetFor(server, key), script, out); err != nil {
		return fmt.Errorf("write deployment addresses: %w", err)
	}
	for _, d := range remove {
		server.Domains = removeDomain(server.Domains, d.Host)
	}
	for _, d := range write {
		server.Domains = upsertDomain(server.Domains, d)
	}
	if err := s.servers.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	return nil
}

// checkUnused refuses a base domain another server already has, or one nested
// inside (or around) another server's, since both would claim the same names.
func (s *BaseDomainService) checkUnused(serverID, name string) error {
	servers, err := s.servers.store.List()
	if err != nil {
		return fmt.Errorf("list servers: %w", err)
	}
	for _, other := range servers {
		// A wildcard domain *.name would share the base domain's DNS record and
		// certificate folder, and removing either would take both.
		if slices.ContainsFunc(other.Domains, func(d Domain) bool { return d.Host == "*."+name }) {
			return fmt.Errorf("*.%s is already a wildcard domain on %s; remove it first", name, other.Name)
		}
		if other.ID == serverID || other.BaseDomain == nil {
			continue
		}
		o := other.BaseDomain.Name
		if o == name || strings.HasSuffix(name, "."+o) || strings.HasSuffix(o, "."+name) {
			return fmt.Errorf("%s overlaps %s, the base domain of %s", name, o, other.Name)
		}
	}
	return nil
}

// planBaseHosts works out which automatic addresses the server needs: write
// holds new ones and those whose deployment moved to another port; remove
// holds those whose deployment is gone or no longer publishes a port. An
// address, once given, stays with its deployment.
func planBaseHosts(server Server, deps []Deployment) (write, remove []Domain) {
	if server.BaseDomain == nil {
		return nil, nil
	}
	base := server.BaseDomain.Name

	wanted := map[string]Deployment{}
	for _, dep := range deps {
		if dep.ServerID == server.ID && dep.Port > 0 {
			wanted[DeploymentIDFor(dep)] = dep
		}
	}

	taken := map[string]bool{}
	has := map[string]bool{}
	for _, d := range server.Domains {
		taken[d.Host] = true
		for _, a := range d.Aliases {
			taken[a] = true
		}
		if !d.Base {
			continue
		}
		dep, ok := wanted[d.Deployment]
		if !ok || !strings.HasSuffix(d.Host, "."+base) {
			remove = append(remove, d)
			continue
		}
		has[d.Deployment] = true
		if port := strconv.Itoa(dep.Port); d.Upstream != port {
			d.Upstream = port
			write = append(write, d)
		}
	}

	ids := make([]string, 0, len(wanted))
	for id := range wanted {
		if !has[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		dep := wanted[id]
		host, ok := freeBaseHost(dep, id, base, taken)
		if !ok {
			continue
		}
		taken[host] = true
		write = append(write, Domain{
			Host:       host,
			Upstream:   strconv.Itoa(dep.Port),
			Deployment: id,
			Base:       true,
			CreatedAt:  time.Now().UTC(),
		})
	}
	return write, remove
}

// freeBaseHost names a deployment's address: "<repo>-<environment>.<base>",
// with a piece of the deployment id added when that name is already taken (the
// same repo name under two accounts, or a custom domain with that name).
func freeBaseHost(dep Deployment, id, base string, taken map[string]bool) (string, bool) {
	label := baseLabel(dep.Repo + "-" + dep.Environment)
	suffix := strings.TrimPrefix(id, "mtb-")
	if len(suffix) > 6 {
		suffix = suffix[:6]
	}
	for _, l := range []string{label, strings.Trim(label+"-"+suffix, "-")} {
		host := l + "." + base
		if l != "" && !taken[host] && hostname.MatchString(host) && len(host) <= 253 {
			return host, true
		}
	}
	return "", false
}

// baseLabel turns s into one DNS label: lower case, letters, digits and single
// dashes, at most 56 characters so a dash and six more still fit in 63.
func baseLabel(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	label := b.String()
	if len(label) > 56 {
		label = label[:56]
	}
	return strings.Trim(label, "-")
}

// wildcardRecord is the DNS record that sends every name under base to ip: an A
// record for IPv4, AAAA for IPv6.
func wildcardRecord(base, ip string) (DNSRecord, error) {
	rec, err := addressRecord("*."+base, ip)
	if err != nil {
		return DNSRecord{}, fmt.Errorf("the server's address %q is not an IP address, so a DNS record can't point at it", ip)
	}
	return rec, nil
}

// zoneChallenger publishes DNS-01 challenge records in one connected zone.
type zoneChallenger struct {
	dns  DNSProvider
	cred DNSCredential
}

func (c zoneChallenger) Present(ctx context.Context, name, value string) error {
	return c.dns.SetRecord(ctx, c.cred, DNSRecord{Type: "TXT", Name: name, Content: value})
}

func (c zoneChallenger) CleanUp(ctx context.Context, name, value string) error {
	return c.dns.DeleteRecord(ctx, c.cred, DNSRecord{Type: "TXT", Name: name, Content: value})
}

// certDir is where a base domain's certificate lives on the server.
func certDir(name string) string {
	return traefik.HostCertsDir + "/" + name
}

const scriptHeader = `#!/usr/bin/env bash
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
log() { echo "==> $*"; }

`

// ensureNginx installs and starts nginx when the server has never served a
// domain, without the package update when it is already there.
const ensureNginx = `if ! command -v nginx >/dev/null 2>&1; then
  log "installing nginx"
  apt-get update -y -o Acquire::AllowReleaseInfoChange::Label=true -o Acquire::AllowReleaseInfoChange::Suite=true \
    || log "warning: apt-get update reported errors; continuing with the package lists it could fetch"
  apt-get install -y nginx
fi
systemctl enable --now nginx
`

// installCertScript writes a base domain's certificate and key to the server,
// readable by root only, and has the proxy serve it: nginx reloads, Traefik is
// started if need be and told about the certificate. The key reaches the server
// on the script's stdin, never on a command line.
// fallback adds, for nginx, the site answering unserved names under *.name
// with 404: a base domain wants it, while a wildcard domain is itself the site
// for every name under it.
func installCertScript(proxy, name string, cert IssuedCert, at time.Time, fallback bool) string {
	dir := certDir(name)
	var b strings.Builder
	b.WriteString(scriptHeader)
	fmt.Fprintf(&b, "DIR=%q\n", dir)
	fmt.Fprintf(&b, "install -d -m 700 %q \"$DIR\"\n", traefik.HostCertsDir)
	b.WriteString("umask 077\n")
	b.WriteString("cat > \"$DIR/fullchain.pem.new\" <<'MOUNTABO_CERT'\n")
	b.WriteString(strings.TrimSpace(cert.CertPEM))
	b.WriteString("\nMOUNTABO_CERT\n")
	b.WriteString("cat > \"$DIR/privkey.pem.new\" <<'MOUNTABO_KEY'\n")
	b.WriteString(strings.TrimSpace(cert.KeyPEM))
	b.WriteString("\nMOUNTABO_KEY\n")
	b.WriteString("mv -f \"$DIR/fullchain.pem.new\" \"$DIR/fullchain.pem\"\n")
	b.WriteString("mv -f \"$DIR/privkey.pem.new\" \"$DIR/privkey.pem\"\n")
	fmt.Fprintf(&b, "log %q\n", "installed the certificate for *."+name)
	if proxy == ProxyTraefik {
		b.WriteString(traefik.Ensure())
		fmt.Fprintf(&b, "cat > %q <<'MOUNTABO_TRAEFIK_CERTS'\n", traefik.CertificatesPath(name))
		b.WriteString(traefik.CertificatesFile(name, at.UTC().Format(time.RFC3339)))
		b.WriteString("MOUNTABO_TRAEFIK_CERTS\n")
		return b.String()
	}
	b.WriteString(ensureNginx)
	if fallback {
		b.WriteString(nginx.FallbackSite(name, dir))
	}
	b.WriteString(nginx.Reload)
	return b.String()
}

// baseHostsScript writes the routes of the addresses in write and drops those
// in remove, then reloads nginx once (Traefik picks route files up itself).
func baseHostsScript(proxy, base string, write, remove []Domain) (string, error) {
	var b strings.Builder
	b.WriteString(scriptHeader)
	if proxy == ProxyTraefik {
		b.WriteString(traefik.Ensure())
		for _, d := range remove {
			b.WriteString(traefik.RemoveRoute(traefik.Config{Domain: d.Host}))
		}
		for _, d := range write {
			b.WriteString(traefik.SharedCertRoute(traefik.Config{Domain: d.Host, Upstream: d.Upstream}))
		}
		return b.String(), nil
	}
	b.WriteString(ensureNginx)
	for _, d := range remove {
		b.WriteString(nginx.RemoveSite(nginx.Config{Domain: d.Host}))
	}
	for _, d := range write {
		site, err := nginx.SharedCertSite(nginx.Config{Domain: d.Host, Upstream: d.Upstream, CertDir: certDir(base)})
		if err != nil {
			return "", err
		}
		b.WriteString(site)
	}
	b.WriteString(nginx.Reload)
	return b.String(), nil
}

// removeBaseScript drops every automatic address and then the certificate they
// were served with. The sites go first: nginx refuses a config whose
// certificate file is missing.
func removeBaseScript(proxy, base string, hosts []Domain) string {
	var b strings.Builder
	b.WriteString(scriptHeader)
	fmt.Fprintf(&b, "log %q\n", "removing the base domain "+base)
	if proxy == ProxyTraefik {
		for _, d := range hosts {
			b.WriteString(traefik.RemoveRoute(traefik.Config{Domain: d.Host}))
		}
		fmt.Fprintf(&b, "rm -f %q\n", traefik.CertificatesPath(base))
	} else {
		for _, d := range hosts {
			b.WriteString(nginx.RemoveSite(nginx.Config{Domain: d.Host}))
		}
		b.WriteString(nginx.RemoveFallback(base))
		b.WriteString("if command -v nginx >/dev/null 2>&1 && nginx -t; then\n  systemctl reload nginx || systemctl restart nginx\nfi\n")
	}
	fmt.Fprintf(&b, "rm -rf %q\n", certDir(base))
	return b.String()
}

// sshTargetFor is how Berth reaches a set-up server.
func sshTargetFor(server Server, key string) SSHTarget {
	return SSHTarget{Host: server.IP, Port: server.SSHPort, User: BootstrapUser, PrivateKey: key, Fingerprint: server.Fingerprint}
}
