package copilot

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/github/copilot-sdk/go"
)

func TestCachedRuntimeVersionSelection(t *testing.T) {
	tmp := t.TempDir()
	// Isolate cacheRoots from host user directories so only test fixtures are scanned.
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "xdg"))
	cacheRoot := filepath.Join(tmp, "cache")
	wantLine := fmt.Sprintf("export const SDK_PROTOCOL_VERSION = %d;\n", sdk.SDKProtocolVersion)
	writeVer := func(ver, body string) {
		p := filepath.Join(cacheRoot, "pkg", "darwin-arm64", ver, "copilot-sdk", "sdkProtocolVersion.d.ts")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeVer("1.2.0", wantLine)
	writeVer("1.10.0", wantLine)
	writeVer("9.0.0", "export const SDK_PROTOCOL_VERSION = 999999;\n")
	if got := cachedRuntime([]string{"COPILOT_CACHE_HOME=" + cacheRoot}); got != "1.10.0" {
		t.Fatalf("cachedRuntime = %q, want 1.10.0 (newest matching protocol)", got)
	}
	if !newer("1.10.0", "1.2.0") || newer("1.2.0", "1.2.0") {
		t.Fatal("newer failed numeric dotted version comparison")
	}
}
