package layers_test

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const ruleText = `schema = 1
module = "example.test/mini"
ignore = ["generated/**"]
[[layer]]
name = "platform"
dirs = ["internal/platform/*/**"]
about = "Primitives"
[[layer]]
name = "core"
dirs = ["internal/core/**"]
about = "Contracts"
declares = ["type", "interface", "const", "method"]
[[layer]]
name = "tools"
rank = 5
dirs = ["internal/tools/*/**"]
about = "Implementations"
`

func decodeRules(t *testing.T, text string) graph.Rules {
	t.Helper()
	rules, err := layers.Decode([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func TestDecodeRules(t *testing.T) {
	rules := decodeRules(t, ruleText)
	if rules.Schema != 1 || rules.Module != "example.test/mini" || rules.Tests != graph.TestsSame || len(rules.Hash) != 12 {
		t.Fatalf("decoded rules = %+v", rules)
	}
	for i, rank := range []int{0, 1, 5} {
		layer := rules.Layers[i]
		if layer.Rank != rank || layer.Within != graph.WithinIsolated ||
			layer.Reach != graph.ReachAnyLower || layer.External != graph.ExternalAny {
			t.Errorf("layer %d defaults/rank = %+v", i, layer)
		}
	}
	assigned, ok := layers.Assign(rules, "internal/tools/search/sub")
	if !ok || assigned.Layer.Name != "tools" || assigned.Unit != "internal/tools/search" {
		t.Fatalf("nested assignment = %+v, %t", assigned, ok)
	}
	if _, ok := layers.Assign(rules, "generated/cache"); ok {
		t.Fatal("ignored package was assigned")
	}
	if again := decodeRules(t, ruleText); again.Hash != rules.Hash {
		t.Fatal("identical rule bytes produced different hashes")
	}
}

func TestDecodeRejectsInvalidRules(t *testing.T) {
	for _, tc := range []struct{ name, text, message string }{
		{"schema", strings.Replace(ruleText, "schema = 1", "schema = 2", 1), "schema must be 1"},
		{"unknown key", ruleText + "mystery = true\n", "unknown keys"},
		{"duplicate layer", strings.Replace(ruleText, `name = "core"`, `name = "platform"`, 1), "duplicate layer"},
		{"declaration", strings.Replace(ruleText, `"method"`, `"variable"`, 1), "unknown symbol kind"},
		{"glob", strings.Replace(ruleText, "internal/core/**", "internal/core/[", 1), "glob"},
		{"waiver reason", ruleText + "[[allow]]\nfrom = 'a'\nto = 'b'\n", "needs a reason"},
		{"waiver date", ruleText + "[[allow]]\nfrom = 'a'\nto = 'b'\nreason = 'move'\nuntil = 'tomorrow'\n", "YYYY-MM-DD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := layers.Decode([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("Decode error = %v, want %q", err, tc.message)
			}
		})
	}
}

func importInput(from, to string) layers.CheckInput {
	return layers.CheckInput{
		Complete: true,
		Packages: []graph.Node{{ID: graph.NodeID("pkg:" + from)}, {ID: graph.NodeID("pkg:" + to)}},
		Imports: []graph.Edge{{From: graph.NodeID("file:" + from + "/use.go"), To: graph.NodeID("pkg:" + to),
			Kind: graph.EdgeImports, File: from + "/use.go", Line: 3, Count: 2}},
	}
}

func TestCheckDownwardImports(t *testing.T) {
	rules := decodeRules(t, ruleText)
	for _, tc := range []struct {
		name, from, to string
		kind           graph.ViolationKind
	}{
		{"downward", "internal/tools/search", "internal/platform/text", ""},
		{"upward", "internal/platform/text", "internal/core/model", graph.ViolUpward},
		{"sideways", "internal/tools/search", "internal/tools/render", graph.ViolSideways},
		{"same isolation unit", "internal/tools/search/sub", "internal/tools/search", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := layers.Check(rules, importInput(tc.from, tc.to))
			if tc.kind == "" {
				if !report.Clean || len(report.Violations) != 0 {
					t.Fatalf("allowed import: %+v", report)
				}
				return
			}
			if report.Clean || !report.Complete || len(report.Violations) != 1 || report.ByKind[tc.kind] != 1 {
				t.Fatalf("forbidden import: %+v", report)
			}
			v := report.Violations[0]
			if v.Kind != tc.kind || v.From != graph.NodeID("pkg:"+tc.from) || v.To != graph.NodeID("pkg:"+tc.to) ||
				v.File != tc.from+"/use.go" || v.Line != 3 || v.Sites != 2 {
				t.Fatalf("violation lost its evidence: %+v", v)
			}
		})
	}
}

func TestCheckCoreDeclarations(t *testing.T) {
	rules := decodeRules(t, ruleText)
	for _, kind := range []graph.SymbolKind{graph.SymType, graph.SymInterface, graph.SymConst,
		graph.SymMethod, graph.SymFunc, graph.SymVar} {
		t.Run(string(kind), func(t *testing.T) {
			sym := graph.Node{ID: "sym:internal/core/model.Value", Pkg: "pkg:internal/core/model",
				SymKind: kind, File: "internal/core/model/value.go", Line: 4}
			report := layers.Check(rules, layers.CheckInput{Complete: true, Symbols: []graph.Node{sym}})
			forbidden := kind == graph.SymFunc || kind == graph.SymVar
			if report.Clean == forbidden || report.ByKind[graph.ViolShape] != boolCount(forbidden) {
				t.Fatalf("declaration %s: %+v", kind, report)
			}
			if forbidden && (report.Violations[0].To != sym.ID || report.Violations[0].Line != sym.Line) {
				t.Fatalf("shape evidence = %+v", report.Violations)
			}
		})
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestCheckActiveAndExpiredWaivers(t *testing.T) {
	const waiver = "\n[[allow]]\nfrom = 'internal/platform/*'\nto = 'internal/core/**'\nreason = 'migration'\n"
	for _, tc := range []struct {
		name, until string
		active      bool
	}{
		{"permanent", "", true},
		{"active", "9999-12-31", true},
		{"expired", "2000-01-01", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := decodeRules(t, ruleText+waiver+"until = '"+tc.until+"'\n")
			report := layers.Check(rules, importInput("internal/platform/text", "internal/core/model"))
			if report.Clean != tc.active || report.Waived != boolCount(tc.active) ||
				report.ByKind[graph.ViolUpward] != boolCount(!tc.active) ||
				report.ByKind[graph.ViolStaleWaiver] != boolCount(!tc.active) {
				t.Fatalf("waiver report = %+v", report)
			}
			for _, v := range report.Violations {
				if v.Kind == graph.ViolUpward && (v.Waived != tc.active || (tc.active && v.Reason != "migration")) {
					t.Errorf("waiver evidence = %+v", v)
				}
				if v.Kind == graph.ViolStaleWaiver && !strings.Contains(v.Reason, "expired "+tc.until) {
					t.Errorf("expiry reason = %q", v.Reason)
				}
			}
		})
	}
}
