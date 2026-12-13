package vendorcfg

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestExtractHarnessEnv(t *testing.T) {
	raw := []byte(`{
		"env": {
			"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "80",
			"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765",
			"RTK_SUPPRESS_HOOK_WARNING": "1",
			"ENABLE_TOOL_SEARCH": "1",
			"EMPTY_VAR": ""
		}
	}`)
	got := ExtractHarnessEnv(raw)
	if len(got) != 2 || got["RTK_SUPPRESS_HOOK_WARNING"] != "1" || got["ENABLE_TOOL_SEARCH"] != "1" {
		t.Fatalf("ExtractHarnessEnv = %v, want only non-Claude non-Anthropic non-empty keys", got)
	}
}

const sampleClaudeSettingsJSON = `{
	"env": {"CLAUDE_CODE_NO_FLICKER": "1", "CLAUDE_CODE_DISABLE_TERMINAL_TITLE": "1"},
	"permissions": {
		"defaultMode": "auto",
		"allow": ["Bash(claude-code *)", "Bash(rtk *)", "Edit", "Read", "WebFetch"],
		"deny": ["Bash(sudo:*)", "Bash(rm -rf /)"],
		"ask": ["Edit(~/.claude/state/vault.db)", "Edit(~/.ssh/**)"]
	},
	"statusLine": {"type": "command", "command": "$HOME/.claude/bin/claude-code statusline", "padding": 0},
	"tui": "fullscreen", "theme": "auto", "spinnerTipsEnabled": false,
	"feedbackSurveyRate": 0, "inputNeededNotifEnabled": true
}`

func TestMapClaudeToAgySettings(t *testing.T) {
	mapped, err := MapClaudeToAgySettings([]byte(sampleClaudeSettingsJSON), "/Users/test", "/Users/test/.claude/bin/claude-code")
	if err != nil {
		t.Fatalf("MapClaudeToAgySettings: %v", err)
	}
	if _, hasAuto := mapped["agentMode"]; hasAuto || mapped["altScreenMode"] != "always" || mapped["colorScheme"] != "terminal" {
		t.Fatalf("mapped top-level = %+v", mapped)
	}
	if mapped["showTips"] != false || mapped["showFeedbackSurvey"] != false || mapped["notifications"] != true {
		t.Fatalf("mapped flags = %+v", mapped)
	}
	perms := mapped["permissions"].(map[string]any)
	allow := perms["allow"].([]string)
	for _, want := range []string{"command(claude-code)", "command(rtk)", "write_file(*)", "read_file(*)", "read_url(*)"} {
		if !slices.Contains(allow, want) {
			t.Fatalf("allow = %v, missing %q", allow, want)
		}
	}
	if !slices.Contains(perms["ask"].([]string), "write_file(/Users/test/.claude/state/vault-v1.db)") {
		t.Fatalf("ask = %v, want vault-v1.db path", perms["ask"])
	}
}

func TestMergeAgySettings(t *testing.T) {
	mapped, err := MapClaudeToAgySettings([]byte(sampleClaudeSettingsJSON), "/Users/test", "/Users/test/.claude/bin/claude-code")
	if err != nil {
		t.Fatalf("MapClaudeToAgySettings: %v", err)
	}
	existing := []byte(`{
		"model": "Gemini 4 Neon (High)",
		"trustedWorkspaces": ["/Users/test/.claude"],
		"permissions": {"allow": ["mcp(harness/msg_send)", "command(go)"], "ask": ["write_file(/Users/test/.claude/state/vault.db)"]},
		"statusLine": {"type": "", "command": "", "enabled": true}
	}`)
	mergedRaw, err := MergeAgySettings(existing, mapped)
	if err != nil {
		t.Fatalf("MergeAgySettings: %v", err)
	}
	var merged map[string]any
	if err := json.Unmarshal(mergedRaw, &merged); err != nil {
		t.Fatalf("unmarshal merged: %v", err)
	}
	if merged["model"] != "Gemini 4 Neon (High)" || merged["$schema"] != AgySettingsSchemaURL {
		t.Fatalf("merged header/model = %+v", merged)
	}
	if strings.Contains(string(mergedRaw), "mcp(harness/msg_send)") || strings.Contains(string(mergedRaw), "state/vault.db") {
		t.Fatalf("stale entries survived merge: %s", string(mergedRaw))
	}
	if sl := merged["statusLine"].(map[string]any); sl["command"] != "/Users/test/.claude/bin/claude-code statusline" {
		t.Fatalf("merged statusLine = %+v", sl)
	}
}

