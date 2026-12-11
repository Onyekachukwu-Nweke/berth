// Package dns edits DNS records at the providers that host a zone: Cloudflare
// and DigitalOcean, through their REST APIs with a token an admin supplied.
// Berth uses it for a server's wildcard record and for the TXT records of the
// DNS-01 challenge that proves control of a domain to Let's Encrypt.
package dns

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// Client talks to every supported provider, picking one by the credential.
type Client struct {
	http         *http.Client
	cloudflare   string
	digitalOcean string
}

var (
	_ usecase.DNSProvider     = (*Client)(nil)
	_ usecase.DNSRecordReader = (*Client)(nil)
)

// NewClient returns a client for the providers' public APIs.
func NewClient() *Client {
	return &Client{
		http:         &http.Client{Timeout: 30 * time.Second},
		cloudflare:   "https://api.cloudflare.com/client/v4",
		digitalOcean: "https://api.digitalocean.com/v2",
	}
}

// provider is one DNS host's API.
type provider interface {
	checkZone(ctx context.Context, cred usecase.DNSCredential) error
	setRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error
	deleteRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error
	contents(ctx context.Context, cred usecase.DNSCredential, kind, name string) ([]string, error)
}

func (c *Client) provider(name string) (provider, error) {
	switch name {
	case usecase.DNSCloudflare:
		return cloudflare{c: c}, nil
	case usecase.DNSDigitalOcean:
		return digitalOcean{c: c}, nil
	}
	return nil, fmt.Errorf("unknown DNS provider %q", name)
}

// CheckZone confirms the token can read the zone.
func (c *Client) CheckZone(ctx context.Context, cred usecase.DNSCredential) error {
	p, err := c.provider(cred.Provider)
	if err != nil {
		return err
	}
	return p.checkZone(ctx, cred)
}

// SetRecord leaves exactly one record of rec's type and name, holding its
// content.
func (c *Client) SetRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	p, err := c.provider(cred.Provider)
	if err != nil {
		return err
	}
	return p.setRecord(ctx, cred, rec)
}

// DeleteRecord removes every record of rec's type and name.
func (c *Client) DeleteRecord(ctx context.Context, cred usecase.DNSCredential, rec usecase.DNSRecord) error {
	p, err := c.provider(cred.Provider)
	if err != nil {
		return err
	}
	return p.deleteRecord(ctx, cred, rec)
}

// Records returns the contents of the records of the given type and name.
func (c *Client) Records(ctx context.Context, cred usecase.DNSCredential, kind, name string) ([]string, error) {
	p, err := c.provider(cred.Provider)
	if err != nil {
		return nil, err
	}
	return p.contents(ctx, cred, kind, name)
}

// WaitVisible waits until the zone's own nameservers serve rec.
func (c *Client) WaitVisible(ctx context.Context, rec usecase.DNSRecord) error {
	return WaitVisible(ctx, rec)
}

// call sends one API request with the bearer token and decodes a JSON reply
// into out (when out is not nil). A reply outside 2xx becomes an error built
// by describe from the body, which never contains the token.
func (c *Client) call(ctx context.Context, method, url, token string, body, out any, describe func(status int, body []byte) error) error {
	var reader io.Reader
	if body != nil {
		blob, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(blob)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	blob, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return describe(resp.StatusCode, blob)
	}
	if out == nil || len(blob) == 0 {
		return nil
	}
	return json.Unmarshal(blob, out)
}
