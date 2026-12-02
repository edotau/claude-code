package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// stubAdvisor fixes configured (a source exists) and avail (also not held); the result counts availability lookups.
func stubAdvisor(t *testing.T, configured, avail bool) *int {
	t.Helper()
	calls, origA, origC := 0, advisorAvailable, advisorConfigured
	advisorAvailable = func() bool { calls++; return avail }
	advisorConfigured = func() bool { return configured }
	t.Cleanup(func() { advisorAvailable, advisorConfigured = origA, origC })
	return &calls
}

func TestApplyAdvisor(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, c := range []struct {
		name, model       string
		args              []string
		avail, proxied    bool
		want, wantLookups bool
	}{
		{"fable and a source", "fable", nil, true, true, true, true},
		{"full id", "claude-fable-5-2", nil, true, true, true, true},
		{"--advisor fable with opus", "opus", []string{"--advisor", "fable"}, true, true, true, true},
		{"--advisor=fable with argon", "databricks-gemini-4-argon", []string{"--advisor=fable"}, true, true, true, true},
		{"--advisor after -- ignored", "opus", []string{"--", "--advisor", "fable"}, true, true, false, false},
		{"fable, none available", "fable", nil, false, true, false, true},
		{"other model", "opus", nil, true, true, false, false},
		{"no --model", "", nil, true, true, false, false},
		{"not proxied", "fable", nil, true, false, false, false},
	} {
		calls := stubAdvisor(t, c.avail, c.avail)
		plan := agent.Plan{Argv: []string{"--settings", `{"a":1}`}, Set: map[string]string{proc.EnvAnthropicCustomHeaders: "X-A: b"}}
		if err := applyAdvisor(&plan, advisorLaunch{agent.LaunchOptions{Model: c.model}, c.proxied, c.args}); err != nil {
			t.Fatal(err)
		}
		layer, hdr := plan.Argv[1], plan.Set[proc.EnvAnthropicCustomHeaders]
		if got := strings.Contains(layer, `"advisorModel"`); got != c.want {
			t.Errorf("%s: advisorModel in layer = %v: %s", c.name, got, layer)
		}
		if got := strings.Contains(hdr, "X-Claude-Code-Advisor: claude-fable-"); got != c.want || !strings.HasPrefix(hdr, "X-A: b") {
			t.Errorf("%s: session mark = %v: %q", c.name, got, hdr)
		}
		if (*calls > 0) != c.wantLookups {
			t.Errorf("%s: availability lookups = %d, want lookups %v", c.name, *calls, c.wantLookups)
		}
	}
}

func TestDropUnavailableAdvisor(t *testing.T) {
	const body = "{\n  \"theme\": \"dark\",\n  \"advisorModel\": \"fable\",\n  \"model\": \"opus\"\n}\n"
	for _, c := range []struct {
		name, body         string
		configured, direct bool
		dropped            bool
	}{
		{"line present, none configured", body, false, false, true},
		{"line present, configured (held or not)", body, true, false, false},
		{"line present, direct launch", body, false, true, false},
		{"line absent", "{\n  \"theme\": \"dark\"\n}\n", false, false, false},
		{"not fable", strings.Replace(body, `"fable"`, `"opus"`, 1), false, false, false},
	} {
		dir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		file := filepath.Join(dir, "settings.json")
		if err := os.WriteFile(file, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		stubAdvisor(t, c.configured, false) // a hold (available=false) never removes the line
		plan := agent.Plan{Set: map[string]string{ProxyKeyEnv: "tok"}}
		if c.direct {
			plan.Set = map[string]string{}
		}
		dropUnavailableAdvisor(plan)
		got, _ := os.ReadFile(file)
		if want := c.body; c.dropped {
			want = strings.Replace(c.body, "  \"advisorModel\": \"fable\",\n", "", 1)
			if string(got) != want {
				t.Errorf("%s: file = %q, want only the advisorModel line gone", c.name, got)
			}
			if n := backupCount(dir); n != 1 {
				t.Errorf("%s: %d backups under %s, want 1", c.name, n, dir)
			}
		} else if string(got) != want {
			t.Errorf("%s: file changed: %q", c.name, got)
		}
	}
}

func backupCount(dir string) (n int) {
	_ = filepath.WalkDir(filepath.Join(dir, "state", "harness", "backups"), func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// A file-backed --settings layer on a plan with no env map still gets the advisor, and the file is rewritten.
func TestApplyAdvisorFileBackedLayer(t *testing.T) {
	stubAdvisor(t, true, true)
	path := filepath.Join(t.TempDir(), "overlay.json")
	plan := agent.Plan{Argv: []string{"--settings", path}, Files: []agent.LaunchFile{{Path: path, Data: []byte(`{"a":1}`)}}}
	if err := applyAdvisor(&plan, advisorLaunch{agent.LaunchOptions{Model: "fable"}, true, nil}); err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 1 || !strings.Contains(string(plan.Files[0].Data), `"advisorModel"`) || plan.Argv[1] != plan.Files[0].Path {
		t.Errorf("file layer = %+v argv %v", plan.Files, plan.Argv)
	}
	if !strings.Contains(plan.Set[proc.EnvAnthropicCustomHeaders], "X-Claude-Code-Advisor") {
		t.Errorf("mark missing: %v", plan.Set)
	}
}
