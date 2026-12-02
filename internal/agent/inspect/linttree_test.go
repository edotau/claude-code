package inspect

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// treeFixture (callers set GOWORK=off) is module fx with a -> b -> c, plus t whose test imports b.
// Each case lints b/b.go after one change.
func treeFixture(t *testing.T, extra map[string]string) CheckReport {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":      "module fx\n\ngo 1.22\n",
		"c/c.go":      "package c\n\nfunc C() int { return 1 }\n",
		"b/b.go":      "package b\n\nimport \"fx/c\"\n\nfunc B() int { return c.C() }\n",
		"a/a.go":      "package a\n\nimport \"fx/b\"\n\nfunc A() int { return b.B() }\n",
		"t/t_test.go": "package t\n\nimport (\n\t\"testing\"\n\n\t\"fx/b\"\n)\n\nfunc TestT(t *testing.T) { _ = b.B() }\n",
	}
	maps.Copy(files, extra)
	for rel, body := range files {
		hosttest.WriteRel(t, root, rel, body)
	}
	var out, errBuf bytes.Buffer
	Lint(LintOptions{Dir: root, Paths: []string{"b/b.go"}, JSON: true, Out: &out, Err: &errBuf})
	var rep CheckReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("lint output %q (stderr %q): %v", out.String(), errBuf.String(), err)
	}
	return rep
}

// treeStatus maps each `vet (tree)` row's package to its status.
func treeStatus(rep CheckReport) map[string]CheckStatus {
	rows := map[string]CheckStatus{}
	for _, r := range rep.Checks {
		if r.Check == checkTree {
			rows[r.Path] = r.Status
		}
	}
	return rows
}

func TestLintTreeVetsDirectNeighbors(t *testing.T) {
	t.Setenv("GOWORK", "off") // set once on the parent so the subtests can run in parallel
	cases := []struct {
		name  string
		extra map[string]string
		want  map[string]CheckStatus
		msg   bool // a finding says a was not run
	}{
		{"clean: imports, importers and test importers, one hop", nil,
			map[string]CheckStatus{"a": CheckOK, "c": CheckOK, "t": CheckOK}, false},
		{"compile break in b", map[string]string{"b/u.go": "package b\n\nfunc U() int { return undefinedName }\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckOK, "t": CheckFindings}, true},
		{"analyzer warning in b", map[string]string{"b/w.go": "package b\n\nimport \"fmt\"\n\nfunc W() { fmt.Printf(\"%d\", \"x\") }\n"},
			map[string]CheckStatus{"a": CheckOK, "c": CheckOK, "t": CheckOK}, false},
		{"load failure in b (module absent from go.mod)", map[string]string{"b/l.go": "package b\n\nimport _ \"example.com/nope\"\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckOK, "t": CheckFindings}, true},
		{"missing in-module import in b is no vet target", map[string]string{"b/m.go": "package b\n\nimport _ \"fx/missing\"\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckOK, "t": CheckFindings}, true},
		{"import cycle through b blocks its importers", map[string]string{"c/cy.go": "package c\n\nimport _ \"fx/b\"\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckFindings, "t": CheckFindings}, true},
		{"test-only break in b", map[string]string{"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { undefinedName() }\n"},
			map[string]CheckStatus{"a": CheckOK, "c": CheckOK, "t": CheckOK}, false},
		{"load failure in a production package named like a test variant blocks its importer",
			map[string]string{"b/h.go": "package b\n\nimport _ \"fx/h_test\"\n", "h_test/h.go": "package h\n\nimport _ \"example.com/nope\"\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckOK, "t": CheckFindings, "h_test": CheckFindings}, false}, // a names root h_test
		{"type error in c (parses) reaches a and t through b", map[string]string{"c/u.go": "package c\n\nvar X int = \"s\"\n"},
			map[string]CheckStatus{"a": CheckFindings, "c": CheckFindings, "t": CheckFindings}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // each case runs real go vet on its own temp module (~2s)
			checkTreeCase(t, tc.extra, tc.want, tc.msg)
		})
	}
}

func checkTreeCase(t *testing.T, extra map[string]string, want map[string]CheckStatus, msg bool) {
	t.Helper()
	const notRun = "not run (a dependency failed: b)"
	rep := treeFixture(t, extra)
	got := treeStatus(rep)
	if len(got) != len(want) {
		t.Fatalf("tree rows = %v, want %v", got, want)
	}
	for pkg, status := range want {
		if got[pkg] != status {
			t.Errorf("tree row %s = %q, want %q (all %v)", pkg, got[pkg], status, got)
		}
	}
	if slices.ContainsFunc(rep.Findings, func(f Finding) bool { return strings.HasPrefix(f.Message, "not checked (dependency build") }) {
		t.Fatalf("the export load failed, so rows came from the blanket fallback: %v", rep.Findings)
	}
	hit := slices.ContainsFunc(rep.Findings, func(f Finding) bool { return f.Path == "a" && f.Message == notRun })
	if hit != msg {
		t.Errorf("a's %q finding present = %v, want %v; findings %v", notRun, hit, msg, rep.Findings)
	}
}
