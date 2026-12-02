package databricks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestAPITargetValidation(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"/api/2.0/serving-endpoints", "/api/2.0/serving-endpoints"},
		{"/api/2.0/serving-endpoints/", "/api/2.0/serving-endpoints"},
		{"/api/2.0/serving-endpoints/my-ep?limit=1", "/api/2.0/serving-endpoints/my-ep?limit=1"},
		{"/api/2.0/sql/statements/abc", "/api/2.0/sql/statements/abc"},
		{"/api/2.0/preview/scim/v2/Me", "/api/2.0/preview/scim/v2/Me"},
		{"/api/2.1/unity-catalog/metastores/m1/systemschemas", "/api/2.1/unity-catalog/metastores/m1/systemschemas"},
		{"https://evil.example/x", ""},
		{"//evil.example/api/x", ""},
		{"/api/../x", ""},
		{"/api/2.0/sql/warehouses/../x", ""},
		{"/api/2.0/serving-endpoints/%2e%2e/x", ""},
		{"/api/2.0/serving-endpoints/%252e%252e", ""},
		{"/api/2.0/serving-endpoints/./x", "/api/2.0/serving-endpoints/x"},
		{"/api/2.0/serving-endpoints/%252e%252e/x", ""},
		{"/api/2.0/serving-endpoints/a%5cb", ""},
		{"/api/2.0/serving-endpoints/a%3Fb", ""},
		{"/api/2.0/serving-endpoints/x y", ""},
		{"/api/2.0/serving-endpoints/x\ny", ""},
		{"/api/2.0/serving-endpoints?a=%41", ""},
		{"/api/2.0/serving-endpoints?a=b c", ""},
		{"/api/2.0/serving-endpoints-evil", ""},
		{"/api/2.0/serving-endpoints/a/config", ""},
		{"/api/2.0/workspace/list?path=/", ""},
		{"/api/2.0/preview/scim/v2/Users", ""},
		{"/other/api/x", ""},
	}
	for _, c := range cases {
		got, err := apiTarget(c.raw)
		if (err == nil) != (c.want != "") || got != c.want {
			t.Errorf("apiTarget(%q) = %q, %v; want %q", c.raw, got, err, c.want)
		}
	}
	if _, err := apiTarget("/api/2.0/workspace/list"); err == nil || !strings.Contains(err.Error(), "/api/2.0/sql/warehouses") {
		t.Errorf("refusal must list the allowed prefixes: %v", err)
	}
}

// apiServer is a TLS workspace answering h, with a profile "api-test" on it and httpx.Client trusting it.
func apiServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	seedOverlay(t, "")
	t.Setenv("DATABRICKS_TEST_API_TOKEN", "synthetic-api-token")
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	old := httpx.Client
	httpx.Client = srv.Client()
	t.Cleanup(func() { httpx.Client = old })
	if err := providers.SetProviderFields("api-test", map[string]any{"preset": "databricks", "host": srv.URL,
		"auth": map[string]any{"type": "key", "env": "DATABRICKS_TEST_API_TOKEN"}}); err != nil {
		t.Fatal(err)
	}
}

func runAPI(t *testing.T, path string) (int, string, string) {
	t.Helper()
	return hosttest.CaptureOutput(t, func() int { return Run([]string{"api", path, "--profile", "api-test"}) })
}

func TestAPIGetPrettyPrintsAndHidesToken(t *testing.T) {
	apiServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/2.0/serving-endpoints/x" || r.Header.Get("Authorization") != "Bearer synthetic-api-token" {
			t.Errorf("request = %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"a":1}`))
	})
	code, out, errs := runAPI(t, "/api/2.0/serving-endpoints/x")
	if code != 0 || out != "{\n  \"a\": 1\n}\n" || strings.Contains(out+errs, "synthetic-api-token") {
		t.Errorf("api = %d %q %q", code, out, errs)
	}
}

// apiFailure is one failing api call: the workspace handler (nil = count only), and what the call must report.
type apiFailure struct {
	name, path, profile, want string
	code                      int
	handler                   func(other string) http.HandlerFunc
	wantHits                  int32 // requests the workspace must see
	quiet                     bool  // stdout must stay empty
}

// Each failure exits non-zero; refusals send no request and a redirect never reaches the next host.
func TestAPIVerbFailures(t *testing.T) {
	for _, c := range []apiFailure{
		{"non-2xx names the status", "/api/2.0/serving-endpoints/x", "api-test", "HTTP 404: no such thing", 1,
			func(string) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no such thing", http.StatusNotFound) }
			}, 1, true},
		{"non-Databricks profile", "/api/2.0/serving-endpoints", "other-key", "not a Databricks profile", 2, nil, 0, true},
		{"bad path before any request", "//evil.example/api/x", "api-test", "path must be plain", 2, nil, 0, false},
		{"redirect not followed", "/api/2.0/serving-endpoints/x", "api-test", "HTTP 302", 1,
			func(other string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other+"/x", http.StatusFound) }
			}, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) { checkAPIFailure(t, c) })
	}
}

// apiWorkspaces serves c's workspace on apiServer and a second host the workspace may redirect to; both count hits.
func apiWorkspaces(t *testing.T, c apiFailure) (hits, second *atomic.Int32) {
	t.Helper()
	hits, second = new(atomic.Int32), new(atomic.Int32)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization reached a second host")
		}
	}))
	t.Cleanup(other.Close)
	inner := func(http.ResponseWriter, *http.Request) {}
	if c.handler != nil {
		inner = c.handler(other.URL)
	}
	apiServer(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1); inner(w, r) })
	return hits, second
}

func checkAPIFailure(t *testing.T, c apiFailure) {
	t.Helper()
	hits, second := apiWorkspaces(t, c)
	if err := providers.SetProviderFields("other-key", map[string]any{"protocol": "openai", "base_url": "https://other.invalid/v1",
		"auth": map[string]any{"type": "key", "env": "DATABRICKS_TEST_API_TOKEN"}}); err != nil {
		t.Fatal(err)
	}
	code, out, errs := hosttest.CaptureOutput(t, func() int { return Run([]string{"api", c.path, "--profile", c.profile}) })
	if code != c.code || (c.quiet && out != "") || !strings.Contains(errs, c.want) || second.Load() != 0 || hits.Load() != c.wantHits {
		t.Errorf("api = %d %q %q hits %d second host %d", code, out, errs, hits.Load(), second.Load())
	}
	if c.profile == "other-key" && !strings.Contains(errs, "api-test") {
		t.Errorf("refusal must name the Databricks profiles: %q", errs)
	}
}
