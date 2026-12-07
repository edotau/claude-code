package layers_test

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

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
