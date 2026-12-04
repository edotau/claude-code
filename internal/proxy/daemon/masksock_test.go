package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/provider/auth"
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
	t.Cleanup(client.CloseIdleConnections)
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
		{"/d/tag-7/v1/messages", "tag-7", "/v1/messages", route.WireAnthropic},
		{"/p/alpha/d/tag-7/v1/chat/completions", "tag-7", "/v1/chat/completions", route.WireOpenAI},
		{"/p/alpha/v1/responses", "", "/v1/responses", route.WireResponses},
		{"/p/alpha/d/tag-7/v1beta/models/fixture-gemini:streamGenerateContent", "tag-7",
			"/v1beta/models/fixture-gemini:streamGenerateContent", route.WireGemini},
		{"/d/tag-7/p/alpha/v1/messages", "tag-7", "/p/alpha/v1/messages", ""},
		{"/p/alpha/p/beta/v1/messages", "", "/p/beta/v1/messages", ""},
		{"/d//v1/messages", "", "/d//v1/messages", ""},
		{"/p//d/tag-7/v1/messages", "", "/p//d/tag-7/v1/messages", ""},
		{"/d/tag-7", "", "/d/tag-7", ""},
		{"/p/alpha", "", "/p/alpha", ""},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			_, dispatch, rest := splitPathTags(tc.path)
			if dispatch != tc.dispatch || rest != tc.rest {
				t.Fatalf("splitPathTags = %q, %q; want %q, %q", dispatch, rest, tc.dispatch, tc.rest)
			}
			if wire, _, _, ok := wireOf(rest); wire != tc.wire || ok != (tc.wire != "") {
				t.Fatalf("wireOf(%q) = %q, %v; want %q", rest, wire, ok, tc.wire)
			}
		})
	}
}
