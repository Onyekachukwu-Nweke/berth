package letsencrypt

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// challtestsrv publishes challenge records through pebble-challtestsrv's
// management API, the DNS server Pebble validates against.
type challtestsrv struct {
	url     string
	present []string
	cleaned []string
}

func (c *challtestsrv) post(path string, body map[string]string) error {
	blob, _ := json.Marshal(body)
	resp, err := http.Post(c.url+path, "application/json", bytes.NewReader(blob))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	return nil
}

func (c *challtestsrv) Present(_ context.Context, name, value string) error {
	c.present = append(c.present, name)
	return c.post("/set-txt", map[string]string{"host": name + ".", "value": value})
}

func (c *challtestsrv) CleanUp(_ context.Context, name, _ string) error {
	c.cleaned = append(c.cleaned, name)
	return c.post("/clear-txt", map[string]string{"host": name + "."})
}

// TestIssue_AgainstPebble runs a real DNS-01 order for a wildcard against
// Pebble, Let's Encrypt's test CA. It needs Pebble and pebble-challtestsrv:
//
//	PEBBLE_URL=https://localhost:14000/dir CHALLTESTSRV_URL=http://localhost:8055 go test ./internal/letsencrypt
func TestIssue_AgainstPebble(t *testing.T) {
	directory, mgmt := os.Getenv("PEBBLE_URL"), os.Getenv("CHALLTESTSRV_URL")
	if directory == "" || mgmt == "" {
		t.Skip("PEBBLE_URL and CHALLTESTSRV_URL are not set")
	}
	issuer := NewIssuer()
	issuer.production = directory
	issuer.visible = func(context.Context, string, string) error { return nil }
	issuer.client = func(key crypto.Signer, dir string) *acme.Client {
		return &acme.Client{Key: key, DirectoryURL: dir, HTTPClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // Pebble serves its API with a throwaway CA
		}}}
	}
	dns := &challtestsrv{url: mgmt}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var log strings.Builder
	cert, err := issuer.Issue(ctx, usecase.CertRequest{Names: []string{"*.apps.example.com"}, Email: "ops@example.com", Challenger: dns}, &log)
	if err != nil {
		t.Fatalf("Issue: %v\n%s", err, log.String())
	}
	if cert.AccountKey == "" {
		t.Error("a new account key must come back to be kept")
	}
	block, _ := pem.Decode([]byte(cert.CertPEM))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != "*.apps.example.com" || !leaf.NotAfter.Equal(cert.NotAfter) {
		t.Errorf("certificate names %v, expiry %v", leaf.DNSNames, cert.NotAfter)
	}
	if _, err := tls.X509KeyPair([]byte(cert.CertPEM), []byte(cert.KeyPEM)); err != nil {
		t.Errorf("certificate and key don't match: %v", err)
	}
	if strings.Join(dns.present, ",") != "_acme-challenge.apps.example.com" || strings.Join(dns.cleaned, ",") != "_acme-challenge.apps.example.com" {
		t.Errorf("challenge records: published %v, withdrawn %v", dns.present, dns.cleaned)
	}

	// A second order with the kept account key reuses the account.
	again, err := issuer.Issue(ctx, usecase.CertRequest{Names: []string{"*.apps.example.com"}, AccountKey: cert.AccountKey, Challenger: dns}, io.Discard)
	if err != nil {
		t.Fatalf("second Issue: %v", err)
	}
	if again.AccountKey != cert.AccountKey {
		t.Error("the stored account key must be reused")
	}
}

func TestAccountKey(t *testing.T) {
	_, created, err := accountKey("")
	if err != nil || !strings.Contains(created, "PRIVATE KEY") {
		t.Fatalf("create: %q, %v", created, err)
	}
	if _, again, err := accountKey(created); err != nil || again != created {
		t.Errorf("reload: %v", err)
	}
	if _, _, err := accountKey("not pem"); err == nil {
		t.Error("garbage must be refused")
	}
}
