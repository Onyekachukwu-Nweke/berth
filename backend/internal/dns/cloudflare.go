package dns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// cloudflare is Cloudflare's v4 API. Records address their zone by id, which
// is looked up from the zone's name on each call. Records Berth writes are
// never proxied: the server terminates TLS itself, and Cloudflare's proxy
// can't cover names deeper than one level under the zone anyway.
type cloudflare struct{ c *Client }

type cfEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

type cfRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied *bool  `json:"proxied,omitempty"`
}

func cfError(status int, body []byte) error {
	var env cfEnvelope
	if json.Unmarshal(body, &env) == nil && len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		for _, e := range env.Errors {
			msgs = append(msgs, fmt.Sprintf("%s (%d)", e.Message, e.Code))
		}
		return fmt.Errorf("cloudflare: %s", strings.Join(msgs, "; "))
	}
	return fmt.Errorf("cloudflare: HTTP %d", status)
}

func (p cloudflare) zoneID(ctx context.Context, cred usecase.DNSCredential) (string, error) {
	var reply struct {
		Result []struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	u := p.c.cloudflare + "/zones?name=" + url.QueryEscape(cred.Zone)
	if err := p.c.call(ctx, http.MethodGet, u, cred.Token, nil, &reply, cfError); err != nil {
		return "", err
	}
	if len(reply.Result) == 0 {
		return "", fmt.Errorf("cloudflare: the token can't see the zone %s; give it Zone:DNS:Edit on that zone", cred.Zone)
	}
	return reply.Result[0].ID, nil
}

func (p cloudflare) checkZone(ctx context.Context, cred usecase.DNSCredential) error {
	_, err := p.zoneID(ctx, cred)
	return err
}

func (p cloudflare) records(ctx context.Context, cred usecase.DNSCredential, zone string, rec usecase.DNSRecord) ([]cfRecord, error) {
	var reply struct {
		Result []cfRecord `json:"result"`
	}
	q := url.Values{"type": {rec.Type}, "name": {rec.Name}, "per_page": {"100"}}
	u := p.c.cloudflare + "/zones/" + zone + "/dns_records?" + q.Encode()
	if err := p.c.call(ctx, http.MethodGet, u, cred.Token, nil, &reply, cfError); err != nil {
		return nil, err
	}
	return reply.Result, nil
}

func (p cloudflare) setRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	zone, err := p.zoneID(ctx, cred)
	if err != nil {
		return err
	}
	existing, err := p.records(ctx, cred, zone, rec)
	if err != nil {
		return err
	}
	body := cfRecord{Type: rec.Type, Name: rec.Name, Content: rec.Content, TTL: 1}
	if rec.Type == "A" || rec.Type == "AAAA" || rec.Type == "CNAME" {
		off := false
		body.Proxied = &off
	}
	base := p.c.cloudflare + "/zones/" + zone + "/dns_records"
	if len(existing) == 0 {
		return p.c.call(ctx, http.MethodPost, base, cred.Token, body, nil, cfError)
	}
	if err := p.c.call(ctx, http.MethodPut, base+"/"+existing[0].ID, cred.Token, body, nil, cfError); err != nil {
		return err
	}
	for _, extra := range existing[1:] {
		if err := p.c.call(ctx, http.MethodDelete, base+"/"+extra.ID, cred.Token, nil, nil, cfError); err != nil {
			return err
		}
	}
	return nil
}

func (p cloudflare) deleteRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	zone, err := p.zoneID(ctx, cred)
	if err != nil {
		return err
	}
	existing, err := p.records(ctx, cred, zone, rec)
	if err != nil {
		return err
	}
	base := p.c.cloudflare + "/zones/" + zone + "/dns_records"
	for _, r := range existing {
		if err := p.c.call(ctx, http.MethodDelete, base+"/"+r.ID, cred.Token, nil, nil, cfError); err != nil {
			return err
		}
	}
	return nil
}

func (p cloudflare) contents(ctx context.Context, cred usecase.DNSCredential, kind, name string) ([]string, error) {
	zone, err := p.zoneID(ctx, cred)
	if err != nil {
		return nil, err
	}
	recs, err := p.records(ctx, cred, zone, usecase.DNSRecord{Type: kind, Name: name})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Content)
	}
	return out, nil
}
