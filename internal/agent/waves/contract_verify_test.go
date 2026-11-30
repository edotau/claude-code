package waves

import (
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
	rendered := assets.RenderSubtreeContract(entry, nil, assets.ContractPeanut, "README.md", []byte(existing))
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
	rendered := assets.RenderSubtreeContract(entry, nil, assets.ContractPeanut, "README.md", nil)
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
