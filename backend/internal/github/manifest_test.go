package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The exchange POSTs to /app-manifests/{code}/conversions without auth and
// reads the App's credentials from GitHub's answer.
func TestManifestConverter_Convert(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotMethod = r.URL.Path, r.Header.Get("Authorization"), r.Method
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":42,"slug":"berth-acme","client_id":"Iv1.abc","client_secret":"shh","pem":"-----BEGIN RSA PRIVATE KEY-----","owner":{"login":"acme"}}`))
	}))
	defer srv.Close()

	creds, err := (&ManifestConverter{baseURL: srv.URL + "/"}).Convert(context.Background(), "code-123")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || !strings.HasSuffix(gotPath, "/app-manifests/code-123/conversions") || gotAuth != "" {
		t.Errorf("request = %s %s (auth %q)", gotMethod, gotPath, gotAuth)
	}
	if creds.ID != 42 || creds.Slug != "berth-acme" || creds.ClientID != "Iv1.abc" || creds.ClientSecret != "shh" || creds.Owner != "acme" || creds.PrivateKey == "" {
		t.Errorf("creds = %+v", creds)
	}
}

// An answer missing credentials is an error, not a half-configured App.
func TestManifestConverter_RejectsIncompleteAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":42,"slug":"berth-acme"}`))
	}))
	defer srv.Close()
	if _, err := (&ManifestConverter{baseURL: srv.URL + "/"}).Convert(context.Background(), "c"); err == nil {
		t.Fatal("want an error for an answer without credentials")
	}
}
