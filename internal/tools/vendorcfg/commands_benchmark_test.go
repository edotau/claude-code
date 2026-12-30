package vendorcfg

import "testing"

var (
	benchProjectedCommands []ProjectedCommand
	benchCodexSkills       []CodexProjectedSkill
	benchAgyMapped         map[string]any
	benchAgyMerged         []byte
)

// BenchmarkProjectPiCommands measures rendering Pi prompt templates from harnessCommands.
func BenchmarkProjectPiCommands(b *testing.B) {
	b.ReportAllocs()
	const bin = "/Users/test/.claude/bin/claude-code"
	for b.Loop() {
		benchProjectedCommands = ProjectPiCommands(bin)
	}
}

// BenchmarkProjectAllCommands measures rendering all five CLI slash-command projections.
func BenchmarkProjectAllCommands(b *testing.B) {
	b.ReportAllocs()
	const bin = "/Users/test/.claude/bin/claude-code"
	for b.Loop() {
		benchProjectedCommands = ProjectPiCommands(bin)
		benchProjectedCommands = ProjectOpencodeCommands(bin)
		benchProjectedCommands = ProjectCopilotCommandSkills(bin)
		benchProjectedCommands = ProjectAntigravityCommandSkills(bin)
		benchCodexSkills = ProjectCodexCommandSkills(bin)
	}
}

// BenchmarkMapClaudeToAgySettings measures mapping Claude settings.json into Antigravity CLI settings.
func BenchmarkMapClaudeToAgySettings(b *testing.B) {
	b.ReportAllocs()
	raw := []byte(sampleClaudeSettingsJSON)
	for b.Loop() {
		var err error
		benchAgyMapped, err = MapClaudeToAgySettings(raw, "/Users/test", "/Users/test/.claude/bin/claude-code")
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMergeAgySettings measures merging mapped Claude settings into an existing Antigravity settings.json.
func BenchmarkMergeAgySettings(b *testing.B) {
	mapped, err := MapClaudeToAgySettings([]byte(sampleClaudeSettingsJSON), "/Users/test", "/Users/test/.claude/bin/claude-code")
	if err != nil {
		b.Fatal(err)
	}
	existing := []byte(`{
		"model": "Gemini 4 Neon (High)",
		"trustedWorkspaces": ["/Users/test/.claude"],
		"permissions": {"allow": ["mcp(harness/msg_send)", "command(go)"], "ask": ["write_file(/Users/test/.claude/state/vault.db)"]},
		"statusLine": {"type": "", "command": "", "enabled": true}
	}`)
	b.ReportAllocs()
	for b.Loop() {
		benchAgyMerged, err = MergeAgySettings(existing, mapped)
		if err != nil {
			b.Fatal(err)
		}
	}
}
