package usecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"
)

// What Berth will do about one name's DNS when a domain is added. Shown in the
// preview, so the person adding it knows whether they must change DNS too.
const (
	// DNSCreate: Berth creates the record in a connected zone.
	DNSCreate = "create"
	// DNSReplace: an admin asked Berth to replace records pointing elsewhere.
	DNSReplace = "replace"
	// DNSReady: the name already points at the server.
	DNSReady = "ready"
	// DNSCovered: the server's base domain wildcard already covers the name.
	DNSCovered = "covered"
	// DNSManual: Berth can't write this name's record; point it by hand.
	DNSManual = "manual"
	// DNSConflict: the name points somewhere else and Berth won't change it.
	// Adding the domain is refused.
	DNSConflict = "conflict"
)

// DNSStep is the plan for one of a domain's names.
type DNSStep struct {
	Name   string `json:"name"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

// dnsWrite is one record Berth will write: rec, after deleting clear (records
// of another type that point elsewhere, when an admin asked to replace them).
type dnsWrite struct {
	cred  DNSCredential
	rec   DNSRecord
	clear []DNSRecord
	fresh bool // nothing was there before, so a failed setup removes it again
}

// dnsPlan is what adding a domain will do to DNS.
type dnsPlan struct {
	steps  []DNSStep
	writes []dnsWrite
}

// refusal is the error that stops a plan with a conflict, nil otherwise.
func (p dnsPlan) refusal() error {
	var msgs []string
	for _, st := range p.steps {
		if st.Action == DNSConflict {
			msgs = append(msgs, st.Detail)
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return forbidden("%s", strings.Join(msgs, "; "))
}

// WildcardCertifier obtains a wildcard certificate for *.name, proving control
// of it through the connected DNS zone that covers name.
type WildcardCertifier interface {
	Certify(ctx context.Context, name string, staging bool, out io.Writer) (IssuedCert, error)
}

// UseCertificates lets wildcard domains be added: their certificate can only be
// proved through DNS, so Berth obtains it itself.
func (s *ServerService) UseCertificates(c WildcardCertifier) {
	s.certs = c
}

// checkWildcard refuses a wildcard domain Berth can't get a certificate for,
// one outside every connected zone, or the server's own base domain again; and
// a developer's over a whole zone, which is an admin's to add.
func (s *ServerService) checkWildcard(ctx context.Context, server Server, host string) error {
	name := strings.TrimPrefix(host, "*.")
	if server.BaseDomain != nil && name == server.BaseDomain.Name {
		return forbidden("%s is this server's base domain already", host)
	}
	how := "connect its DNS zone under Access → DNS zones"
	if s.certs == nil || s.zones == nil {
		return forbidden("a wildcard domain's certificate is proved through DNS, so %s must be in a DNS zone connected to berth: %s", host, how)
	}
	zone, ok, err := s.zones.covering(name)
	if err != nil {
		return err
	}
	if !ok {
		return forbidden("a wildcard domain's certificate is proved through DNS, so %s must be in a DNS zone connected to berth: %s", host, how)
	}
	if user, _ := UserFrom(ctx); !user.IsAdmin && zone.adminOnly(host) {
		return forbidden("%s would serve every unused name in %s, so only an admin may add it", host, zone.Name)
	}
	return nil
}

// UseDNS lets domain changes write their own DNS records in the zones admins
// connected. Without it, every domain's DNS is pointed by hand.
func (s *ServerService) UseDNS(zones *DNSZoneService, records DNSRecords) {
	s.zones = zones
	s.dns = records
}

// planDNS works out each name's DNS for a domain on server. It only reads.
// Anyone who deploys may use any name in a connected zone, except the few only
// an admin may add (adminOnly). Nobody's domain replaces a record that exists
// and points elsewhere, except an admin's who asked to (replace).
func (s *ServerService) planDNS(ctx context.Context, server Server, names []string, replace bool) (dnsPlan, error) {
	servers, err := s.store.List()
	if err != nil {
		return dnsPlan{}, fmt.Errorf("list servers: %w", err)
	}
	user, _ := UserFrom(ctx)
	ip := server.IP
	byHand := func(name, why string) DNSStep {
		return DNSStep{Name: name, Action: DNSManual, Detail: fmt.Sprintf("point an A record for %s at %s at your DNS host%s", name, ip, why)}
	}

	var plan dnsPlan
	for _, name := range names {
		if other, ok := baseDomainOver(servers, name); ok {
			if other.ID == server.ID {
				plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSCovered, Detail: fmt.Sprintf("*.%s already points %s here", other.BaseDomain.Name, name)})
				continue
			}
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSConflict, Detail: fmt.Sprintf("%s is under %s, the base domain of %s; use another name", name, other.BaseDomain.Name, other.Name)})
			continue
		}
		// A name directly under another server's wildcard domain would take
		// that name from the wildcard's app. Only an admin may, by choice.
		if other, d, ok := wildcardOver(servers, server.ID, name); ok && (!user.IsAdmin || !replace) {
			next := "use another name, or ask an admin"
			if user.IsAdmin {
				next = "choose to replace to serve it here instead"
			}
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSConflict, Detail: fmt.Sprintf("%s is served by %s, a wildcard domain on %s; %s", name, d.Host, other.Name, next)})
			continue
		}
		want, err := addressRecord(name, ip)
		if err != nil || s.zones == nil {
			plan.steps = append(plan.steps, byHand(name, ""))
			continue
		}
		zone, ok, err := s.zones.covering(name)
		if err != nil {
			return dnsPlan{}, err
		}
		if !ok {
			plan.steps = append(plan.steps, byHand(name, ""))
			continue
		}
		if !user.IsAdmin && zone.adminOnly(name) {
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSConflict, Detail: fmt.Sprintf("only an admin may add %s, one of %s's main names; ask an admin", name, zone.Name)})
			continue
		}

		cred := zone.credential()
		var elsewhere []DNSRecord
		existing := 0
		for _, kind := range []string{"A", "AAAA", "CNAME"} {
			contents, err := s.dns.Records(ctx, cred, kind, name)
			if err != nil {
				return dnsPlan{}, fmt.Errorf("read the DNS records of %s: %w", name, err)
			}
			for _, c := range contents {
				existing++
				if kind != want.Type || c != want.Content {
					elsewhere = append(elsewhere, DNSRecord{Type: kind, Name: name, Content: c})
				}
			}
		}

		switch {
		case existing == 0:
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSCreate, Detail: fmt.Sprintf("berth creates %s %s → %s in %s", want.Type, name, ip, zone.Name)})
			plan.writes = append(plan.writes, dnsWrite{cred: cred, rec: want, fresh: true})
		case len(elsewhere) == 0:
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSReady, Detail: fmt.Sprintf("%s already points at %s", name, ip)})
		case user.IsAdmin && replace:
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSReplace, Detail: fmt.Sprintf("berth replaces %s with %s %s → %s in %s", describe(elsewhere), want.Type, name, ip, zone.Name)})
			var drop []DNSRecord
			for _, r := range elsewhere {
				if r.Type != want.Type && !slices.ContainsFunc(drop, func(c DNSRecord) bool { return c.Type == r.Type }) {
					drop = append(drop, DNSRecord{Type: r.Type, Name: name})
				}
			}
			plan.writes = append(plan.writes, dnsWrite{cred: cred, rec: want, clear: drop})
		case user.IsAdmin:
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSConflict, Detail: fmt.Sprintf("a record already exists for %s (it points at %s); berth won't replace it unless you choose to replace it here", name, describe(elsewhere))})
		default:
			plan.steps = append(plan.steps, DNSStep{Name: name, Action: DNSConflict, Detail: fmt.Sprintf("a record already exists for %s (it points at %s); ask an admin", name, describe(elsewhere))})
		}
	}
	return plan, nil
}

// applyDNS writes the plan's records and waits until the zone's nameservers
// serve them, so the certificate check that follows finds them. It returns
// the names whose record Berth now manages.
func (s *ServerService) applyDNS(ctx context.Context, plan dnsPlan, out io.Writer) ([]string, error) {
	for _, st := range plan.steps {
		if st.Action == DNSManual {
			progress(out, "note: %s", st.Detail)
		}
	}
	var managed []string
	for _, w := range plan.writes {
		for _, c := range w.clear {
			if err := s.dns.DeleteRecord(ctx, w.cred, c); err != nil {
				return managed, fmt.Errorf("remove the %s record of %s: %w", c.Type, c.Name, err)
			}
		}
		progress(out, "pointing %s at %s in %s", w.rec.Name, w.rec.Content, w.cred.Zone)
		if err := s.dns.SetRecord(ctx, w.cred, w.rec); err != nil {
			return managed, fmt.Errorf("write the DNS record of %s: %w", w.rec.Name, err)
		}
		managed = append(managed, w.rec.Name)
	}
	for _, w := range plan.writes {
		progress(out, "waiting for %s to be served by its nameservers", w.rec.Name)
		wait, cancel := context.WithTimeout(ctx, 4*time.Minute)
		err := s.dns.WaitVisible(wait, w.rec)
		cancel()
		if err != nil {
			// The certificate check may still find it; its answer is the one
			// that counts.
			progress(out, "note: %v; going ahead", err)
		}
	}
	return managed, nil
}

// undoDNS removes the records a failed setup created. Replaced records can't
// be put back, so they stay pointing here.
func (s *ServerService) undoDNS(ctx context.Context, plan dnsPlan, out io.Writer) {
	for _, w := range plan.writes {
		if !w.fresh {
			continue
		}
		if err := s.dns.DeleteRecord(ctx, w.cred, w.rec); err != nil {
			progress(out, "note: could not remove the DNS record of %s: %v", w.rec.Name, err)
		}
	}
}

// releaseDNS deletes the records Berth wrote for d, but only those still
// pointing at the server: a record someone has since pointed elsewhere is
// left alone. Best-effort; the domain is already gone from the server.
func (s *ServerService) releaseDNS(ctx context.Context, server Server, d Domain, out io.Writer) {
	if s.zones == nil {
		return
	}
	for _, name := range d.ManagedDNS {
		zone, ok, err := s.zones.covering(name)
		if err != nil || !ok {
			progress(out, "note: the DNS record of %s was left in place (its zone is no longer connected)", name)
			continue
		}
		cred := zone.credential()
		for _, kind := range []string{"A", "AAAA"} {
			contents, err := s.dns.Records(ctx, cred, kind, name)
			if err != nil {
				progress(out, "note: could not read the DNS record of %s: %v", name, err)
				continue
			}
			if len(contents) == 0 {
				continue
			}
			if slices.ContainsFunc(contents, func(c string) bool { return c != server.IP }) {
				progress(out, "note: the %s record of %s now points at %s, so it was left in place", kind, name, strings.Join(contents, ", "))
				continue
			}
			if err := s.dns.DeleteRecord(ctx, cred, DNSRecord{Type: kind, Name: name}); err != nil {
				progress(out, "note: could not remove the DNS record of %s: %v", name, err)
				continue
			}
			progress(out, "removed the DNS record of %s", name)
		}
	}
}

// configureDomain serves in on the server: it writes the DNS records it may,
// runs the proxy script, and records the domain (tagged with deployment, when
// one owns it). DNS a failed setup created is removed again. The caller holds
// the server's lock.
func (s *ServerService) configureDomain(ctx context.Context, server Server, key string, in DomainInput, deployment string, out io.Writer) error {
	wildcard := isWildcard(in.Host)
	if wildcard {
		if err := s.checkWildcard(ctx, server, in.Host); err != nil {
			return err
		}
	}
	plan, err := s.planDNS(ctx, server, in.names(), in.ReplaceDNS)
	if err != nil {
		return err
	}
	if err := plan.refusal(); err != nil {
		return err
	}
	script, err := domainScript(server.ProxyOf(), in)
	if err != nil {
		return err
	}
	// Undoing must finish even when the request that started it is gone.
	undo := context.WithoutCancel(ctx)
	managed, err := s.applyDNS(ctx, plan, out)
	if err != nil {
		s.undoDNS(undo, plan, out)
		return err
	}
	_, existing := findDomain(server.Domains, in.Host)
	var expires *time.Time
	if wildcard {
		// The certificate goes on before the site that uses it: nginx refuses
		// a site whose certificate file is missing.
		expires, err = s.wildcardCert(ctx, server, key, in, out)
		if err != nil {
			s.undoDNS(undo, plan, out)
			return err
		}
	}
	if runErr := s.runner.RunAsRoot(ctx, sshTargetFor(server, key), script, out); runErr != nil {
		if wildcard && !existing {
			// A new wildcard leaves nothing behind: not its site, and not its
			// certificate and private key.
			cleanup := removeDomainScript(server, in.Host) + wildcardCertCleanup(strings.TrimPrefix(in.Host, "*."))
			_ = s.runner.RunAsRoot(undo, sshTargetFor(server, key), cleanup, out)
		}
		s.undoDNS(undo, plan, out)
		return fmt.Errorf("configure domain: %w", runErr)
	}

	d := in.toDomain()
	d.CertExpires = expires
	d.Deployment = deployment
	d.ManagedDNS = keptManagedDNS(server.Domains, in, managed)
	server.Domains = upsertDomain(server.Domains, d)
	if err := s.store.Save(server); err != nil {
		return fmt.Errorf("save server: %w", err)
	}
	return nil
}

// findDomain returns the stored domain with host.
func findDomain(domains []Domain, host string) (Domain, bool) {
	i := slices.IndexFunc(domains, func(d Domain) bool { return strings.EqualFold(d.Host, host) })
	if i < 0 {
		return Domain{}, false
	}
	return domains[i], true
}

// Developers may have Berth obtain at most devCertsPerDay wildcard
// certificates a day: Let's Encrypt limits certificates per registered domain
// and per account, and those limits are shared with everyone else's.
const devCertsPerDay = 5

// wildcardCert has the wildcard domain's certificate on the server and returns
// when it expires. Re-adding a domain whose certificate isn't due for renewal
// keeps it rather than asking Let's Encrypt again.
func (s *ServerService) wildcardCert(ctx context.Context, server Server, key string, in DomainInput, out io.Writer) (*time.Time, error) {
	name := strings.TrimPrefix(in.Host, "*.")
	if old, ok := findDomain(server.Domains, in.Host); ok && old.CertExpires != nil && old.Staging == in.Staging &&
		time.Now().Add(renewBefore).Before(*old.CertExpires) {
		progress(out, "keeping the certificate for %s, valid until %s", in.Host, old.CertExpires.UTC().Format("2 Jan 2006"))
		return old.CertExpires, nil
	}
	if err := s.countCert(ctx); err != nil {
		return nil, err
	}
	cert, err := s.certs.Certify(ctx, name, in.Staging, out)
	if err != nil {
		return nil, err
	}
	install := installCertScript(server.ProxyOf(), name, cert, time.Now(), false)
	if runErr := s.runner.RunAsRoot(ctx, sshTargetFor(server, key), install, out); runErr != nil {
		if _, existing := findDomain(server.Domains, in.Host); !existing {
			_ = s.runner.RunAsRoot(context.WithoutCancel(ctx), sshTargetFor(server, key), wildcardCertCleanup(name), out)
		}
		return nil, fmt.Errorf("install the certificate: %w", runErr)
	}
	return &cert.NotAfter, nil
}

// countCert records a developer's certificate request, refusing it past
// devCertsPerDay in the last day. Admins aren't limited.
func (s *ServerService) countCert(ctx context.Context) error {
	user, _ := UserFrom(ctx)
	if user.IsAdmin {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.certsIssued == nil {
		s.certsIssued = map[string][]time.Time{}
	}
	now := time.Now()
	recent := slices.DeleteFunc(s.certsIssued[user.Login], func(t time.Time) bool { return now.Sub(t) >= 24*time.Hour })
	if len(recent) >= devCertsPerDay {
		return forbidden("you've had %d wildcard certificates today, the most a developer may; try again tomorrow or ask an admin", devCertsPerDay)
	}
	s.certsIssued[user.Login] = append(recent, now)
	return nil
}

// keptManagedDNS is the names whose record Berth manages after re-adding a
// domain: those it just wrote, plus those it wrote before that the domain
// still has.
func keptManagedDNS(domains []Domain, in DomainInput, written []string) []string {
	out := slices.Clone(written)
	names := in.names()
	for _, d := range domains {
		if !strings.EqualFold(d.Host, in.Host) {
			continue
		}
		for _, n := range d.ManagedDNS {
			if slices.Contains(names, n) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// previewDNS is the DNS plan for the preview: an error reading the zone
// becomes a step saying so rather than failing the preview.
func (s *ServerService) previewDNS(ctx context.Context, server Server, in DomainInput) []DNSStep {
	if isWildcard(in.Host) {
		if err := s.checkWildcard(ctx, server, in.Host); err != nil {
			return []DNSStep{{Name: in.Host, Action: DNSConflict, Detail: err.Error()}}
		}
	}
	plan, err := s.planDNS(ctx, server, in.names(), in.ReplaceDNS)
	if err != nil {
		return []DNSStep{{Name: in.Host, Action: DNSManual, Detail: err.Error()}}
	}
	return plan.steps
}

// wildcardOver returns the wildcard domain on another server than serverID
// that serves name.
func wildcardOver(servers []Server, serverID, name string) (Server, Domain, bool) {
	for _, srv := range servers {
		if srv.ID == serverID {
			continue
		}
		for _, d := range srv.Domains {
			if wildcardCovers(d.Host, name) {
				return srv, d, true
			}
		}
	}
	return Server{}, Domain{}, false
}

// baseDomainOver returns the server whose base domain wildcard covers name.
func baseDomainOver(servers []Server, name string) (Server, bool) {
	for _, srv := range servers {
		if srv.BaseDomain != nil && strings.HasSuffix(name, "."+srv.BaseDomain.Name) {
			return srv, true
		}
	}
	return Server{}, false
}

// addressRecord is the record that points name at ip: A for IPv4, AAAA for
// IPv6.
func addressRecord(name, ip string) (DNSRecord, error) {
	addr := net.ParseIP(strings.TrimSpace(ip))
	if addr == nil {
		return DNSRecord{}, errors.New("the server's address is not an IP address")
	}
	kind := "AAAA"
	if addr.To4() != nil {
		kind = "A"
	}
	return DNSRecord{Type: kind, Name: name, Content: addr.String()}, nil
}

// describe lists records as "A 5.6.7.8, CNAME x.example.net".
func describe(recs []DNSRecord) string {
	parts := make([]string, 0, len(recs))
	for _, r := range recs {
		parts = append(parts, r.Type+" "+r.Content)
	}
	return strings.Join(parts, ", ")
}
