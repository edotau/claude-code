package codegraph_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

func setMtime(t *testing.T, file string, at time.Time) time.Time {
	t.Helper()
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
	return fileMtime(t, file)
}

func fileMtime(t *testing.T, file string) time.Time {
	t.Helper()
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func TestReadmeDeterminismAndDrift(t *testing.T) {
	root := miniModule(t)
	prefix, suffix := "# Mini\n\n", "\n\nHandwritten footer.\n"
	writeFixture(t, root, "README.md", prefix+layers.StructureBeginPrefix+"-->\n"+layers.StructureEnd+suffix)
	service := codegraph.NewService(filepath.Join(root, "state"))
	_, rendered, changed, err := service.Readme(t.Context(), root, "", "", true, false)
	if err != nil || !changed || !strings.Contains(rendered, "L_app") {
		t.Fatalf("first render: changed=%t, err=%v, text=%q", changed, err, rendered)
	}
	file := filepath.Join(root, "README.md")
	stamp := setMtime(t, file, time.Unix(946684800, 0))
	_, again, changed, err := service.Readme(t.Context(), root, "", "", true, false)
	if err != nil || changed || again != rendered || !fileMtime(t, file).Equal(stamp) {
		t.Fatalf("unchanged render rewrote README: changed=%t, err=%v", changed, err)
	}
	diff, _, changed, err := service.Readme(t.Context(), root, "", "", false, true)
	if err != nil || changed || !diff.Equal {
		t.Fatalf("fresh README check = %+v, changed=%t, err=%v", diff, changed, err)
	}
	writeFixture(t, root, "layers.toml", strings.Replace(miniRules, "Applications", "Entry points", 1))
	diff, fresh, changed, err := service.Readme(t.Context(), root, "", "", false, true)
	if err != nil || diff.Equal || changed || len(diff.Changed) == 0 || fresh == rendered {
		t.Fatalf("drift check = %+v, changed=%t, err=%v", diff, changed, err)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != prefix+rendered+suffix || !fileMtime(t, file).Equal(stamp) {
		t.Fatalf("check changed README or lost handwritten text: err=%v, text=%q", err, data)
	}
}
