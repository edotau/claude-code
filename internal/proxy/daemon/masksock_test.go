package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/ladder"
)

const (
	plainSecret   = "opaque-plain-fixture-778899"
	accessToken   = "opaque-access-fixture-112233"
	refreshToken  = "opaque-refresh-fixture-445566"
	rotatedAccess = "opaque-rotated-fixture-990011"
)

// fakeVault is a test-owned SecretSource; the mask server reads it from its handler goroutine.
type fakeVault struct {
	mu      sync.Mutex
	secrets map[string]string
	err     error
}

func (v *fakeVault) ListSecrets() ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Sorted(maps.Keys(v.secrets)), v.err
}

func (v *fakeVault) GetSecret(_ context.Context, name string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.secrets[name], v.err
}

func (v *fakeVault) set(name, value string, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.secrets[name], v.err = value, err
}

// envelope is the sealed OAuth JSON a vault holds; only its access and refresh strings may ever appear in output.
func envelope(t *testing.T, access string) string {
	t.Helper()
	raw, err := json.Marshal(auth.SealedOAuth{Access: access, Refresh: refreshToken, Sealed: 1700000000, Exp: 1700003600})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// serveMask starts a mask server on a socket under t.TempDir and stops it when the test ends.
func serveMask(t *testing.T, vault SecretSource) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mask.sock")
	srv, err := NewMaskServer(path, vault)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve() }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return path
}

// admitsPeers states each system's expectation: a 0600 socket where peer uids exist, an error for every peer elsewhere.
func admitsPeers(t *testing.T, client *redact.MaskClient, path string) bool {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		if got, err := client.Mask(context.Background(), plainSecret); err == nil || got.Text != plainSecret {
			t.Fatalf("Mask = %+v, %v on a system without peer uids; want an error and the caller's own text", got, err)
		}
		return false
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, %v; want a 0600 socket", info, err)
	}
	return true
}

func TestMaskSocket(t *testing.T) {
	vault := &fakeVault{secrets: map[string]string{"PLAIN_FIXTURE": plainSecret, "OAUTH_FIXTURE": envelope(t, accessToken)}}
	path := serveMask(t, vault)
	client := redact.NewMaskClient(path, 5*time.Second)
	ctx := context.Background()
	if !admitsPeers(t, client, path) {
		return
	}
	// Steps run in order against one server: each Mask reloads the vault, so the edits take effect on demand.
	steps := []struct {
		name   string
		edit   func()
		text   string
		want   string
		masked int
	}{
		{name: "clean text is unchanged", text: "build finished in 3 ms on devhost", want: "build finished in 3 ms on devhost"},
		{name: "plain secret, same-uid peer", text: "token=" + plainSecret + " ok", want: "token=[REDACTED] ok", masked: 1},
		{name: "access token from the envelope", text: "access=" + accessToken, want: "access=[REDACTED]", masked: 1},
		{name: "refresh and access tokens together", text: refreshToken + " then " + accessToken,
			want: "[REDACTED] then [REDACTED]", masked: 2},
		{name: "whole envelope counts once", text: envelope(t, accessToken), want: "[REDACTED]", masked: 1},
		{name: "rotation masks the new token and still the old one",
			edit: func() { vault.set("OAUTH_FIXTURE", envelope(t, rotatedAccess), nil) },
			text: "old " + accessToken + " new " + rotatedAccess, want: "old [REDACTED] new [REDACTED]", masked: 2},
		{name: "unreadable vault never returns the text",
			edit: func() { vault.set("PLAIN_FIXTURE", plainSecret, errors.New("vault locked")) },
			text: "build finished in 3 ms on devhost", want: "[REDACTED]", masked: 1},
	}
	for _, step := range steps {
		if step.edit != nil {
			step.edit()
		}
		got, err := client.Mask(ctx, step.text)
		if err != nil || got.Text != step.want || got.Masked != step.masked {
			t.Fatalf("%s: Mask = %+v, %v; want %q with %d masked", step.name, got, err, step.want, step.masked)
		}
	}
}

