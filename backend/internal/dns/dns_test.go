package dns

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// fakeAPI records each request as "METHOD path?query body" and answers from a
// handler, so a test asserts exactly what was sent.
type fakeAPI struct {
	mu       sync.Mutex
	requests []string
	answer   func(r *http.Request) (int, string)
}

func (f *fakeAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s %s without the bearer token", r.Method, r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		line := r.Method + " " + r.URL.Path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if len(body) > 0 {
			line += " " + string(body)
		}
		f.mu.Lock()
		f.requests = append(f.requests, line)
		f.mu.Unlock()
		status, reply := f.answer(r)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func cloudflareClient(t *testing.T, answer func(r *http.Request) (int, string)) (*Client, *fakeAPI) {
	api := &fakeAPI{answer: answer}
	c := NewClient()
	c.cloudflare = api.serve(t).URL
	return c, api
}

func digitalOceanClient(t *testing.T, answer func(r *http.Request) (int, string)) (*Client, *fakeAPI) {
	api := &fakeAPI{answer: answer}
	c := NewClient()
	c.digitalOcean = api.serve(t).URL
	return c, api
}

var (
	cf = usecase.DNSCredential{Provider: usecase.DNSCloudflare, Zone: "example.com", Token: "tok"}
	do = usecase.DNSCredential{Provider: usecase.DNSDigitalOcean, Zone: "example.com", Token: "tok"}
	a  = usecase.DNSRecord{Type: "A", Name: "*.apps.example.com", Content: "1.2.3.4"}
)

// cfZone answers the zone lookup and lists existing for the record query.
func cfZone(existing ...string) func(r *http.Request) (int, string) {
	return func(r *http.Request) (int, string) {
		switch {
		case r.URL.Path == "/zones":
			return 200, `{"success":true,"result":[{"id":"z1"}]}`
		case r.Method == http.MethodGet:
			recs := make([]string, 0, len(existing))
			for _, id := range existing {
				recs = append(recs, fmt.Sprintf(`{"id":%q}`, id))
			}
			return 200, `{"success":true,"result":[` + strings.Join(recs, ",") + `]}`
		}
		return 200, `{"success":true}`
	}
}

func TestCloudflare_SetCreatesAnUnproxiedRecord(t *testing.T) {
	c, api := cloudflareClient(t, cfZone())
	if err := c.SetRecord(context.Background(), cf, a); err != nil {
		t.Fatalf("SetRecord: %v", err)
	}
	want := []string{
		"GET /zones?name=example.com",
		"GET /zones/z1/dns_records?name=%2A.apps.example.com&per_page=100&type=A",
		`POST /zones/z1/dns_records {"type":"A","name":"*.apps.example.com","content":"1.2.3.4","ttl":1,"proxied":false}`,
	}
	if !slices.Equal(api.requests, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(api.requests, "\n"), strings.Join(want, "\n"))
	}
}

func TestCloudflare_SetReplacesExistingRecords(t *testing.T) {
	c, api := cloudflareClient(t, cfZone("r1", "r2"))
	txt := usecase.DNSRecord{Type: "TXT", Name: "_acme-challenge.apps.example.com", Content: "proof"}
	if err := c.SetRecord(context.Background(), cf, txt); err != nil {
		t.Fatalf("SetRecord: %v", err)
	}
	got := api.requests[2:]
	want := []string{
		`PUT /zones/z1/dns_records/r1 {"type":"TXT","name":"_acme-challenge.apps.example.com","content":"proof","ttl":1}`,
		"DELETE /zones/z1/dns_records/r2",
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCloudflare_DeleteRemovesEveryMatch(t *testing.T) {
	c, api := cloudflareClient(t, cfZone("r1", "r2"))
	if err := c.DeleteRecord(context.Background(), cf, a); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	if got := api.requests[2:]; !slices.Equal(got, []string{"DELETE /zones/z1/dns_records/r1", "DELETE /zones/z1/dns_records/r2"}) {
		t.Errorf("requests: %q", got)
	}
}

func TestCloudflare_Errors(t *testing.T) {
	c, _ := cloudflareClient(t, func(*http.Request) (int, string) {
		return 403, `{"success":false,"errors":[{"code":9109,"message":"Invalid access token"}]}`
	})
	err := c.CheckZone(context.Background(), cf)
	if err == nil || err.Error() != "cloudflare: Invalid access token (9109)" {
		t.Errorf("err = %v", err)
	}

	c, _ = cloudflareClient(t, func(*http.Request) (int, string) { return 200, `{"success":true,"result":[]}` })
	if err := c.CheckZone(context.Background(), cf); err == nil || !strings.Contains(err.Error(), "can't see the zone example.com") {
		t.Errorf("zone not visible: %v", err)
	}
}

// doRecords answers DigitalOcean's record list with the given ids.
func doRecords(ids ...int) func(r *http.Request) (int, string) {
	return func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records") {
			recs := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				recs = append(recs, map[string]any{"id": id})
			}
			blob, _ := json.Marshal(map[string]any{"domain_records": recs})
			return 200, string(blob)
		}
		if r.Method == http.MethodDelete {
			return 204, ""
		}
		return 200, `{}`
	}
}

