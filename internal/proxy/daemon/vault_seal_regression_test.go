//go:build regression

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const sealFixture = "opaque-fixture-alpha-12345"

// countingVault counts list calls so a test can see a Reload happen.
type countingVault struct {
	*fakeVault
	lists atomic.Int64
}

func (c *countingVault) ListSecrets() ([]string, error) {
	c.lists.Add(1)
	return c.fakeVault.ListSecrets()
}

// fakeVaultAuth stores the sealed or logged-in literal in the vault and records the calls.
type fakeVaultAuth struct {
	vault  *countingVault
	seals  atomic.Int64
	logins atomic.Int64
}

func (f *fakeVaultAuth) Seal(_ context.Context, req SealRequest) error {
	f.seals.Add(1)
	f.vault.set(req.Name, req.Value, nil)
	return nil
}

func (f *fakeVaultAuth) Login(_ context.Context, req LoginRequest) (LoginReply, error) {
	f.logins.Add(1)
	f.vault.set("login-"+req.Provider, sealFixture, nil)
	return LoginReply{OK: true, Status: "logged_in", Provider: req.Provider, Profile: req.Profile}, nil
}

func startVaultAuth(t *testing.T, withHandler bool) (*http.Client, *fakeVaultAuth, *countingVault) {
	t.Helper()
	vault := &countingVault{fakeVault: &fakeVault{secrets: map[string]string{}}}
	path := filepath.Join(t.TempDir(), "mask.sock")
	srv, err := NewMaskServer(path, vault)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeVaultAuth{vault: vault}
	if withHandler {
		srv.SetVaultAuth(h)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	return client, h, vault
}

func postRaw(t *testing.T, c *http.Client, endpoint, method string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://mask"+endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

func maskText(t *testing.T, c *http.Client, text string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	code, out := postRaw(t, c, "/mask", http.MethodPost, body)
	if code != http.StatusOK {
		t.Fatalf("/mask = %d %s", code, out)
	}
	var reply struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.Text
}

func TestVaultSealRegression(t *testing.T) {
	c, h, vault := startVaultAuth(t, true)
	probe := "value " + sealFixture + " end"
	if got := maskText(t, c, probe); got != probe {
		t.Fatalf("pre-seal mask = %q; want unchanged", got)
	}
	before := vault.lists.Load()
	body, _ := json.Marshal(SealRequest{Name: "fixture", Value: sealFixture})
	code, out := postRaw(t, c, "/vault/seal", http.MethodPost, body)
	if code != http.StatusOK || h.seals.Load() != 1 {
		t.Fatalf("/vault/seal = %d %s, seals=%d", code, out, h.seals.Load())
	}
	if strings.Contains(out, sealFixture) {
		t.Fatalf("seal reply carries the secret: %s", out)
	}
	if vault.lists.Load() <= before {
		t.Fatal("seal did not trigger a Reload")
	}
	if got := maskText(t, c, probe); strings.Contains(got, sealFixture) {
		t.Fatalf("post-seal mask = %q; want the literal scrubbed", got)
	}
}

func TestAuthLoginRegression(t *testing.T) {
	c, h, vault := startVaultAuth(t, true)
	before := vault.lists.Load()
	body, _ := json.Marshal(LoginRequest{Provider: "anthropic", Profile: "main"})
	code, out := postRaw(t, c, "/auth/login", http.MethodPost, body)
	if code != http.StatusOK || h.logins.Load() != 1 {
		t.Fatalf("/auth/login = %d %s, logins=%d", code, out, h.logins.Load())
	}
	var reply LoginReply
	if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Status != "logged_in" || !reply.OK {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	if strings.Contains(out, sealFixture) {
		t.Fatalf("login reply carries token text: %s", out)
	}
	if vault.lists.Load() <= before {
		t.Fatal("login did not trigger a Reload")
	}
	if got := maskText(t, c, sealFixture); strings.Contains(got, sealFixture) {
		t.Fatalf("post-login mask = %q; want the literal scrubbed", got)
	}
}

func TestDenyRegression(t *testing.T) {
	c, h, _ := startVaultAuth(t, true)
	for _, endpoint := range []string{"/vault/seal", "/auth/login"} {
		if code, out := postRaw(t, c, endpoint, http.MethodPost, []byte("{\"name\":")); code != http.StatusBadRequest {
			t.Errorf("%s malformed = %d %s; want 400", endpoint, code, out)
		}
		big := []byte(`{"name":"x","provider":"x","value":"` + strings.Repeat("a", maxVaultBody) + `"}`)
		if code, _ := postRaw(t, c, endpoint, http.MethodPost, big); code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s oversized = %d; want 413", endpoint, code)
		}
		if code, _ := postRaw(t, c, endpoint, http.MethodGet, nil); code != http.StatusNotFound {
			t.Errorf("%s GET = %d; want 404", endpoint, code)
		}
	}
	if h.seals.Load()+h.logins.Load() != 0 {
		t.Fatal("a rejected request reached the handler")
	}
	bare, _, _ := startVaultAuth(t, false)
	for _, endpoint := range []string{"/vault/seal", "/auth/login"} {
		if code, _ := postRaw(t, bare, endpoint, http.MethodPost, []byte("{}")); code != http.StatusNotImplemented {
			t.Errorf("%s without handler = %d; want 501", endpoint, code)
		}
	}
}
