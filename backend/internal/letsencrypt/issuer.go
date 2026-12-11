// Package letsencrypt obtains certificates from Let's Encrypt over the DNS-01
// challenge, inside Berth: the challenge's TXT records are written through the
// request's DNSChallenger, so the DNS token that writes them never leaves
// Berth. It is the only way to get a wildcard certificate.
package letsencrypt

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/Onyekachukwu-Nweke/berth/internal/dns"
	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// Let's Encrypt's ACME directories.
const (
	ProductionURL = "https://acme-v02.api.letsencrypt.org/directory"
	StagingURL    = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

// Issuer requests certificates from Let's Encrypt.
type Issuer struct {
	production string
	staging    string
	// visible waits until the TXT record is served by the zone's own
	// nameservers, so Let's Encrypt doesn't look before it is there.
	visible func(ctx context.Context, name, value string) error
	// client is the ACME client for a directory, overridable in tests.
	client func(key crypto.Signer, directory string) *acme.Client
}

var _ usecase.CertIssuer = (*Issuer)(nil)

// NewIssuer returns an issuer for Let's Encrypt's production and staging CAs.
func NewIssuer() *Issuer {
	return &Issuer{
		production: ProductionURL,
		staging:    StagingURL,
		visible: func(ctx context.Context, name, value string) error {
			return dns.WaitVisible(ctx, usecase.DNSRecord{Type: "TXT", Name: name, Content: value})
		},
		client: func(key crypto.Signer, directory string) *acme.Client {
			return &acme.Client{Key: key, DirectoryURL: directory, UserAgent: "berth"}
		},
	}
}

// Issue obtains one certificate for req.Names, streaming progress to out. Each
// name's control is proved with a TXT record, which is withdrawn afterwards
// whether or not the order succeeded.
func (i *Issuer) Issue(ctx context.Context, req usecase.CertRequest, out io.Writer) (usecase.IssuedCert, error) {
	if len(req.Names) == 0 {
		return usecase.IssuedCert{}, errors.New("no names to certify")
	}
	accountKey, accountPEM, err := accountKey(req.AccountKey)
	if err != nil {
		return usecase.IssuedCert{}, err
	}
	directory := i.production
	if req.Staging {
		directory = i.staging
	}
	client := i.client(accountKey, directory)

	account := &acme.Account{}
	if req.Email != "" {
		account.Contact = []string{"mailto:" + req.Email}
	}
	if _, err := client.Register(ctx, account, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return usecase.IssuedCert{}, fmt.Errorf("register with Let's Encrypt: %w", err)
	}

	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(req.Names...))
	if err != nil {
		return usecase.IssuedCert{}, fmt.Errorf("start the order: %w", err)
	}
	// Only the response that created the order names its URL; later order
	// replies may not, so it is kept here.
	orderURL := order.URI

	// Withdraw every challenge record at the end, on a context of its own so
	// a cancelled request still cleans up.
	type published struct{ name, value string }
	var records []published
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, r := range records {
			if err := req.Challenger.CleanUp(cleanup, r.name, r.value); err != nil {
				say(out, "note: could not remove the challenge record %s: %v", r.name, err)
			}
		}
	}()

	for _, u := range order.AuthzURLs {
		authz, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return usecase.IssuedCert{}, fmt.Errorf("read the authorization: %w", err)
		}
		if authz.Status == acme.StatusValid {
			continue
		}
		idx := slices.IndexFunc(authz.Challenges, func(c *acme.Challenge) bool { return c.Type == "dns-01" })
		if idx < 0 {
			return usecase.IssuedCert{}, fmt.Errorf("no DNS challenge offered for %s", authz.Identifier.Value)
		}
		chal := authz.Challenges[idx]
		value, err := client.DNS01ChallengeRecord(chal.Token)
		if err != nil {
			return usecase.IssuedCert{}, err
		}
		// A wildcard's identifier is the name under it: "*.a.b" proves "a.b".
		name := "_acme-challenge." + strings.TrimPrefix(authz.Identifier.Value, "*.")

		say(out, "publishing the challenge record %s", name)
		if err := req.Challenger.Present(ctx, name, value); err != nil {
			return usecase.IssuedCert{}, fmt.Errorf("publish the challenge record: %w", err)
		}
		records = append(records, published{name, value})

		say(out, "waiting for %s to be served by the domain's nameservers", name)
		if err := i.visible(ctx, name, value); err != nil {
			// Let's Encrypt may still see it; its own answer is the one that counts.
			say(out, "note: %v; asking Let's Encrypt to check anyway", err)
		}
		if _, err := client.Accept(ctx, chal); err != nil {
			return usecase.IssuedCert{}, fmt.Errorf("accept the challenge: %w", err)
		}
		if _, err := client.WaitAuthorization(ctx, authz.URI); err != nil {
			return usecase.IssuedCert{}, fmt.Errorf("verify %s: %w", authz.Identifier.Value, err)
		}
		say(out, "verified %s", authz.Identifier.Value)
	}

	order, err = client.WaitOrder(ctx, orderURL)
	if err != nil {
		return usecase.IssuedCert{}, fmt.Errorf("wait for the order: %w", err)
	}
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return usecase.IssuedCert{}, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: req.Names}, certKey)
	if err != nil {
		return usecase.IssuedCert{}, fmt.Errorf("create the signing request: %w", err)
	}
	chain, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		// A CA that finalizes in the background without naming the order in
		// its reply leaves the client nothing to poll; poll the order itself.
		done, werr := client.WaitOrder(ctx, orderURL)
		if werr != nil || done.Status != acme.StatusValid || done.CertURL == "" {
			return usecase.IssuedCert{}, fmt.Errorf("finalize the order: %w", err)
		}
		if chain, err = client.FetchCert(ctx, done.CertURL, true); err != nil {
			return usecase.IssuedCert{}, fmt.Errorf("download the certificate: %w", err)
		}
	}
	if len(chain) == 0 {
		return usecase.IssuedCert{}, errors.New("no certificate returned")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return usecase.IssuedCert{}, fmt.Errorf("read the certificate: %w", err)
	}

	var certPEM strings.Builder
	for _, der := range chain {
		_ = pem.Encode(&certPEM, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(certKey)
	if err != nil {
		return usecase.IssuedCert{}, err
	}
	return usecase.IssuedCert{
		CertPEM:    certPEM.String(),
		KeyPEM:     string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		NotAfter:   leaf.NotAfter,
		AccountKey: accountPEM,
	}, nil
}

// say writes one progress line to out. A lost progress line is not a failure.
func say(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, "==> "+format+"\n", args...)
}

// accountKey reads the account key, or creates one when there is none yet.
func accountKey(existing string) (crypto.Signer, string, error) {
	if strings.TrimSpace(existing) != "" {
		block, _ := pem.Decode([]byte(existing))
		if block == nil {
			return nil, "", errors.New("the stored Let's Encrypt account key is not PEM")
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, "", fmt.Errorf("read the Let's Encrypt account key: %w", err)
		}
		signer, ok := key.(crypto.Signer)
		if !ok {
			return nil, "", errors.New("the stored Let's Encrypt account key can't sign")
		}
		return signer, existing, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, "", err
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}