func TestDigitalOcean_SetWritesARelativeName(t *testing.T) {
	c, api := digitalOceanClient(t, doRecords())
	if err := c.SetRecord(context.Background(), do, a); err != nil {
		t.Fatalf("SetRecord: %v", err)
	}
	want := []string{
		"GET /domains/example.com/records?name=%2A.apps.example.com&per_page=200&type=A",
		`POST /domains/example.com/records {"type":"A","name":"*.apps","data":"1.2.3.4","ttl":60}`,
	}
	if !slices.Equal(api.requests, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(api.requests, "\n"), strings.Join(want, "\n"))
	}
}

func TestDigitalOcean_SetReplacesAndDeleteRemoves(t *testing.T) {
	c, api := digitalOceanClient(t, doRecords(7, 8))
	apex := usecase.DNSRecord{Type: "A", Name: "example.com", Content: "1.2.3.4"}
	if err := c.SetRecord(context.Background(), do, apex); err != nil {
		t.Fatalf("SetRecord: %v", err)
	}
	if err := c.DeleteRecord(context.Background(), do, apex); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	want := []string{
		"GET /domains/example.com/records?name=example.com&per_page=200&type=A",
		`PUT /domains/example.com/records/7 {"type":"A","name":"@","data":"1.2.3.4","ttl":60}`,
		"DELETE /domains/example.com/records/8",
		"GET /domains/example.com/records?name=example.com&per_page=200&type=A",
		"DELETE /domains/example.com/records/7",
		"DELETE /domains/example.com/records/8",
	}
	if !slices.Equal(api.requests, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(api.requests, "\n"), strings.Join(want, "\n"))
	}
}

func TestDigitalOcean_Errors(t *testing.T) {
	c, _ := digitalOceanClient(t, func(*http.Request) (int, string) { return 404, `{"id":"not_found","message":"x"}` })
	if err := c.CheckZone(context.Background(), do); err == nil || !strings.Contains(err.Error(), "example.com is not a domain on this account") {
		t.Errorf("missing domain: %v", err)
	}
	c, _ = digitalOceanClient(t, func(*http.Request) (int, string) {
		return 401, `{"id":"unauthorized","message":"Unable to authenticate you"}`
	})
	if err := c.CheckZone(context.Background(), do); err == nil || err.Error() != "digitalocean: Unable to authenticate you (unauthorized)" {
		t.Errorf("bad token: %v", err)
	}
}

func TestUnknownProvider(t *testing.T) {
	err := NewClient().CheckZone(context.Background(), usecase.DNSCredential{Provider: "route53"})
	if err == nil || !strings.Contains(err.Error(), "unknown DNS provider") {
		t.Errorf("err = %v", err)
	}
}

func TestRecordsReadsContents(t *testing.T) {
	c, _ := cloudflareClient(t, func(r *http.Request) (int, string) {
		if r.URL.Path == "/zones" {
			return 200, `{"success":true,"result":[{"id":"z1"}]}`
		}
		return 200, `{"success":true,"result":[{"id":"r1","content":"9.9.9.9"}]}`
	})
	if got, err := c.Records(context.Background(), cf, "A", "shop.example.com"); err != nil || !slices.Equal(got, []string{"9.9.9.9"}) {
		t.Errorf("cloudflare: %v, %v", got, err)
	}

	c, _ = digitalOceanClient(t, func(*http.Request) (int, string) {
		return 200, `{"domain_records":[{"id":1,"data":"@"},{"id":2,"data":"host.example.net."}]}`
	})
	if got, err := c.Records(context.Background(), do, "CNAME", "www.example.com"); err != nil || !slices.Equal(got, []string{"example.com", "host.example.net"}) {
		t.Errorf("digitalocean: %v, %v", got, err)
	}
}

func TestProbeName(t *testing.T) {
	if got := probeName("app.example.com"); got != "app.example.com" {
		t.Errorf("plain name changed to %s", got)
	}
	a, b := probeName("*.c.example.com"), probeName("*.c.example.com")
	if !strings.HasPrefix(a, "berth-probe-") || !strings.HasSuffix(a, ".c.example.com") || strings.Count(a, ".") != 3 || a == b {
		t.Errorf("probe names %s, %s", a, b)
	}
}
