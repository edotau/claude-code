package paths

import (
	"os"
	"path/filepath"
	"testing"
)

// A ~/.config path follows an absolute XDG_CONFIG_HOME; a relative one is ignored, as XDG and opencode do.
func TestVendorPathFollowsAbsoluteXDGConfigHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	rel := filepath.Join(".config", "opencode", "AGENTS.md")
	xdg := t.TempDir()
	for env, want := range map[string]string{
		xdg:        filepath.Join(xdg, "opencode", "AGENTS.md"),
		"relative": filepath.Join(home, rel),
		"":         filepath.Join(home, rel),
	} {
		t.Setenv("XDG_CONFIG_HOME", env)
		if got := VendorPath(home, rel); got != want {
			t.Errorf("XDG_CONFIG_HOME=%q: VendorPath = %q, want %q", env, got, want)
		}
	}
}
