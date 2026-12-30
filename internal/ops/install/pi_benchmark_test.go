package install

import (
	"os"
	"path/filepath"
	"testing"
)

var benchSteps []Step

func setupPiBenchFixture(b *testing.B) (root, bin string) {
	b.Helper()
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("PI_CODING_AGENT_DIR", "")
	root = filepath.Join(home, ".claude")
	bin = filepath.Join(root, "bin", "claude-code")
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		b.Fatal(err)
	}
	for _, unit := range piExtUnits {
		p := filepath.Join(root, "mods", filepath.FromSlash(unit))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("export const unit = '"+unit+"'\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	syncPiPlanes(Options{}, root, bin, false)
	return root, bin
}

// BenchmarkSyncPiPlanesUnchanged measures idempotent syncPiPlanes when the Pi extension and prompts are current.
func BenchmarkSyncPiPlanesUnchanged(b *testing.B) {
	root, bin := setupPiBenchFixture(b)
	b.ReportAllocs()
	for b.Loop() {
		benchSteps = syncPiPlanes(Options{}, root, bin, false)
	}
}

// BenchmarkSyncPiCommandsUnchanged measures idempotent syncPiCommands when prompt templates are current.
func BenchmarkSyncPiCommandsUnchanged(b *testing.B) {
	_, bin := setupPiBenchFixture(b)
	b.ReportAllocs()
	for b.Loop() {
		benchSteps = syncPiCommands(Options{}, bin, false)
	}
}
