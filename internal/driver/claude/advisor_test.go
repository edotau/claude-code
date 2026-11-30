package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func stubAdvisor(t *testing.T, avail bool) *int {
	t.Helper()
	calls, orig := 0, advisorAvailable
	advisorAvailable = func() bool { calls++; return avail }
	t.Cleanup(func() { advisorAvailable = orig })
	return &calls
}

func TestApplyAdvisor(t *testing.T) {
	for _, c := range []struct {
		name, model       string
		avail, proxied    bool
		want, wantLookups bool
	}{
		{"fable and a source", "fable", true, true, true, true},
		{"full id", "claude-fable-5-2", true, true, true, true},
		{"fable, none available", "fable", false, true, false, true},
		{"other model", "opus", true, true, false, false},
		{"no --model", "", true, true, false, false},
		{"not proxied", "fable", true, false, false, false},
	} {
		calls := stubAdvisor(t, c.avail)
		plan := agent.Plan{Argv: []string{"--settings", `{"a":1}`}, Set: map[string]string{proc.EnvAnthropicCustomHeaders: "X-A: b"}}
		if err := applyAdvisor(&plan, advisorLaunch{agent.LaunchOptions{Model: c.model}, c.proxied}); err != nil {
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
		name, body string
		avail      bool
		dropped    bool
	}{
		{"line present, none available", body, false, true},
		{"line present, available", body, true, false},
		{"line absent", "{\n  \"theme\": \"dark\"\n}\n", false, false},
		{"not fable", strings.Replace(body, `"fable"`, `"opus"`, 1), false, false},
	} {
		dir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		file := filepath.Join(dir, "settings.json")
		if err := os.WriteFile(file, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		stubAdvisor(t, c.avail)
		dropUnavailableAdvisor()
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
