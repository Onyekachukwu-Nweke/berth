package dns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// digitalOcean is DigitalOcean's v2 domains API. Records are written with a
// name relative to the zone ("*.srv1", or "@" for the zone itself) and listed
// by their full name.
type digitalOcean struct{ c *Client }

type doRecord struct {
	ID   int    `json:"id,omitempty"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

func doError(status int, body []byte) error {
	var reply struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &reply) == nil && reply.Message != "" {
		return fmt.Errorf("digitalocean: %s (%s)", reply.Message, reply.ID)
	}
	return fmt.Errorf("digitalocean: HTTP %d", status)
}

// relative is name as DigitalOcean writes it within zone.
func relative(name, zone string) string {
	if name == zone {
		return "@"
	}
	return strings.TrimSuffix(name, "."+zone)
}

func (p digitalOcean) domain(zone string) string {
	return p.c.digitalOcean + "/domains/" + url.PathEscape(zone)
}

func (p digitalOcean) checkZone(ctx context.Context, cred usecase.DNSCredential) error {
	err := p.c.call(ctx, http.MethodGet, p.domain(cred.Zone), cred.Token, nil, nil, func(status int, body []byte) error {
		if status == http.StatusNotFound {
			return fmt.Errorf("digitalocean: %s is not a domain on this account", cred.Zone)
		}
		return doError(status, body)
	})
	return err
}

func (p digitalOcean) records(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) ([]doRecord, error) {
	var reply struct {
		Records []doRecord `json:"domain_records"`
	}
	q := url.Values{"type": {rec.Type}, "name": {rec.Name}, "per_page": {"200"}}
	u := p.domain(cred.Zone) + "/records?" + q.Encode()
	if err := p.c.call(ctx, http.MethodGet, u, cred.Token, nil, &reply, doError); err != nil {
		return nil, err
	}
	return reply.Records, nil
}

func (p digitalOcean) setRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	existing, err := p.records(ctx, cred, rec)
	if err != nil {
		return err
	}
	// 60 seconds keeps a moved server or a challenge record quick to update;
	// DigitalOcean's floor is 30.
	body := doRecord{Type: rec.Type, Name: relative(rec.Name, cred.Zone), Data: rec.Content, TTL: 60}
	base := p.domain(cred.Zone) + "/records"
	if len(existing) == 0 {
		return p.c.call(ctx, http.MethodPost, base, cred.Token, body, nil, doError)
	}
	if err := p.c.call(ctx, http.MethodPut, base+"/"+strconv.Itoa(existing[0].ID), cred.Token, body, nil, doError); err != nil {
		return err
	}
	for _, extra := range existing[1:] {
		if err := p.c.call(ctx, http.MethodDelete, base+"/"+strconv.Itoa(extra.ID), cred.Token, nil, nil, doError); err != nil {
			return err
		}
	}
	return nil
}

func (p digitalOcean) deleteRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	existing, err := p.records(ctx, cred, rec)
	if err != nil {
		return err
	}
	base := p.domain(cred.Zone) + "/records"
	for _, r := range existing {
		if err := p.c.call(ctx, http.MethodDelete, base+"/"+strconv.Itoa(r.ID), cred.Token, nil, nil, doError); err != nil {
			return err
		}
	}
	return nil
}

func (p digitalOcean) contents(ctx context.Context, cred usecase.DNSCredential, kind, name string) ([]string, error) {
	recs, err := p.records(ctx, cred, usecase.DNSRecord{Type: kind, Name: name})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		// DigitalOcean returns a CNAME's target relative to the zone when it
		// sits inside it ("@" or "www"); make it absolute.
		data := r.Data
		if kind == "CNAME" && data == "@" {
			data = cred.Zone
		}
		out = append(out, strings.TrimSuffix(data, "."))
	}
	return out, nil
}
