package statefile_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/store/statefile"
)

func TestWriterManifest(t *testing.T) {
	m := statefile.NewWriterManifest()
	m.Register("pkg/b", "runs/*.json", "runs/*.json", "", "cache/**/*.json")
	m.Register("pkg/a", "state.json")

	all := m.All()
	if len(all) != 2 || all[0].Package != "pkg/a" || !slices.Equal(all[1].Patterns, []string{"runs/*.json", "cache/**/*.json"}) {
		t.Fatalf("All = %+v", all)
	}
	for _, okPath := range []string{"runs/1.json", "cache/a.json", "cache/x/y/a.json"} {
		if !m.Allowed("pkg/b", okPath) {
			t.Errorf("Allowed(pkg/b, %q) = false, want true", okPath)
		}
	}
	for _, badPath := range []string{"", "/etc/passwd", "../escape", "runs/../../escape", "other/1.json"} {
		if m.Allowed("pkg/b", badPath) {
			t.Errorf("Allowed(pkg/b, %q) = true, want false", badPath)
		}
	}
	if m.Allowed("pkg/unknown", "state.json") {
		t.Fatal("Allowed returned true for unregistered package")
	}
}
