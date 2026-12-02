package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchSettingsWebTavilyHookOnEveryLaunch(t *testing.T) {
	for _, databricks := range []bool{true, false} {
		doc, err := LaunchSettings(databricks, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		hooks, _ := doc["hooks"].(map[string]any)
		entries, _ := hooks[EventPostToolUse].([]any)
		if len(entries) != 1 || entries[0].(map[string]any)["matcher"] != "WebFetch|WebSearch" {
			t.Errorf("databricks=%v: PostToolUse entries = %v", databricks, entries)
		}
		pre, _ := hooks[EventPreToolUse].([]any)
		if len(pre) != 1 || pre[0].(map[string]any)["matcher"] != "MultiEdit|Write|Edit|NotebookEdit" {
			t.Errorf("databricks=%v: PreToolUse entries = %v, want the safety-claude-edit gate", databricks, pre)
		}
	}
}

// The template's allow list rides every launch, whether or not a user permissions block replaces the template's.
func TestLaunchSettingsCarriesTemplateAllows(t *testing.T) {
	cases := []struct {
		name     string
		user     string
		wantOnly bool // the permissions block is only the allow rules (user block present)
	}{
		{"user permissions block", `{"permissions":{"deny":["Bash(rm *)"]}}`, true},
		{"no user permissions", `{}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Chdir(t.TempDir())
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(c.user), 0o600); err != nil {
				t.Fatal(err)
			}
			doc, err := LaunchSettings(false, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			perms, _ := doc["permissions"].(map[string]any)
			allow, _ := perms["allow"].([]any)
			found := false
			for _, a := range allow {
				found = found || a == "Bash(claude-code *)"
			}
			if !found {
				t.Fatalf("launch layer allow = %v, want the template's rules", allow)
			}
			if c.wantOnly && len(perms) != 1 {
				t.Errorf("permissions keys = %v, want only allow", perms)
			}
		})
	}
}

// The mods path follows the config dir; a dir under home is written with ~, so the value matches across machines.
func TestPluginDirsFollowConfigDir(t *testing.T) {
	home := t.TempDir() // a home of its own, so a TMPDIR under the real home cannot abbreviate the other dir
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sep := string(filepath.ListSeparator)
	for dir, want := range map[string]string{
		filepath.Join(home, ".claude"):          filepath.Join("~", ".claude", "mods", "slash-usage"),
		filepath.Join(t.TempDir(), "elsewhere"): "",
	} {
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		first, _, _ := strings.Cut(PluginDirs(), sep)
		if want == "" {
			want = filepath.Join(dir, "mods", "slash-usage")
		}
		if first != want {
			t.Errorf("config dir %s: first plugin dir = %s, want %s", dir, first, want)
		}
		seeded := []byte(`{"env":{"` + PluginDirsEnv + `":"` + seededPluginDirs + `"}}`)
		if got, _ := missingTemplateKeys([]byte(`{}`), seeded)["env"].(map[string]any); got[PluginDirsEnv] != PluginDirs() {
			t.Errorf("config dir %s: a seeded old default kept %v, want %s", dir, got[PluginDirsEnv], PluginDirs())
		}
	}
}
