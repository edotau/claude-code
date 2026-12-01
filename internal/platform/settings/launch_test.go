package settings

import "testing"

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

// The template's allow list rides every launch even when the user's own permissions block replaces the template's.
func TestLaunchSettingsCarriesTemplateAllows(t *testing.T) {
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
}
