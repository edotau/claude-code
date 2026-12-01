package settings

import (
	"strings"
	"testing"
)

func TestLaunchSettingsOverlay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		databricks bool
		wantRC     bool
	}{{"anthropic", false, false}, {"databricks", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := LaunchSettings(tc.databricks, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			auto, ok := doc["autoMode"].(map[string]any)
			if !ok || len(auto) == 0 {
				t.Fatalf("autoMode layer missing: %v", doc)
			}
			rc, has := doc["remoteControlAtStartup"]
			if has != tc.wantRC || (has && rc != false) {
				t.Fatalf("remoteControlAtStartup = %v (set %v), want set %v and false", rc, has, tc.wantRC)
			}
			if off, _ := doc["disableRemoteControl"].(bool); off != tc.databricks {
				t.Fatalf("disableRemoteControl = %v, want %v", off, tc.databricks)
			}
		})
	}
}

func TestMissingTemplateEnv(t *testing.T) {
	tmpl := []byte(`{"env":{"A":"1","B":"2"}}`)
	for _, tc := range []struct{ name, user, want string }{
		{"missing", `{}`, "A,B"},
		{"user set", `{"env":{"A":"x"}}`, "B"},
	} {
		got, _ := missingTemplateKeys(tmpl, []byte(tc.user))["env"].(map[string]any)
		keys := ""
		for _, k := range []string{"A", "B"} {
			if _, ok := got[k]; ok {
				if keys != "" {
					keys += ","
				}
				keys += k
			}
		}
		if keys != tc.want || (tc.name == "missing" && got["A"] != "1") {
			t.Fatalf("%s: got %v, want keys %s", tc.name, got, tc.want)
		}
	}
}

// Owner hosts reach the classifier only through the launch layer's Environment list.
func TestLaunchSettingsNamesOwnerHosts(t *testing.T) {
	doc, err := LaunchSettings(false, "", []string{"box, box.example.ts.net, 100.64.0.9, wk"})
	if err != nil {
		t.Fatal(err)
	}
	env, _ := doc["autoMode"].(map[string]any)["environment"].([]any)
	if last, _ := env[len(env)-1].(string); !strings.Contains(last, "100.64.0.9, wk") {
		t.Fatalf("environment = %v, want the owner hosts line last", env)
	}
	plain, _ := LaunchSettings(false, "", nil)
	if got, _ := plain["autoMode"].(map[string]any)["environment"].([]any); len(got) != len(env)-1 {
		t.Fatalf("no hosts: environment has %d entries, want %d", len(got), len(env)-1)
	}
}
