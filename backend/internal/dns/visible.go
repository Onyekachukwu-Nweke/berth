package dns

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// visibleFor is how long WaitVisible polls before giving up.
const visibleFor = 3 * time.Minute

// WaitVisible polls the nameservers of the zone rec sits in until every one
// serves it (an A, AAAA or TXT record), for up to three minutes. Asking them
// directly avoids waiting out a public resolver's cache, and it is what Let's
// Encrypt asks too.
func WaitVisible(ctx context.Context, rec usecase.DNSRecord) error {
	rec.Name = probeName(rec.Name)
	servers, err := nameservers(ctx, rec.Name)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(visibleFor)
	for {
		if servedByAll(ctx, servers, rec) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is not served by every nameserver after %s", rec.Name, visibleFor)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// probeName is the name to look up to see rec: a wildcard's own name can't be
// asked for (Go's resolver refuses "*"), so ask for a random name under it,
// which the nameservers answer from the wildcard.
func probeName(name string) string {
	rest, ok := strings.CutPrefix(name, "*.")
	if !ok {
		return name
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "berth-probe-" + hex.EncodeToString(b) + "." + rest
}

// nameservers finds the authoritative nameservers of the closest zone at or
// above name, walking up a label at a time.
func nameservers(ctx context.Context, name string) ([]string, error) {
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	for i := 0; i < len(labels)-1; i++ {
		ns, err := net.DefaultResolver.LookupNS(ctx, strings.Join(labels[i:], ".")+".")
		if err == nil && len(ns) > 0 {
			out := make([]string, 0, len(ns))
			for _, n := range ns {
				out = append(out, strings.TrimSuffix(n.Host, "."))
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("could not find the nameservers for %s", name)
}

func servedByAll(ctx context.Context, servers []string, rec usecase.DNSRecord) bool {
	fqdn := strings.TrimSuffix(rec.Name, ".") + "."
	for _, server := range servers {
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
			},
		}
		lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
		var values []string
		var err error
		switch rec.Type {
		case "TXT":
			values, err = r.LookupTXT(lookup, fqdn)
		case "A", "AAAA":
			var ips []net.IP
			network := "ip4"
			if rec.Type == "AAAA" {
				network = "ip6"
			}
			ips, err = r.LookupIP(lookup, network, fqdn)
			for _, ip := range ips {
				values = append(values, ip.String())
			}
		default:
			cancel()
			return true
		}
		cancel()
		if err != nil || !slices.Contains(values, rec.Content) {
			return false
		}
	}
	return true
}
