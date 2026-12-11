package subagents_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
)

var benchBrief = subagents.Brief{
	Schema:    subagents.BriefSchema,
	ID:        ids.DispatchID("20261211T095941.604-claude"),
	Base:      "main",
	Role:      subagents.RoleAuthor,
	Goal:      "Optimize core package hot paths and verify zero regressions with -benchmem",
	Owns:      []string{"internal/core/subagents/brief.go", "internal/core/event/tools.go"},
	Context:   []string{"docs/reference/layers.md", "internal/assets/layers.toml"},
	RuledOut:  []string{"adding non-stdlib dependencies to core"},
	Recall:    []subagents.RecallRef{{Kind: subagents.RecallNote, Name: "feedback-testing", Path: "memory/feedback/testing.md", Why: "naming rules"}},
	DoneCheck: "go test -bench=. -benchmem ./internal/core/...",
	OnBlock:   "report conflict to coordinator",
}

func BenchmarkBriefRender(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		out, err := benchBrief.Render()
		if err != nil || out == "" {
			b.Fatalf("Render: %v", err)
		}
	}
}

func BenchmarkBriefParse(b *testing.B) {
	rendered, err := benchBrief.Render()
	if err != nil {
		b.Fatal(err)
	}
	txt := subagents.BriefText(rendered)
	b.ReportAllocs()
	for b.Loop() {
		parsed := txt.Brief()
		if parsed.Goal == "" || len(parsed.Owns) != 2 {
			b.Fatalf("Brief() = %+v", parsed)
		}
	}
}

func BenchmarkRosterLeafPrompt(b *testing.B) {
	entry := subagents.RosterEntry{
		Name:         "claude",
		SystemPrompt: "# claude\n\n## Role\nWorker.\n\n## Invocation\nCaller docs.\n```sh\nclaude-code agents dispatch\n```\n\n## Owns\nScope rules.\n\n## Procedure\nSteps.\n\n## Relay Dispatch\nRelay docs.\n\n## Report Contract\nUNFIXED: none",
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := entry.LeafPrompt(); got == "" {
			b.Fatal("empty")
		}
	}
}
