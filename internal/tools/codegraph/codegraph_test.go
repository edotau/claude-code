package codegraph_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const miniRules = `schema = 1
module = "example.test/mini"
[[layer]]
name = "base"
dirs = ["base"]
about = "Primitives"
[[layer]]
name = "service"
dirs = ["service"]
about = "Operations"
[[layer]]
name = "app"
dirs = ["app", "peer"]
about = "Applications"
`

func miniModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	// Sync probes Git even with NoHistory; keep inherited Git settings away from any real checkout.
	t.Setenv("GIT_DIR", filepath.Join(root, "absent-git-dir"))
	t.Setenv("GIT_WORK_TREE", root)
	for name, text := range map[string]string{
		"go.mod":          "module example.test/mini\n\ngo 1.23\n",
		"base/value.go":   "package base\nfunc Value() int { return 1 }\n",
		"service/work.go": "package service\nimport \"example.test/mini/base\"\nfunc Work() int { return base.Value() }\n",
		"app/run.go":      "package app\nimport \"example.test/mini/service\"\nfunc Run() int { return service.Work() }\n",
		"peer/idle.go":    "package peer\nfunc Idle() int { return 0 }\n",
		"docs/guide.md":   "# Guide\nSee `file:base/value.go` and `sym:base.Value`.\n",
		"layers.toml":     miniRules,
	} {
		writeFixture(t, root, name, text)
	}
	return root
}

func writeFixture(t *testing.T, root, name, text string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openGraph(t *testing.T, root string) *codegraph.Index {
	t.Helper()
	idx, err := codegraph.OpenMemory(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	})
	return idx
}

