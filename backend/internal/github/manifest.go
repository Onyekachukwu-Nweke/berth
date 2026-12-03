package github

import (
	"context"
	"errors"
	"fmt"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
	gogithub "github.com/google/go-github/v88/github"
)

// ManifestConverter finishes GitHub's "register an App from a manifest" flow:
// it trades the one-time code GitHub redirects back with for the new App's
// credentials. The call needs no authentication; the code is the proof.
type ManifestConverter struct {
	baseURL string // tests point this at a fake server
}

var _ usecase.ManifestConverter = (*ManifestConverter)(nil)

// NewManifestConverter talks to api.github.com.
func NewManifestConverter() *ManifestConverter { return &ManifestConverter{} }

// Convert exchanges code (valid for an hour, once) for the App's credentials.
func (m *ManifestConverter) Convert(ctx context.Context, code string) (usecase.AppCredentials, error) {
	var opts []gogithub.ClientOptionsFunc
	if m.baseURL != "" {
		opts = append(opts, gogithub.WithEnterpriseURLs(m.baseURL, m.baseURL))
	}
	api, err := gogithub.NewClient(opts...)
	if err != nil {
		return usecase.AppCredentials{}, fmt.Errorf("build github client: %w", err)
	}
	cfg, _, err := api.Apps.CompleteAppManifest(ctx, code)
	if err != nil {
		return usecase.AppCredentials{}, fmt.Errorf("finish GitHub App registration: %w", err)
	}
	creds := usecase.AppCredentials{
		ID:           cfg.GetID(),
		Slug:         cfg.GetSlug(),
		ClientID:     cfg.GetClientID(),
		ClientSecret: cfg.GetClientSecret(),
		PrivateKey:   cfg.GetPEM(),
		Owner:        cfg.GetOwner().GetLogin(),
	}
	if creds.ID == 0 || creds.PrivateKey == "" || creds.ClientID == "" || creds.ClientSecret == "" {
		return usecase.AppCredentials{}, errors.New("GitHub returned the App without its credentials")
	}
	return creds, nil
}
