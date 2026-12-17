package codegraph_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
)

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

func TestSyncDetectsSameSizeWithRestoredMtime(t *testing.T) {
	root := miniModule(t)
	idx := openGraph(t, root)
	syncGraph(t, idx, true)
	file := filepath.Join(root, "base", "value.go")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "base/value.go", "package base\nfunc Fresh() int { return 1 }\n")
	setMtime(t, file, before.ModTime())
	after, err := os.Stat(file)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("fixture stamp changed: %v", err)
	}
	if report := syncGraph(t, idx, false); report.ParsedFiles != 1 {
		t.Fatalf("same-size edit was not parsed: %+v", report)
	}
	res := queryGraph(t, idx, graph.Query{Op: graph.OpSlice, Targets: []string{"Fresh"}})
	if len(res.Slices) != 1 {
		t.Fatalf("new symbol not indexed: %+v", res)
	}
	if report := syncGraph(t, idx, false); report.ParsedFiles != 0 {
		t.Fatalf("unchanged source was parsed again: %+v", report)
	}
}
