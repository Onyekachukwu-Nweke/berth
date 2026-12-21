package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The DNS providers Berth can write records with.
const (
	DNSCloudflare   = "cloudflare"
	DNSDigitalOcean = "digitalocean"
)

// ErrSecretNotFound is returned by a SecretVault when nothing is stored under a
// key, so a missing value can be told apart from a failed read.
var ErrSecretNotFound = errors.New("secret not found")

// ErrZoneNotFound is returned when no connected DNS zone has the given id.
var ErrZoneNotFound = errors.New("dns zone not found")

// DNSZone is a domain whose DNS Berth may edit, through the provider that hosts
// it, with a token an admin supplied. The token is never on this struct: it
// stays sealed in the vault and is only read to call the provider.
type DNSZone struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// adminOnly reports whether name, in the zone, is one only an admin may add:
// the domain itself, its www, and the wildcard over the whole domain, which
// would take every name nobody has used yet. Every other name in a connected
// zone is anyone's who deploys, as long as no record exists for it.
func (z DNSZone) adminOnly(name string) bool {
	return name == z.Name || name == "www."+z.Name || name == "*."+z.Name
}

// DNSCredential is what a DNSProvider needs to edit one zone.
type DNSCredential struct {
	Provider string
	Zone     string
	Token    string
}

// DNSRecord is one DNS record. Name is fully qualified, without a trailing dot
// ("*.srv1.apps.example.com").
type DNSRecord struct {
	Type    string
	Name    string
	Content string
}

// DNSRecordReader reads a zone's records at its DNS host, and waits until a
// record is served by the zone's own nameservers.
type DNSRecordReader interface {
	Records(ctx context.Context, cred DNSCredential, kind, name string) ([]string, error)
	WaitVisible(ctx context.Context, rec DNSRecord) error
}

// DNSRecords both edits and reads a zone's records.
type DNSRecords interface {
	DNSProvider
	DNSRecordReader
}

// DNSProvider edits records in a zone at its DNS host. SetRecord leaves exactly
// one record of the type and name, holding Content; DeleteRecord removes every
// record of the type and name, and succeeds when there are none.
type DNSProvider interface {
	CheckZone(ctx context.Context, cred DNSCredential) error
	SetRecord(ctx context.Context, cred DNSCredential, rec DNSRecord) error
	DeleteRecord(ctx context.Context, cred DNSCredential, rec DNSRecord) error
}

// dnsZonesKey is the vault entry holding every connected zone with its token.
const dnsZonesKey = "dns-zones"

// storedZone is a zone as sealed in the vault, token included.
type storedZone struct {
	DNSZone
	Token string `json:"token"`
}

func (z storedZone) credential() DNSCredential {
	return DNSCredential{Provider: z.Provider, Zone: z.Name, Token: z.Token}
}

// DNSZoneService keeps the DNS zones admins connected, so Berth can create the
// records a server's base domain needs. Zones and tokens live together in one
// sealed vault entry; the mutex keeps concurrent edits from losing each other.
type DNSZoneService struct {
	vault   SecretVault
	dns     DNSProvider
	servers ServerStore
	mu      sync.Mutex
}

// NewDNSZoneService wires the service to the vault, the DNS provider used to
// check a token before it is saved, and the server store (a zone a server's
// base domain uses can't be removed).
func NewDNSZoneService(vault SecretVault, dns DNSProvider, servers ServerStore) *DNSZoneService {
	return &DNSZoneService{vault: vault, dns: dns, servers: servers}
}

// List returns the connected zones, without their tokens.
func (s *DNSZoneService) List() ([]DNSZone, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make([]DNSZone, 0, len(stored))
	for _, z := range stored {
		out = append(out, z.DNSZone)
	}
	return out, nil
}

// Add connects a zone: it checks the token can reach the zone at the provider,
// then seals both in the vault. A zone already connected is refused rather than
// silently re-keyed; remove it first to change its token.
func (s *DNSZoneService) Add(ctx context.Context, provider, name, token string) (DNSZone, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	token = strings.TrimSpace(token)
	if provider != DNSCloudflare && provider != DNSDigitalOcean {
		return DNSZone{}, forbidden("unknown DNS provider %q (use %q or %q)", provider, DNSCloudflare, DNSDigitalOcean)
	}
	if !hostname.MatchString(name) {
		return DNSZone{}, forbidden("invalid zone %q: use the domain itself, e.g. example.com", name)
	}
	if token == "" {
		return DNSZone{}, forbidden("an API token is required")
	}
	z := storedZone{
		DNSZone: DNSZone{ID: newID(), Provider: provider, Name: name, CreatedAt: time.Now().UTC()},
		Token:   token,
	}
	if err := s.dns.CheckZone(ctx, z.credential()); err != nil {
		return DNSZone{}, forbidden("check %s on %s: %v", name, provider, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.load()
	if err != nil {
		return DNSZone{}, err
	}
	for _, existing := range stored {
		if existing.Name == name {
			return DNSZone{}, forbidden("%s is already connected", name)
		}
	}
	if err := s.save(append(stored, z)); err != nil {
		return DNSZone{}, err
	}
	return z.DNSZone, nil
}

// Remove disconnects a zone and forgets its token. A zone that a server's base
// domain still uses is refused, since that domain's certificate could no longer
// be renewed.
func (s *DNSZoneService) Remove(id string) error {
	servers, err := s.servers.List()
	if err != nil {
		return fmt.Errorf("list servers: %w", err)
	}
	for _, srv := range servers {
		if srv.BaseDomain != nil && srv.BaseDomain.ZoneID == id {
			return forbidden("%s uses this zone for its base domain %s; remove that first", srv.Name, srv.BaseDomain.Name)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.load()
	if err != nil {
		return err
	}
	kept := make([]storedZone, 0, len(stored))
	for _, z := range stored {
		if z.ID != id {
			kept = append(kept, z)
		}
	}
	if len(kept) == len(stored) {
		return ErrZoneNotFound
	}
	return s.save(kept)
}

// covering returns the connected zone that name falls under (name itself or a
// subdomain of it), the most specific one when zones nest.
func (s *DNSZoneService) covering(name string) (storedZone, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.load()
	if err != nil {
		return storedZone{}, false, err
	}
	var best storedZone
	found := false
	for _, z := range stored {
		if (name == z.Name || strings.HasSuffix(name, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best, found = z, true
		}
	}
	return best, found, nil
}

// zone returns the connected zone with the given id.
func (s *DNSZoneService) zone(id string) (storedZone, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.load()
	if err != nil {
		return storedZone{}, err
	}
	for _, z := range stored {
		if z.ID == id {
			return z, nil
		}
	}
	return storedZone{}, ErrZoneNotFound
}

// load reads the sealed zone list. Nothing stored yet is an empty list; any
// other failure is returned, so a failed read is never saved over the list.
func (s *DNSZoneService) load() ([]storedZone, error) {
	blob, err := s.vault.LoadSecret(dnsZonesKey)
	if errors.Is(err, ErrSecretNotFound) || (err == nil && blob == "") {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load dns zones: %w", err)
	}
	var stored []storedZone
	if err := json.Unmarshal([]byte(blob), &stored); err != nil {
		return nil, fmt.Errorf("read dns zones: %w", err)
	}
	return stored, nil
}

func (s *DNSZoneService) save(stored []storedZone) error {
	blob, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("encode dns zones: %w", err)
	}
	if err := s.vault.SaveSecret(dnsZonesKey, string(blob)); err != nil {
		return fmt.Errorf("save dns zones: %w", err)
	}
	return nil
}