func TestMaskSocketRefusesBadPaths(t *testing.T) {
	if _, err := NewMaskServer("", nil); err == nil {
		t.Fatal("empty socket path was accepted")
	}
	path := filepath.Join(t.TempDir(), "mask.sock")
	if err := os.WriteFile(path, []byte("owner data"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewMaskServer(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(context.Background()); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("Listen over a regular file = %v, want a refusal", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "owner data" {
		t.Fatalf("regular file at the socket path = %q, %v; want it untouched", data, err)
	}
}

func TestSplitDispatch(t *testing.T) {
	tests := []struct {
		path     string
		dispatch ids.DispatchID
		rest     string
		wire     route.Wire // empty: the remaining path is not a wire endpoint
	}{
		{"/v1/messages", "", "/v1/messages", route.WireAnthropic},
		{"/p/prod/messages", "", "/messages", route.WireAnthropic},
		{"/d/tag-7/v1/messages", "tag-7", "/v1/messages", route.WireAnthropic},
		{"/p/alpha/d/tag-7/v1/chat/completions", "tag-7", "/v1/chat/completions", route.WireOpenAI},
		{"/p/prod/chat/completions", "", "/chat/completions", route.WireOpenAI},
		{"/p/alpha/v1/responses", "", "/v1/responses", route.WireResponses},
		{"/p/prod/responses", "", "/responses", route.WireResponses},
		{"/p/prod/responses/responses", "", "/responses/responses", ""},
		{"/p/alpha/d/tag-7/v1beta/models/fixture-gemini:streamGenerateContent", "tag-7",
			"/v1beta/models/fixture-gemini:streamGenerateContent", route.WireGemini},
		{"/p/prod/v1/models/fixture-gemini:generateContent", "",
			"/v1/models/fixture-gemini:generateContent", route.WireGemini},
		{"/p/prod/models/fixture-gemini:streamGenerateContent", "",
			"/models/fixture-gemini:streamGenerateContent", route.WireGemini},
		{"/p/prod/v1beta/models/a/b:generateContent", "", "/v1beta/models/a/b:generateContent", ""},
		{"/d/tag-7/p/alpha/v1/messages", "tag-7", "/p/alpha/v1/messages", ""},
		{"/p/alpha/p/beta/v1/messages", "", "/p/beta/v1/messages", ""},
		{"/d//v1/messages", "", "/d//v1/messages", ""},
		{"/p//d/tag-7/v1/messages", "", "/p//d/tag-7/v1/messages", ""},
		{"/d/tag-7", "", "/d/tag-7", ""},
		{"/p/alpha", "", "/p/alpha", ""},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			_, dispatch, _, rest := splitPathTags(tc.path)
			if dispatch != tc.dispatch || rest != tc.rest {
				t.Fatalf("splitPathTags = %q, %q; want %q, %q", dispatch, rest, tc.dispatch, tc.rest)
			}
			if wire, _, _, ok := wireOf(rest); wire != tc.wire || ok != (tc.wire != "") {
				t.Fatalf("wireOf(%q) = %q, %v; want %q", rest, wire, ok, tc.wire)
			}
		})
	}
}

type routeCapturePlanner struct{ last PlanInput }

func (p *routeCapturePlanner) Plan(_ context.Context, in PlanInput) (route.RoutePlan, error) {
	p.last = in
	return route.RoutePlan{}, nil
}

type okWalker struct{}

func (okWalker) Serve(_ context.Context, _ ladder.Call, rw http.ResponseWriter) ladder.Result {
	rw.WriteHeader(http.StatusOK)
	return ladder.Result{}
}

type okSessions struct{}

func (okSessions) Validate(string) (auth.SessionClaims, error) { return auth.SessionClaims{}, nil }

func (okSessions) Count() int { return 1 }

func TestHandlerAcceptsCanonicalWirePaths(t *testing.T) {
	planner := &routeCapturePlanner{}
	srv, err := New(Config{Walker: okWalker{}, Planner: planner, Sessions: okSessions{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.status.Store(servers.ServerUp)
	h := srv.Handler()
	cases := []struct {
		path    string
		want    int
		profile route.ProfileID
		wire    route.Wire
	}{
		{"/p/prod/v1/responses", http.StatusOK, "prod", route.WireResponses},
		{"/p/prod/responses", http.StatusOK, "prod", route.WireResponses},
		{"/p/prod/v1/chat/completions", http.StatusOK, "prod", route.WireOpenAI},
		{"/p/prod/chat/completions", http.StatusOK, "prod", route.WireOpenAI},
		{"/p/prod/v1/messages", http.StatusOK, "prod", route.WireAnthropic},
		{"/p/prod/messages", http.StatusOK, "prod", route.WireAnthropic},
		{"/p/prod/v1beta/models/gemini-4-argon:streamGenerateContent", http.StatusOK, "prod", route.WireGemini},
		{"/p/prod/v1/models/gemini-4-argon:generateContent", http.StatusOK, "prod", route.WireGemini},
		{"/p/prod/models/gemini-4-argon:streamGenerateContent", http.StatusOK, "prod", route.WireGemini},
		{"/p/prod/responses/responses", http.StatusNotFound, "", ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18765"+tc.path, strings.NewReader(`{"model":"m"}`))
		req.Header.Set("Authorization", "Bearer cct_fixture")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("POST %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
		if tc.want == http.StatusOK && (planner.last.Profile != tc.profile || planner.last.Wire != tc.wire) {
			t.Fatalf("POST %s planned (%q, %q), want (%q, %q)", tc.path, planner.last.Profile, planner.last.Wire, tc.profile, tc.wire)
		}
	}
}

type captureWalker struct{ last ladder.Call }

func (w *captureWalker) Serve(_ context.Context, call ladder.Call, rw http.ResponseWriter) ladder.Result {
	w.last = call
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte(`{}`))
	return ladder.Result{}
}

type staticSessions struct{ claims auth.SessionClaims }

func (s staticSessions) Validate(string) (auth.SessionClaims, error) { return s.claims, nil }

func (staticSessions) Count() int { return 1 }

type staticLeases struct{ list []servers.Lease }

func (staticLeases) Lease(context.Context, servers.LeaseRequest) (servers.LeaseGrant, error) {
	return servers.LeaseGrant{}, errors.New("unused")
}

func (staticLeases) Release(context.Context, string, bool) error { return nil }

func (l staticLeases) Leases(context.Context) ([]servers.Lease, error) { return l.list, nil }

func TestHandlerWarmSlotAndLeafAgentAttribution(t *testing.T) {
	walker := &captureWalker{}
	leases := staticLeases{list: []servers.Lease{{
		Slot: "slot-a", Dispatch: "20261208T230000.000-opencode", Try: 2, AgentType: "middle",
	}}}
	srv, err := New(Config{
		Walker: walker, Planner: &routeCapturePlanner{},
		Sessions: staticSessions{claims: auth.SessionClaims{Agent: route.AgentOpencode}}, Leases: leases,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.status.Store(servers.ServerUp)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18765/s/slot-a/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5"}`))
	req.Header.Set("Authorization", "Bearer cct_test")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || walker.last.Dispatch != "20261208T230000.000-opencode" || walker.last.Try != 2 ||
		walker.last.Agent != route.AgentOpencode || walker.last.AgentType != "middle" {
		t.Fatalf("slot call = (%d, %+v)", rec.Code, walker.last)
	}
	leafWalker := &captureWalker{}
	leafSrv, err := New(Config{
		Walker: leafWalker, Planner: &routeCapturePlanner{},
		Sessions: staticSessions{claims: auth.SessionClaims{Agent: route.AgentClaude}},
	})
	if err != nil {
		t.Fatalf("New leaf: %v", err)
	}
	leafSrv.status.Store(servers.ServerUp)
	lreq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18765/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	lreq.Header.Set("Authorization", "Bearer cct_test")
	lreq.Header.Set(servers.HeaderDispatch, "20261208T230001.000-leaf")
	lreq.Header.Set(servers.HeaderTry, "1")
	lreq.Header.Set(servers.HeaderAgentType, "claude")
	lrec := httptest.NewRecorder()
	leafSrv.Handler().ServeHTTP(lrec, lreq)
	if lrec.Code != http.StatusOK || leafWalker.last.Dispatch != "20261208T230001.000-leaf" || leafWalker.last.Try != 1 ||
		leafWalker.last.Agent != route.AgentClaude || leafWalker.last.AgentType != "claude" {
		t.Fatalf("leaf call = (%d, %+v)", lrec.Code, leafWalker.last)
	}
}
