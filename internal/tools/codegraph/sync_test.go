package codegraph_test

import (
	"path/filepath"
	"testing"
	"time"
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