func syncGraph(t *testing.T, idx *codegraph.Index, full bool) codegraph.SyncReport {
	t.Helper()
	// Syntax extraction exercises real calls/imports without spawning a Go loader or reading Git history.
	report, err := idx.Sync(t.Context(), codegraph.SyncOptions{Full: full, SyntaxOnly: true, NoHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func queryGraph(t *testing.T, idx *codegraph.Index, q graph.Query) graph.Result {
	t.Helper()
	q.Sync, q.NoHistory = graph.SyncSkip, true
	result, err := idx.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Unresolved) != 0 {
		t.Fatalf("unresolved targets: %v", result.Unresolved)
	}
	return result
}

func TestSyncFullAndIncremental(t *testing.T) {
	root := miniModule(t)
	idx := openGraph(t, root)
	full := syncGraph(t, idx, true)
	if full.ParsedFiles != 5 || full.DeletedFiles != 0 || full.RetypedPackages != 0 ||
		full.Snapshot.Files != 5 || full.Snapshot.Packages != 4 || full.Snapshot.Symbols != 5 ||
		full.Snapshot.Module != "example.test/mini" || full.Snapshot.Truncated {
		t.Fatalf("full sync = %+v", full)
	}
	file := filepath.Join(root, "base", "value.go")
	for _, touch := range []bool{false, true} {
		if touch {
			setMtime(t, file, time.Unix(946684800, 0))
		}
		report := syncGraph(t, idx, false)
		if report.ParsedFiles != 0 || report.DeletedFiles != 0 || report.RetypedPackages != 0 ||
			report.Snapshot.Files != full.Snapshot.Files || report.Snapshot.Symbols != full.Snapshot.Symbols ||
			report.Snapshot.Edges != full.Snapshot.Edges {
			t.Fatalf("incremental sync (touched=%t) = %+v", touch, report)
		}
	}
	writeFixture(t, root, "base/value.go", "package base\nfunc Value() int { return 2 }\n")
	setMtime(t, file, time.Unix(946684802, 0))
	if report := syncGraph(t, idx, false); report.ParsedFiles != 1 || report.DeletedFiles != 0 {
		t.Fatalf("changed content must be parsed: %+v", report)
	}
}

func TestCallersAndImpactTraversal(t *testing.T) {
	idx := openGraph(t, miniModule(t))
	syncGraph(t, idx, true)
	for _, tc := range []struct {
		name   string
		query  graph.Query
		depths map[graph.NodeID]int
	}{
		{"direct callers", graph.Query{Op: graph.OpCallers, Targets: []string{"sym:base.Value"}, Depth: 1},
			map[graph.NodeID]int{"sym:service.Work": 1}},
		{"transitive callers", graph.Query{Op: graph.OpCallers, Targets: []string{"sym:base.Value"}, Depth: 2},
			map[graph.NodeID]int{"sym:service.Work": 1, "sym:app.Run": 2}},
		{"symbol impact includes citations", graph.Query{Op: graph.OpImpact, Targets: []string{"sym:base.Value"}, Depth: 2},
			map[graph.NodeID]int{"sym:service.Work": 1, "sym:app.Run": 2, "file:docs/guide.md": 1}},
		{"file impact includes importers", graph.Query{Op: graph.OpImpact, Targets: []string{"file:base/value.go"}, Depth: 2},
			map[graph.NodeID]int{"sym:service.Work": 1, "sym:app.Run": 2, "file:docs/guide.md": 1,
				"file:service/work.go": 1, "file:app/run.go": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := queryGraph(t, idx, tc.query)
			depths := map[graph.NodeID]int{}
			for _, hit := range result.Hits {
				if _, duplicate := depths[hit.Node.ID]; duplicate {
					t.Fatalf("duplicate traversal hit: %+v", hit)
				}
				depths[hit.Node.ID] = hit.Depth
			}
			if !reflect.DeepEqual(depths, tc.depths) {
				t.Fatalf("hit depths = %v, want %v", depths, tc.depths)
			}
		})
	}
}

func TestSplitLevelsAndCheckSource(t *testing.T) {
	root := miniModule(t)
	idx := openGraph(t, root)
	syncGraph(t, idx, true)
	result := queryGraph(t, idx, graph.Query{Op: graph.OpSplit, By: graph.SplitLevel, MaxPackages: 1})
	if result.Split == nil {
		t.Fatal("missing split")
	}
	assertLevelSplit(t, *result.Split)
	clean := queryGraph(t, idx, graph.Query{Op: graph.OpCheck})
	if clean.Check == nil || !clean.Check.Complete || !clean.Check.Clean || len(clean.Check.Violations) != 0 {
		t.Fatalf("clean module: %+v", clean.Check)
	}
	// Check reads current source even with SyncSkip, not the clean import graph already in SQLite.
	writeFixture(t, root, "base/value.go",
		"package base\nimport \"example.test/mini/peer\"\nfunc Value() int { return peer.Idle() }\n")
	broken := queryGraph(t, idx, graph.Query{Op: graph.OpCheck})
	if broken.Check == nil || broken.Check.Clean || !broken.Check.Complete || len(broken.Check.Violations) != 1 {
		t.Fatalf("upward module: %+v", broken.Check)
	}
	v := broken.Check.Violations[0]
	if v.Kind != graph.ViolUpward || v.From != "pkg:base" || v.To != "pkg:peer" ||
		v.File != "base/value.go" || v.Line != 2 {
		t.Fatalf("upward evidence = %+v", v)
	}
}

func assertLevelSplit(t *testing.T, split graph.Split) {
	t.Helper()
	if split.By != graph.SplitLevel || split.Waves != 3 || split.IntraWaveEdges != 0 ||
		split.Counts.Packages != 4 || split.Counts.Files != 4 || len(split.Parts) != 4 {
		t.Fatalf("level split = %+v", split)
	}
	owned := map[string]int{}
	waves := map[graph.PartID]int{}
	for _, part := range split.Parts {
		waves[part.ID] = part.Wave
		for _, file := range part.Owns {
			if _, duplicate := owned[file]; duplicate {
				t.Fatalf("multiple parts own %s", file)
			}
			owned[file] = part.Wave
		}
	}
	want := map[string]int{"base/value.go": 1, "peer/idle.go": 1, "service/work.go": 2, "app/run.go": 3}
	if !reflect.DeepEqual(owned, want) {
		t.Fatalf("ownership waves = %v, want %v", owned, want)
	}
	for _, part := range split.Parts {
		for _, dep := range part.DependsOn {
			if wave, ok := waves[dep]; !ok || wave >= part.Wave {
				t.Errorf("part %s wave %d depends on %s wave %d", part.ID, part.Wave, dep, wave)
			}
		}
	}
}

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
