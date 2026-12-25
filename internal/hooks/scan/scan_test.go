package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
)

func writeTempJSON(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func envLookup(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

// addsDeny is a settings.json that carries one deny row the fixtures do not have, which the guard asks about.
const addsDeny = `{"permissions":{"deny":["Bash(sudo:*)","Bash(new:*)"]}}`

func setupTurboFixture(t *testing.T) (dir, turboCfg string, gateEdit, sudoCall event.HookInput) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{"permissions":{"deny":["Bash(sudo:*)"],"ask":["Edit(~/secret.txt)"]}}`))
	turboCfg = writeTempJSON(t, dir, "config.json", `{
		"userSettings": {
			"permissionPreset": "AGENT_PERMISSION_PRESET_TURBO",
			"globalPermissionGrants": {"ask": ["write_file(/etc/hosts)"], "deny": ["read_file(/private/secrets)"]}
		}
	}`)
	gateEdit = event.HookInput{
		Event: event.PreToolUse, ToolName: "write_file",
		ToolInput: map[string]any{"Path": filepath.Join(dir, "settings.json"), "Content": addsDeny},
	}
	sudoCall = event.HookInput{
		Event: event.PreToolUse, ToolName: "run_command",
		ToolInput: map[string]any{"CommandLine": "sudo ls"},
	}
	return dir, turboCfg, gateEdit, sudoCall
}

func TestScanGateModesAndAliases(t *testing.T) {
	dir, turboCfg, gateEdit, sudoCall := setupTurboFixture(t)
	cases := []struct {
		name      string
		envVal    string
		call      event.HookInput
		wantVerd  event.PermissionVerdict
		wantGate  string
		wantForce bool
	}{
		{"off skips gate edit", "off", gateEdit, "", OffGate, false},
		{"0 alias skips deny", "0", sudoCall, "", OffGate, false},
		{"auto+turbo relaxes guard ask", "auto", gateEdit, event.VerdictAllow, DefaultGate, false},
		{"auto+turbo keeps settings deny", "", sudoCall, event.VerdictDeny, DefaultGate, false},
		{"on enforces guard ask", "on", gateEdit, event.VerdictAsk, ClassicGate, false},
		{"default-gate alias enforces ask", "default-gate", gateEdit, event.VerdictAsk, ClassicGate, false},
		{"strict sets ForceAsk", "strict", gateEdit, event.VerdictAsk, StrictGate, true},
		{"force-ask alias sets ForceAsk", "force-ask", gateEdit, event.VerdictAsk, StrictGate, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Options{
				ConfigDir: dir, Agent: "gemini", GeminiConfigPath: turboCfg,
				Getenv: envLookup(map[string]string{event.ScanGateEnv: tc.envVal}),
			})
			got, err := s.Scan(context.Background(), tc.call)
			if err != nil {
				t.Fatalf("Scan error: %v", err)
			}
			if got.Verdict != tc.wantVerd || got.Gate != tc.wantGate || got.ForceAsk != tc.wantForce {
				t.Fatalf("Scan = %+v, want verdict=%q gate=%q forceAsk=%v", got, tc.wantVerd, tc.wantGate, tc.wantForce)
			}
		})
	}
}

func TestAutoModeHonorsRequestReviewAndExplicitAntigravityAsks(t *testing.T) {
	dir, turboCfg, gateEdit, _ := setupTurboFixture(t)
	reviewCfg := writeTempJSON(t, dir, "review.json", `{"userSettings":{"permissionPreset":"AGENT_PERMISSION_PRESET_REQUEST_REVIEW"}}`)

	turboScan := New(Options{ConfigDir: dir, Agent: "gemini", GeminiConfigPath: turboCfg, Getenv: envLookup(nil)})
	got, err := turboScan.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "write_file", ToolInput: map[string]any{"Path": "/etc/hosts"},
	})
	if err != nil || got.Verdict != event.VerdictAsk || !strings.Contains(got.Reason, "globalPermissionGrants.ask") {
		t.Fatalf("explicit Antigravity ask under Turbo = %+v, err=%v", got, err)
	}
	got, err = turboScan.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "edit_file", ToolInput: map[string]any{"Path": "/private/secrets/key.pem"},
	})
	if err != nil || got.Verdict != event.VerdictDeny {
		t.Fatalf("implicit read_file deny on write = %+v, err=%v", got, err)
	}

	reviewScan := New(Options{ConfigDir: dir, Agent: "gemini", GeminiConfigPath: reviewCfg, Getenv: envLookup(nil)})
	got, err = reviewScan.Scan(context.Background(), gateEdit)
	if err != nil || got.Verdict != event.VerdictAsk || got.ForceAsk {
		t.Fatalf("request-review guard ask = %+v, err=%v", got, err)
	}
}

func TestAntigravityFileAndCommandRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{}`))
	cfg := writeTempJSON(t, dir, "config.json", `{
		"userSettings": {
			"permissionPreset": "AGENT_PERMISSION_PRESET_AUTO",
			"globalPermissionGrants": {
				"allow": ["write_file(/work/proj)", "command(git status)"],
				"deny": ["command(regex:^pytest\\b)"]
			}
		}
	}`)
	s := New(Options{ConfigDir: dir, Agent: "gemini", GeminiConfigPath: cfg, Getenv: envLookup(nil)})

	got, err := s.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "read_file", ToolInput: map[string]any{"Path": "/work/proj/sub/main.go"},
	})
	if err != nil || got.Verdict != event.VerdictAllow || got.Rule != "write_file(/work/proj)" {
		t.Fatalf("implicit write_file allow on read = %+v, err=%v", got, err)
	}
	got, err = s.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "run_command", ToolInput: map[string]any{"CommandLine": "pytest -q"},
	})
	if err != nil || got.Verdict != event.VerdictDeny || got.Rule != "command(regex:^pytest\\b)" {
		t.Fatalf("regex command deny = %+v, err=%v", got, err)
	}
}

func TestAntigravityURLAndMCPRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{}`))
	cfg := writeTempJSON(t, dir, "config.json", `{
		"userSettings": {
			"permissionPreset": "AGENT_PERMISSION_PRESET_AUTO",
			"globalPermissionGrants": {
				"allow": ["mcp(harness/*)"],
				"deny": ["read_url(evil.example.com)", "mcp(danger/wipe)"]
			}
		}
	}`)
	s := New(Options{ConfigDir: dir, Agent: "gemini", GeminiConfigPath: cfg, Getenv: envLookup(nil)})

	got, err := s.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "WebFetch", ToolInput: map[string]any{"url": "https://api.evil.example.com/v1"},
	})
	if err != nil || got.Verdict != event.VerdictDeny {
		t.Fatalf("read_url deny = %+v, err=%v", got, err)
	}
	got, err = s.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "call_mcp_tool", ToolInput: map[string]any{"ServerName": "danger", "ToolName": "wipe"},
	})
	if err != nil || got.Verdict != event.VerdictDeny || got.Rule != "mcp(danger/wipe)" {
		t.Fatalf("mcp deny = %+v, err=%v", got, err)
	}
	got, err = s.Scan(context.Background(), event.HookInput{
		Event: event.PreToolUse, ToolName: "call_mcp_tool", ToolInput: map[string]any{"ServerName": "harness", "ToolName": "graph_slice"},
	})
	if err != nil || got.Verdict != event.VerdictAllow || got.Rule != "mcp(harness/*)" {
		t.Fatalf("mcp allow = %+v, err=%v", got, err)
	}
}

func TestCopilotPolicyAndRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{"permissions":{"deny":["Bash(sudo:*)"]}}`))
	cpHome := t.TempDir()
	writeTempJSON(t, cpHome, "settings.json", `{"defaultPermissionMode":"allow-all","deniedUrls":["evil.test"]}`)
	s := New(Options{ConfigDir: dir, Agent: "copilot", CopilotHome: cpHome, Getenv: envLookup(nil)})

	gateEdit := event.HookInput{
		Event: event.PreToolUse, ToolName: "create",
		ToolInput: map[string]any{"Path": filepath.Join(dir, "settings.json"), "file_text": addsDeny},
	}
	if got, err := s.Scan(context.Background(), gateEdit); err != nil || got.Verdict != event.VerdictAllow {
		t.Fatalf("copilot allow-all guard edit = %+v, err=%v", got, err)
	}
	urlCall := event.HookInput{Event: event.PreToolUse, ToolName: "WebFetch", ToolInput: map[string]any{"url": "https://evil.test/x"}}
	if got, err := s.Scan(context.Background(), urlCall); err != nil || got.Verdict != event.VerdictDeny {
		t.Fatalf("copilot deniedUrls = %+v, err=%v", got, err)
	}
	writeTempJSON(t, cpHome, "settings.json", `{"defaultPermissionMode":"allow-all","permissions":{"disableBypassPermissionsMode":"disable"}}`)
	if got, err := s.Scan(context.Background(), gateEdit); err != nil || got.Verdict != event.VerdictAsk {
		t.Fatalf("copilot disabled bypass should ask = %+v, err=%v", got, err)
	}
}

func TestCodexPolicyAndStarlarkRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{}`))
	cxHome := t.TempDir()
	writeTempJSON(t, cxHome, "config.toml", "approval_policy = \"never\"\nsandbox_mode = \"danger-full-access\"\n")
	if err := os.MkdirAll(filepath.Join(cxHome, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTempJSON(t, filepath.Join(cxHome, "rules"), "user.rules",
		"prefix_rule(pattern = [\"git\", \"push\"], decision = \"prompt\")\nprefix_rule(pattern = [\"rm\", \"-rf\", \"/\"], decision = \"forbidden\")\n")
	s := New(Options{ConfigDir: dir, Agent: "codex", CodexHome: cxHome, Getenv: envLookup(nil)})

	patch := event.HookInput{
		Event: event.PreToolUse, ToolName: "apply_patch",
		ToolInput: map[string]any{"command": "*** Begin Patch\n*** Update File: " + filepath.Join(dir, "internal/hooks/scan/source.go") + "\n@@\n-a\n+b\n*** End Patch"},
	}
	if got, err := s.Scan(context.Background(), patch); err != nil || got.Verdict != event.VerdictAllow {
		t.Fatalf("codex approval_policy=never apply_patch = %+v, err=%v", got, err)
	}
	push := event.HookInput{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "git push origin main"}}
	if got, err := s.Scan(context.Background(), push); err != nil || got.Verdict != event.VerdictAsk {
		t.Fatalf("codex explicit prompt rule = %+v, err=%v", got, err)
	}
	rmCall := event.HookInput{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "rm -rf /"}}
	if got, err := s.Scan(context.Background(), rmCall); err != nil || got.Verdict != event.VerdictDeny {
		t.Fatalf("codex forbidden rule = %+v, err=%v", got, err)
	}
}

func TestOpencodePolicyAndRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(assets.SettingsEnv, writeTempJSON(t, dir, "settings.json", `{}`))
	ocDir := t.TempDir()
	writeTempJSON(t, ocDir, "opencode.jsonc", "// user opencode config\n{\"permissions\":[{\"action\":\"bash\",\"resource\":\"sudo *\",\"effect\":\"deny\"},{\"action\":\"edit\",\"resource\":\"/etc/hosts\",\"effect\":\"ask\"}]}\n")
	s := New(Options{
		ConfigDir: dir, Agent: "opencode", OpencodeConfigDir: ocDir,
		Getenv: envLookup(map[string]string{"OPENCODE_AUTO_APPROVE": "1"}),
	})
	gateEdit := event.HookInput{
		Event: event.PreToolUse, ToolName: "edit",
		ToolInput: map[string]any{"filePath": filepath.Join(dir, "settings.json"), "content": addsDeny},
	}
	if got, err := s.Scan(context.Background(), gateEdit); err != nil || got.Verdict != event.VerdictAllow {
		t.Fatalf("opencode --auto guard edit = %+v, err=%v", got, err)
	}
	hostsEdit := event.HookInput{Event: event.PreToolUse, ToolName: "edit", ToolInput: map[string]any{"filePath": "/etc/hosts"}}
	if got, err := s.Scan(context.Background(), hostsEdit); err != nil || got.Verdict != event.VerdictAsk {
		t.Fatalf("opencode explicit user ask = %+v, err=%v", got, err)
	}
	sudoCall := event.HookInput{Event: event.PreToolUse, ToolName: "bash", ToolInput: map[string]any{"command": "sudo ls"}}
	if got, err := s.Scan(context.Background(), sudoCall); err != nil || got.Verdict != event.VerdictDeny {
		t.Fatalf("opencode deny rule = %+v, err=%v", got, err)
	}
}
