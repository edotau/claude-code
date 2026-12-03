package hooks

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestHookMainRejectsStaleMainStamp(t *testing.T) {
	dir := t.TempDir()
	stamp := filepath.Join(dir, paths.StampFile)
	main := filepath.Join(dir, "claude-code")
	old := paths.BuildStamp
	paths.BuildStamp = "same-stamp"
	t.Cleanup(func() { paths.BuildStamp = old })
	mtime := time.Unix(1_700_000_000, 0)
	valid := fmt.Sprintf("%s %d %d\n", paths.BuildStamp, len("main"), mtime.Unix())
	for _, tc := range []struct {
		name, body, stamp string
		mtime             time.Time
		want              bool
	}{
		{"matching", "main", valid, mtime, true},
		{"preserved mtime", "replacement main", valid, mtime, false},
		{"older mtime", "main", valid, mtime.Add(-time.Hour), false},
		{"newer mtime", "main", valid, mtime.Add(time.Hour), false},
		{"legacy", "main", paths.BuildStamp, mtime, false},
		{"wrong build", "main", "other " + valid, mtime, false},
		{"malformed", "main", paths.BuildStamp + " size mtime", mtime, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(main, []byte(tc.body), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(main, tc.mtime, tc.mtime); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stamp, []byte(tc.stamp), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := stampMatches(dir); got != tc.want {
				t.Fatalf("stampMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHookMainFallsBackWhenMainCannotExecute(t *testing.T) {
	main := filepath.Join(t.TempDir(), "claude-code")
	if err := os.WriteFile(main, []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := core.MainSibling
	core.MainSibling = func() (string, bool) { return main, true }
	t.Cleanup(func() { core.MainSibling = old })
	if got := Main([]string{paths.HookBinaryName, "PreToolUse", "--phase69-probe"}); got != 1 {
		t.Fatalf("failed hand-over returned %d, want local unknown-module exit 1", got)
	}
}

var hookdBuild struct {
	once sync.Once
	path string
	err  error
}

// hookdBinary builds cmd/harness-hook once per process into a dir that outlives each sub-benchmark.
func hookdBinary() (string, error) {
	hookdBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "hookd-bench-")
		if err != nil {
			hookdBuild.err = err
			return
		}
		out := filepath.Join(dir, ".hookd")
		cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./cmd/harness-hook")
		cmd.Dir = filepath.Join("..", "..")
		if msg, err := cmd.CombinedOutput(); err != nil {
			hookdBuild.err = fmt.Errorf("%w: %s", err, msg)
			return
		}
		hookdBuild.path = out
	})
	return hookdBuild.path, hookdBuild.err
}

// hookdEnv isolates config and home, turns hook telemetry off (HARNESS_HOOK_TELEMETRY) and keeps the network out.
func hookdEnv(b *testing.B) []string {
	cfg, home := b.TempDir(), b.TempDir()
	if err := os.WriteFile(filepath.Join(cfg, "settings.json"), []byte("{}\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	return []string{
		"CLAUDE_CONFIG_DIR=" + cfg, "HOME=" + home, "PATH=" + os.Getenv("PATH"),
		"HARNESS_HOOK_TELEMETRY=off", "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1",
	}
}

// BenchmarkHookdExec times a full hook process (exec, runtime start, bind, emit) against in-process RunArgs.
func BenchmarkHookdExec(b *testing.B) {
	if testing.Short() {
		b.Skip("builds and execs the hook binary")
	}
	bin, err := hookdBinary()
	if err != nil {
		b.Skipf("hook binary build failed: %v", err)
	}
	env := hookdEnv(b)
	payloads := []struct{ event, payload string }{
		{"PreToolUse", `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`},
		{"PostToolUse", `{"session_id":"s1","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"tool_response":{"stdout":"a\n"}}`},
		{"UserPromptSubmit", `{"session_id":"s1","hook_event_name":"UserPromptSubmit","prompt":"hello"}`},
	}
	for _, p := range payloads {
		b.Run("exec/"+p.event, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				cmd := exec.Command(bin, p.event)
				cmd.Env, cmd.Stdin = env, strings.NewReader(p.payload)
				if err := cmd.Run(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("inproc/"+p.event, func(b *testing.B) {
			for _, kv := range env {
				k, v, _ := strings.Cut(kv, "=")
				b.Setenv(k, v)
			}
			b.ReportAllocs()
			for b.Loop() {
				var errw bytes.Buffer
				RunArgs(p.event, nil, strings.NewReader(p.payload), io.Discard, &errw)
			}
		})
	}
}
