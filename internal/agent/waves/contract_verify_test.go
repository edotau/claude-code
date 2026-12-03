package waves

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
)

func TestPostOrderSpecsAndPlaceholderMerge(t *testing.T) {
	specs := []Spec{
		{ID: "root", Owns: []string{"README.md"}},
		{ID: "deep", Owns: []string{"internal/a/b/README.md"}},
		{ID: "mid", Owns: []string{"internal/a/README.md"}},
	}
	tiers := PostOrderSpecs(specs)
	if len(tiers) != 3 || tiers[0][0].ID != "deep" || tiers[1][0].ID != "mid" || tiers[2][0].ID != "root" {
		t.Fatalf("PostOrderSpecs order = %+v", tiers)
	}
	ph := wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{wire.PlaceholderContract("pkg/a", true)}}
	real := wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{{Path: "pkg/a", Summary: "real", Interface: []string{"[a.go:Run]"}}}}
	merged := ph.Merge(real)
	if len(merged.SubtreeIndex) != 1 || merged.SubtreeIndex[0].Summary != "real" || len(merged.SubtreeIndex[0].Interface) != 1 {
		t.Fatalf("real data must overwrite placeholder: %+v", merged)
	}
	prompt := indexFor(merged, []string{"pkg/README.md"}, "/repo")
	if !strings.Contains(prompt, "pkg/a") {
		t.Fatalf("parent README spec did not receive child contract: %q", prompt)
	}
}

func TestCorrectionPolicyRender(t *testing.T) {
	existing := "# `pkg/a`\n\n## Overview\n\nHand-written overview.\n\n## Notes\n\nKeep this note.\n"
	entry := assets.SubtreeEntry{
		Path: "pkg/a", Summary: "auto summary",
		Interface: []string{"[run.go:Run] — starts work"}, Invariants: []string{"None."},
		SideEffects: []string{"None."}, KeyFiles: []string{"run.go"},
	}
	rendered := assets.RenderSubtreeContractAt("", entry, nil, assets.ContractPeanut, "README.md", []byte(existing))
	for _, want := range []string{"Hand-written overview.", "Keep this note.", "[run.go:Run]"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Correction Policy missing %q:\n%s", want, rendered)
		}
	}
}

func TestVerifyContractsValidAndInvalid(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg", "a")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "run.go"), []byte("package a\nfunc Run() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := assets.SubtreeEntry{
		Path: "pkg/a", Summary: "ok", Interface: []string{"[run.go:Run]"},
		Invariants: []string{"None."}, SideEffects: []string{"None."}, KeyFiles: []string{"run.go"},
	}
	rendered := assets.RenderSubtreeContractAt("", entry, nil, assets.ContractPeanut, "README.md", nil)
	_ = os.WriteFile(filepath.Join(pkgDir, "README.md"), []byte(rendered), 0o600)
	idx := wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{{
		Path: "pkg/a", Summary: "ok", Interface: []string{"[run.go:Run]"}, Invariants: []string{"None"}, SideEffects: []string{"None"},
	}}}
	if fs := VerifyContracts(root, idx, "README.md"); len(fs) != 0 {
		t.Fatalf("valid contract failed verification: %+v", fs)
	}
	badMD := rendered + "\nSee [missing](./nope/README.md)\n## Verification\n\n- `bazel test //pkg/a:...`\n"
	_ = os.WriteFile(filepath.Join(pkgDir, "README.md"), []byte(badMD), 0o600)
	badIdx := wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{{Path: "pkg/a", Summary: "ok", Interface: []string{"[run.go:Ghost]"}}}}
	rules := map[string]bool{}
	for _, f := range VerifyContracts(root, badIdx, "README.md") {
		rules[f.Rule] = true
	}
	for _, want := range []string{"symbol-missing", "link-broken", "test-target"} {
		if !rules[want] {
			t.Errorf("missing expected rule %q in %v", want, rules)
		}
	}
}

func seedMultiLangRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/x\n", "svc/a/run.go": "package a\nfunc Run() {}\n",
		"svc/b/app.py": "def serve():\n    return 1\n", "svc/b/pyproject.toml": "[project]\nname='b'\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFinalizeContractsRollupAndMultiLanguageVerify(t *testing.T) {
	root := seedMultiLangRepo(t)
	if got := assets.DetectVerifyCommand(root, "svc/b"); got != "pytest" {
		t.Errorf("DetectVerifyCommand(svc/b) = %q, want pytest", got)
	}
	if got := assets.DetectVerifyCommand(root, "svc/a"); got != "rtk go test ./svc/a/..." {
		t.Errorf("DetectVerifyCommand(svc/a) = %q, want rtk go test ./svc/a/...", got)
	}
	leafA := assets.SubtreeEntry{Path: "svc/a", Summary: "Go leaf", Interface: []string{"[run.go:Run]"}, Invariants: []string{"None"}, SideEffects: []string{"None"}, KeyFiles: []string{"run.go"}}
	leafB := assets.SubtreeEntry{Path: "svc/b", Summary: "Py leaf", Interface: []string{"[app.py:serve]"}, Invariants: []string{"None"}, SideEffects: []string{"None"}, KeyFiles: []string{"app.py"}}
	_ = os.WriteFile(filepath.Join(root, "svc/a/README.md"), []byte(assets.RenderSubtreeContractAt(root, leafA, nil, assets.ContractPeanut, "README.md", nil)), 0o600)
	_ = os.WriteFile(filepath.Join(root, "svc/b/README.md"), []byte(assets.RenderSubtreeContractAt(root, leafB, nil, assets.ContractPeanut, "README.md", nil)), 0o600)
	idx := wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{
		{Path: "svc/a", Summary: "Go leaf", Interface: []string{"[run.go:Run]"}, Invariants: []string{"None"}, SideEffects: []string{"None"}},
		{Path: "svc/b", Summary: "Py leaf", Interface: []string{"[app.py:serve]"}, Invariants: []string{"None"}, SideEffects: []string{"None"}},
	}}
	full, findings, err := finalizeContracts(root, idx, "README.md")
	if err != nil || len(findings) != 0 || len(full.SubtreeIndex) != 3 {
		t.Fatalf("finalizeContracts: full=%+v findings=%+v err=%v", full.SubtreeIndex, findings, err)
	}
	parentDoc, err := os.ReadFile(filepath.Join(root, "svc/README.md"))
	if err != nil || !strings.Contains(string(parentDoc), "## Child Contracts") || !strings.Contains(string(parentDoc), "./a/README.md") {
		t.Fatalf("rolled-up svc/README.md missing child links:\n%s (err=%v)", parentDoc, err)
	}
}

// An embedded field is a member under its type's own name, pointer and qualified forms included.
func TestTypeHasMemberSeesEmbeddedFields(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "s.go", "package p\ntype S struct { io.Reader; *Base; n int }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	spec := f.Decls[0].(*ast.GenDecl).Specs[0]
	for member, want := range map[string]bool{"Reader": true, "Base": true, "n": true, "io": false} {
		if got := typeHasMember(spec, "S", member); got != want {
			t.Errorf("typeHasMember(S, %s) = %v, want %v", member, got, want)
		}
	}
	g, err := parser.ParseFile(token.NewFileSet(), "i.go", "package p\ntype I interface { io.Reader; Close() error }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	iface := g.Decls[0].(*ast.GenDecl).Specs[0]
	if typeHasMember(iface, "I", "Reader") || !typeHasMember(iface, "I", "Close") {
		t.Error("an embedded interface is not a member named Reader; Close is")
	}
}
