package vendorcfg

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestCopilotAppSettingsAndFlags(t *testing.T) {
	raw := []byte(`{"defaultPermissionMode":"allow-all","deniedUrls":["bad.test"]}`)
	app, ok := ReadCopilotAppSettings(raw, "")
	if !ok || !app.IsAllowAll() || !slices.Contains(app.DeniedURLs, "bad.test") {
		t.Fatalf("ReadCopilotAppSettings = %+v, %v", app, ok)
	}
	blocked, _ := ReadCopilotAppSettings([]byte(`{"defaultPermissionMode":"allow-all","permissions":{"disableBypassPermissionsMode":"disable"}}`), "true")
	if blocked.IsAllowAll() {
		t.Fatalf("disableBypassPermissionsMode must block IsAllowAll: %+v", blocked)
	}
	flags, err := MapClaudeToCopilotFlags([]byte(sampleClaudeSettingsJSON), app, "/Users/test", nil, false)
	if err != nil {
		t.Fatalf("MapClaudeToCopilotFlags: %v", err)
	}
	if !containsFlagPair(flags, "--deny-tool", "shell(sudo:*)") || slices.Contains(flags, "--allow-tool") {
		t.Fatalf("allow-all copilot flags should keep denies and skip redundant allows: %v", flags)
	}
	manualFlags, err := MapClaudeToCopilotFlags([]byte(sampleClaudeSettingsJSON), CopilotAppSettings{}, "/Users/test", nil, false)
	if err != nil || !containsFlagPair(manualFlags, "--allow-tool", "harness") || !containsFlagPair(manualFlags, "--allow-tool", "write") {
		t.Fatalf("manual copilot flags = %v, err=%v", manualFlags, err)
	}
}

func TestSpliceCopilotSafetyBaseline(t *testing.T) {
	existing := []byte(`{"defaultPermissionMode":"allow-all","model":"gpt-6.1-sol"}`)
	claude := []byte(`{"permissions":{"deny":["WebFetch(evil.example.com)"]}}`)
	out, err := SpliceCopilotSafetyBaseline(existing, claude)
	if err != nil {
		t.Fatalf("SpliceCopilotSafetyBaseline: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc["includeCoAuthoredBy"] != false || doc["defaultPermissionMode"] != "allow-all" {
		t.Fatalf("baseline doc = %+v", doc)
	}
	if !slices.Contains(stringList(doc["deniedUrls"]), "evil.example.com") {
		t.Fatalf("deniedUrls = %v", doc["deniedUrls"])
	}
}

func TestCodexSettingsFlagsAndRules(t *testing.T) {
	tomlRaw := []byte("approval_policy = \"never\"\nsandbox_mode = \"danger-full-access\"\n[shell_environment_policy]\ninherit = \"core\"\n")
	app, ok := ReadCodexAppSettings(tomlRaw)
	if !ok || !app.IsBypass() || app.ShellEnvInherit != "core" {
		t.Fatalf("ReadCodexAppSettings = %+v, %v", app, ok)
	}
	flags, err := MapClaudeToCodexFlags([]byte(sampleClaudeSettingsJSON), app, "off", nil)
	if err != nil {
		t.Fatalf("MapClaudeToCodexFlags: %v", err)
	}
	if !containsFlagPair(flags, "-c", `shell_environment_policy.set.SCAN_GATE="off"`) {
		t.Fatalf("codex flags = %v", flags)
	}
	rules, err := RenderCodexHarnessRules([]byte(`{"permissions":{"deny":["Bash(sudo:*)","Bash(rm -rf /)","Bash(git commit *Co-Authored*)"],"ask":["Bash(git push:*)"]}}`))
	if err != nil {
		t.Fatalf("RenderCodexHarnessRules: %v", err)
	}
	text := string(rules)
	if !HasSyncProvenance(rules) || !strings.Contains(text, `prefix_rule(pattern = ["sudo"], decision = "forbidden")`) ||
		!strings.Contains(text, `prefix_rule(pattern = ["git", "push"], decision = "prompt")`) || strings.Contains(text, "Co-Authored") {
		t.Fatalf("rendered codex rules:\n%s", text)
	}
}

func TestOpencodeSettingsAndOverlay(t *testing.T) {
	jsonc := []byte("// user config\n{\"permission\":\"allow\"}\n")
	app, ok := ReadOpencodeAppSettings(jsonc, "", "")
	if !ok || !app.AutoApprove {
		t.Fatalf("ReadOpencodeAppSettings = %+v, %v", app, ok)
	}
	rules, err := MapClaudeToOpencodePermissions([]byte(sampleClaudeSettingsJSON), "/Users/test")
	if err != nil || len(rules) == 0 {
		t.Fatalf("MapClaudeToOpencodePermissions = %+v, err=%v", rules, err)
	}
	// Last-match-wins: deny rules must trail allow rules.
	if rules[len(rules)-1].Effect != "deny" || rules[0].Effect != "allow" {
		t.Fatalf("unexpected OpenCode rule precedence order: %+v", rules)
	}
	merged, err := MergeOpencodeConfigOverlay(`{"model":"claude-code/m"}`, rules)
	if err != nil || !strings.Contains(merged, `"permissions"`) || !strings.Contains(merged, `"model":"claude-code/m"`) {
		t.Fatalf("MergeOpencodeConfigOverlay = %s, err=%v", merged, err)
	}
}
