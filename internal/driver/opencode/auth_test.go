package opencode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
)

// fakeOpencode isolates PATH/XDG_DATA_HOME and returns the data home; version, list and listErr are ignored.
func fakeOpencode(t *testing.T, _, _ string, _ error) (dataHome string, _ *int) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dataHome = t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OPENCODE_DB", "")
	opencodeAuthMemo.Drop()
	t.Cleanup(opencodeAuthMemo.Drop)
	return dataHome, nil
}

func writeAuthJSON(t *testing.T, dataHome, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataHome, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataHome, "opencode", "auth.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpencodeAuthV1(t *testing.T) {
	data, _ := fakeOpencode(t, "1.19.3", "", nil)
	writeAuthJSON(t, data, `{"openai/":{"type":"oauth","access":"SECRET"},"nvidia":{"type":"api","key":"SECRET"},"wk":{"type":"wellknown"}}`)
	got, err := OpencodeAuth()
	if err != nil {
		t.Fatal(err)
	}
	want := []OpencodeIntegration{
		{ID: "nvidia", Name: "nvidia", Conns: []OpencodeConn{{Kind: "credential", ID: "nvidia", Label: "API key", Method: "key"}}},
		{ID: "openai", Name: "openai", Conns: []OpencodeConn{{Kind: "credential", ID: "openai", Label: "OAuth", Method: "oauth"}}},
		{ID: "wk", Name: "wk", Conns: []OpencodeConn{{Kind: "credential", ID: "wk", Label: "API key", Method: "key"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OpencodeAuth() =\n%+v\nwant\n%+v", got, want)
	}
	if strings.Contains(strings.Join(listOpencodeLogins(), ""), "SECRET") {
		t.Error("credential values must never surface")
	}
}

func TestOpencodeAuthAbsent(t *testing.T) {
	fakeOpencode(t, "", "", nil)
	got, err := OpencodeAuth()
	if got != nil || err != nil {
		t.Fatalf("no binary, no auth.json: got %v, %v; want nil, nil", got, err)
	}
	if listOpencodeLogins() != nil {
		t.Error("listOpencodeLogins() should be nil")
	}
}

func TestOpencodeLogoutArgv(t *testing.T) {
	fakeOpencode(t, "1.19.3", "", nil)
	bin := pathstest.FakeVendor(t, "opencode", "exit 0")
	if got, err := OpencodeLogoutArgv("openai"); err != nil || !reflect.DeepEqual(got, []string{bin, "auth", "logout", "openai"}) {
		t.Errorf("logout = %v, err = %v", got, err)
	}
}

// A missing bin/opencode must surface AgentBin's "not installed" error, never fall back to the bare "opencode" string.
func TestOpencodeArgvErrorsWithoutFallingBackToBarePATHLookup(t *testing.T) {
	// CLAUDE_CONFIG_DIR is fresh here: bin/opencode was never written
	fakeOpencode(t, "1.19.3", "", nil)
	if got, err := OpencodeLogoutArgv("openai"); err == nil || got != nil {
		t.Errorf("logout = %v, err = %v, want (nil, AgentBin error)", got, err)
	} else if strings.Contains(err.Error(), `"opencode"`) || err.Error() == "opencode" {
		t.Errorf("err = %v, must not be the bare PATH fallback", err)
	}
}

// A 1.x auth.json rewrite (e.g. by `opencode auth login` in another terminal) misses the cache without Invalidate.
func TestOpencodeAuthV1SeesFileChange(t *testing.T) {
	data, _ := fakeOpencode(t, "1.19.3", "", nil)
	if listOpencodeLogins() != nil {
		t.Fatal("want no logins yet")
	}
	writeAuthJSON(t, data, `{"anthropic":{"type":"api"}}`)
	if l := listOpencodeLogins(); !reflect.DeepEqual(l, []string{"anthropic"}) {
		t.Fatalf("listOpencodeLogins() = %v", l)
	}
}