func TestReadAndApplyAgyAppPreset(t *testing.T) {
	cfg := []byte(`{
		"userSettings": {
			"permissionPreset": "AGENT_PERMISSION_PRESET_TURBO",
			"enableTerminalSandbox": false,
			"nonWorkspaceFileAccessPolicy": "AGENT_SETTING_POLICY_ALLOW",
			"globalPermissionGrants": {
				"allow": ["command(make install)", "command(echo hi\necho bye)", "read_file(/tmp/a)"],
				"ask": ["write_file(/etc/hosts)"],
				"deny": ["command(rm -rf /tmp/secret)"]
			}
		}
	}`)
	app, ok := ReadAgyAppSettings(cfg)
	if !ok || app.PermissionPreset != "AGENT_PERMISSION_PRESET_TURBO" {
		t.Fatalf("ReadAgyAppSettings = %+v, %v", app, ok)
	}
	mapped, err := MapClaudeToAgySettings([]byte(sampleClaudeSettingsJSON), "/Users/test", "/Users/test/.claude/bin/claude-code")
	if err != nil {
		t.Fatalf("MapClaudeToAgySettings: %v", err)
	}
	ApplyAgyAppPreset(mapped, app, true)
	CompactAgyOverlay(mapped)
	if mapped["toolPermission"] != "always-proceed" || mapped["allowNonWorkspaceAccess"] != true {
		t.Fatalf("turbo overlay = %+v", mapped)
	}
	if _, has := mapped["enableTerminalSandbox"]; has {
		t.Fatalf("default false enableTerminalSandbox should be compacted: %+v", mapped)
	}
	if _, hasCS := mapped["colorScheme"]; hasCS {
		t.Fatalf("default terminal colorScheme should be compacted: %+v", mapped)
	}
	perms := mapped["permissions"].(map[string]any)
	allow := perms["allow"].([]string)
	if !slices.Contains(allow, "command(make install)") || slices.Contains(allow, "command(echo hi\necho bye)") {
		t.Fatalf("allow grants = %v", allow)
	}
	if !slices.Contains(perms["deny"].([]string), "command(rm -rf /tmp/secret)") {
		t.Fatalf("deny grants = %v", perms["deny"])
	}
	if !slices.Contains(perms["ask"].([]string), "write_file(/etc/hosts)") {
		t.Fatalf("ask grants = %v", perms["ask"])
	}
}

func TestMergeAgySettingsSwitchesPresetCleanly(t *testing.T) {
	sandbox := true
	review := AgyAppSettings{
		PermissionPreset:             "AGENT_PERMISSION_PRESET_REQUEST_REVIEW",
		EnableTerminalSandbox:        &sandbox,
		NonWorkspaceFileAccessPolicy: "AGENT_SETTING_POLICY_DENY",
	}
	mapped := map[string]any{"permissions": map[string]any{}}
	ApplyAgyAppPreset(mapped, review, false)
	existing := []byte(`{"toolPermission": "always-proceed", "allowNonWorkspaceAccess": true}`)
	out, err := MergeAgySettings(existing, mapped)
	if err != nil {
		t.Fatalf("MergeAgySettings: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, hasTP := doc["toolPermission"]; hasTP {
		t.Fatalf("request-review should omit default toolPermission: %+v", doc)
	}
	if _, hasNW := doc["allowNonWorkspaceAccess"]; hasNW {
		t.Fatalf("DENY policy should omit default false allowNonWorkspaceAccess: %+v", doc)
	}
	if doc["enableTerminalSandbox"] != true || doc["agentMode"] != "" {
		t.Fatalf("unexpected review fields: %+v", doc)
	}
}
