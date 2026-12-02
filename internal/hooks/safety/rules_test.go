package safety

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/core"
)

// validRule is a well-formed entry each bad-field case changes in one place.
func validRule() GateRule {
	return GateRule{ID: "x-rule", Match: GateMatch{Git: &GitMatch{Verbs: []string{"add"}, Flags: []string{"-A"}}},
		Decision: GateAdvise, Reason: "stage named files", Source: "rules/workflow-tree.md"}
}

func TestValidateRulesRefusesEachBadField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, field string
		edit        func(r *GateRule)
	}{
		{"id not kebab-case", "id", func(r *GateRule) { r.ID = "Bad_ID" }},
		{"id empty", "id", func(r *GateRule) { r.ID = "" }},
		{"decision deny", "decision", func(r *GateRule) { r.Decision = "deny" }},
		{"decision empty", "decision", func(r *GateRule) { r.Decision = "" }},
		{"reason empty", "reason", func(r *GateRule) { r.Reason = "" }},
		{"reason too long", "reason", func(r *GateRule) { r.Reason = strings.Repeat("x", ruleReasonMax+1) }},
		{"reason two lines", "reason", func(r *GateRule) { r.Reason = "a\nb" }},
		{"source escapes", "source", func(r *GateRule) { r.Source = "../x.md" }},
		{"source not markdown", "source", func(r *GateRule) { r.Source = "rules/x.txt" }},
		{"no matcher", "match", func(r *GateRule) { r.Match = GateMatch{} }},
		{"two matchers", "match", func(r *GateRule) { r.Match.InPlace = []string{"sed"} }},
		{"git without verbs", "match.git.verbs", func(r *GateRule) { r.Match.Git.Verbs = nil }},
		{"git flag without dash", "match.git.flags", func(r *GateRule) { r.Match.Git.Flags = []string{"A"} }},
		{"unknown in-place editor", "match.in_place", func(r *GateRule) { r.Match = GateMatch{InPlace: []string{"awk"}} }},
	}
	for _, c := range cases {
		r := validRule()
		c.edit(&r)
		raw, _ := json.Marshal([]GateRule{r})
		if _, err := decodeGateRules(raw); err == nil || !strings.Contains(err.Error(), c.field) {
			t.Errorf("%s: err = %v, want one naming %q", c.name, err, c.field)
		}
	}
	good, _ := json.Marshal(validRule())
	for name, raw := range map[string]string{
		"duplicate id":  "[" + string(good) + "," + string(good) + "]",
		"unknown field": `[{"id":"x","owner":"o"}]`,
		"trailing data": "[" + string(good) + "] []",
	} {
		if _, err := decodeGateRules([]byte(raw)); err == nil || !strings.Contains(err.Error(), strings.Fields(name)[0]) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if _, err := decodeGateRules(append(append([]byte("["), good...), ']')); err != nil {
		t.Errorf("valid rule refused: %v", err)
	}
}

// TestGateRulesEmbeddedValid: the shipped list decodes, so the fail-closed panic is unreachable in a build.
func TestGateRulesEmbeddedValid(t *testing.T) {
	t.Parallel()
	rules, err := decodeGateRules(assets.GateRules())
	if err != nil || len(rules) != 2 {
		t.Fatalf("embedded list: %d rules, err %v; want 2 valid", len(rules), err)
	}
	for _, r := range rules {
		if r.Decision != GateAdvise {
			t.Errorf("%s: decision %q, want advise (deny and ask need the owner's yes)", r.ID, r.Decision)
		}
	}
}

// ruleCase is one command and the advice id it should add ("" for none).
type ruleCase struct{ cmd, advice string }

func gateRuleCases(sub string) []ruleCase {
	stage, edit := "worktree commit --task", "Edit tool"
	return []ruleCase{
		{"git add -A", stage}, {"git add --all", stage}, {"git add .", stage}, {"git add internal/", stage},
		{"git add " + sub, stage}, {"git -C " + sub + " add .", stage}, {"rtk git add -A", stage},
		{"git add -u", stage}, {"git add --update", stage},
		{"sed -i 's/a/b/' /src-outside-temp/main.go", edit}, {"sed -E -i '' 's/a/b/' /src-outside-temp/main.go", edit},
		{"perl -pi -e 's/a/b/' /src-outside-temp/main.go", edit}, {"perl -i -pe 's/a/b/' /src-outside-temp/main.go", edit},
		{"bash -c \"sed -i s/a/b/ /src-outside-temp/main.go\"", edit},
		// inert text and named targets stay silent
		{`echo "git add -A"`, ""}, {`git commit -m "chore: never git add -A"`, ""}, {"git add main.go", ""},
		{"git add -A main.go", ""}, {"git add -u -- main.go", ""}, {"git add -u main.go", ""}, {`echo "sed -i s/a/b/ /src-outside-temp/x.go"`, ""},
		{"sed 's/a/b/' /src-outside-temp/main.go", ""}, {"sed -i 's/a/b/' " + filepath.Join(os.TempDir(), "copy.go"), ""},
		{`git commit -m "fix: sed -i was wrong"`, ""},
	}
}

func rulePayload(cmd, cwd, agent string) *core.Input {
	doc := map[string]any{"tool_name": "Bash", "cwd": cwd, "tool_input": map[string]any{"command": cmd}}
	if agent != "" {
		doc["harness_agent"] = agent
	}
	b, _ := json.Marshal(doc)
	return core.ParseInput(strings.NewReader(string(b)))
}

// TestGateRulesAdvise: each advise entry fires on Claude and codex input, allows, and stays silent on inert text.
func TestGateRulesAdvise(t *testing.T) {
	tempConfig(t)
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"", "codex"} {
		for _, c := range gateRuleCases("sub") {
			in := rulePayload(c.cmd, cwd, agent)
			r := Scan(in)
			if r.Decision != core.Allow || Verdict(in) != core.Allow {
				t.Errorf("%s %q: Scan %v Verdict %v, want allow (%s)", agent, c.cmd, r.Decision, Verdict(in), r.Reason)
			}
			if got := strings.Contains(r.Context, c.advice); c.advice != "" && !got || c.advice == "" && r.Context != "" {
				t.Errorf("%s %q: context %q, want advice %q", agent, c.cmd, r.Context, c.advice)
			}
		}
	}
}
