package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/route"

	"github.com/edotau/claude-code/internal/agent/wire"
)

// The remote command line is run by a real sh against a stub binary that prints its argv, one NUL-terminated word each.
func TestRemoteArgvSurvivesHostileValues(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")
	stub := filepath.Join(dir, "cc stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostile := []string{"a'b", `a"b`, "$(touch " + marker + ")", "`touch " + marker + "`", "x; touch " + marker, "l1\nl2 'q' \\", "-oProxyCommand=x", "tab\there"}
	t.Setenv(route.OverlayVar, "")
	t.Setenv("AGENT_ERROR_FALLBACK", "")
	t.Setenv("CODEMODE", "")
	req := RunOptions{Model: hostile[0], Provider: hostile[1], Effort: "high", SessionID: hostile[3], SystemPrompt: hostile[4],
		AppendSystemPrompt: hostile[5], OutputSchema: hostile[6], WorkDir: "/w/" + hostile[7], Env: []string{"K=" + hostile[0] + hostile[5]},
		Timeout: time.Minute, Tools: true}
	argv, err := remoteArgv("devhost", stub, "codex", "", req)
	if err != nil {
		t.Fatal(err)
	}
	if got := argv[len(argv)-3:]; got[0] != "--" || got[1] != "devhost" {
		t.Fatalf("host must follow --, got %q", got)
	}
	out, err := exec.Command("sh", "-c", argv[len(argv)-1]).Output()
	if err != nil {
		t.Fatalf("remote line failed: %v", err)
	}
	wantOverlay := `{"schema":2,"agent":"codex","tools":true,"systemPrompt":"x; touch ` + marker +
		`","appendSystemPrompt":"l1\nl2 'q' \\","outputSchema":"-oProxyCommand=x","timeout":"1m0s","model":"a'b","effort":"high","fallback":"none","maxChildren":8,"maxTreeTokens":20000000,"maxDepth":5}`
	want := []string{"agents", "ask", "--format", "stream-json", "--stdin-framed", "--profile", hostile[1],
		"--overlay", wantOverlay, "--session", hostile[3], "--workdir", "/w/" + hostile[7], "--env", "K=" + hostile[0] + hostile[5]}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); !slices.Equal(got, want) {
		t.Fatalf("argv mangled:\n got %q\nwant %q", got, want)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a hostile value executed on the remote")
	}
	if strings.Contains(strings.Join(argv, " "), "ask") {
		t.Fatal("the ssh argv leaks the plain command line instead of the encoded one")
	}
}

func TestRemoteArgvRefusals(t *testing.T) {
	for _, host := range []string{"-oProxyCommand=x", "", "a b", "h\n"} {
		if _, err := remoteArgv(host, "claude-code", "codex", "", RunOptions{}); err == nil {
			t.Errorf("host %q accepted", host)
		}
	}
	if _, err := remoteArgv("h", "claude-code", "codex", "", RunOptions{Model: "a\x00b"}); err == nil {
		t.Error("NUL value accepted")
	}
	if _, err := remoteArgv("h", "bin\nx", "codex", "", RunOptions{}); err == nil {
		t.Error("newline in remote bin accepted")
	}
}

// fakeSSH puts an `ssh` script with the given body on PATH, in hermetic config dirs.
func fakeSSH(t *testing.T, body string) {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	setConfigDir(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// handTimer is a watchdog the test drives: it counts Resets and fires only when told to.
type handTimer struct {
	mu     sync.Mutex
	resets int
	f      func()
}

func (h *handTimer) Reset(time.Duration) bool {
	h.mu.Lock()
	h.resets++
	h.mu.Unlock()
	return true
}
func (h *handTimer) Stop() bool { return true }
func (h *handTimer) count() int { h.mu.Lock(); defer h.mu.Unlock(); return h.resets }
func (h *handTimer) fire()      { h.mu.Lock(); f := h.f; h.mu.Unlock(); f() }

// swapIdleTimer installs a handTimer for the test and returns it.
func swapIdleTimer(t *testing.T) *handTimer {
	h := &handTimer{}
	orig := newIdleTimer
	newIdleTimer = func(_ time.Duration, f func()) idleTimer { h.mu.Lock(); h.f = f; h.mu.Unlock(); return h }
	t.Cleanup(func() { newIdleTimer = orig })
	return h
}

// Every remote line resets the watchdog, so an active remote is never cut off; a silent one is once the watchdog fires.
func TestRemoteRunDeadlineIsPerActivityNotWholeRun(t *testing.T) {
	h := swapIdleTimer(t)
	req := RunOptions{Prompt: "p", Timeout: time.Minute}
	r := newRemoteEngine("codex", "fakehost", "claude-code", "")

	fakeSSH(t, "for i in 1 2 3 4 5 6 7 8; do echo 'ask: transient, retrying' >&2; done\n"+
		`printf '%s\n' '{"schema":1,"type":"result","envelope":{"status":"ok","answer":"done"}}'`+"\n")
	res, err := r.Run(context.Background(), req, wire.Discard)
	if err != nil || res.Answer != "done" {
		t.Fatalf("active remote killed: res=%+v err=%v", res, err)
	}
	if got := h.count(); got < 1 {
		t.Fatalf("watchdog never reset by remote output (%d resets): the deadline is not per-activity", got)
	}

	ready := filepath.Join(t.TempDir(), "ready")
	fakeSSH(t, "touch "+ready+"\nexec sleep 30\n")
	go func() {
		for _, err := os.Stat(ready); err != nil; _, err = os.Stat(ready) {
			time.Sleep(5 * time.Millisecond)
		}
		h.fire()
	}()
	_, err = r.Run(context.Background(), req, wire.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("silent remote: err=%v, want the watchdog deadline", err)
	}
}

// A persona rides the overlay's agent key as vendor:persona.
func TestRemoteArgvPersonaIsOneAgentValue(t *testing.T) {
	script, err := remoteScript("claude-code", "codex", "", RunOptions{Persona: &Schema{Name: "reviewer", Prompt: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, `"agent":"codex:reviewer"`) || strings.Contains(script, "--persona") || strings.Contains(script, "--agent") {
		t.Fatalf("script = %s, want agent codex:reviewer in --overlay and no --persona/--agent", script)
	}
}

// ssh's non-login shell has no harness PATH: a bare claude-code must still resolve from ~/.local/bin.
func TestRemoteScriptResolvesHarnessPath(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude-code"), []byte("#!/bin/sh\necho resolved\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script, err := remoteScript("claude-code", "codex", "", RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "resolved" {
		t.Fatalf("script %q = %q, %v; want the ~/.local/bin claude-code", script, out, err)
	}
}

// Given the default bare binary, ssh with a bare PATH finds ~/.local/bin/claude-code.

// A local absolute path must not reach the remote: its home is a different directory.
func TestRemoteHomePath(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	for in, want := range map[string]string{
		"/Users/me":          "~",
		"/Users/me/.claude":  "~/.claude",
		"/Users/me/a/../b":   "~/b",
		"/Users/mallory/x":   "/Users/mallory/x",
		"/Users/me/../other": "/Users/me/../other",
		"/srv/repo":          "/srv/repo",
		"~/.claude":          "~/.claude",
		"relative/dir":       "relative/dir",
		"":                   "",
	} {
		if got := remote.HomePath(in); got != want {
			t.Errorf("remote.HomePath(%q) = %q, want %q", in, got, want)
		}
	}
	script, err := remoteScript("/Users/me/.local/bin/claude-code", "codex", "", RunOptions{WorkDir: "/Users/me/.claude"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "/Users/me") || !strings.Contains(script, `"$HOME"/'.claude'`) {
		t.Fatalf("local home leaked into the remote script: %s", script)
	}
}

// The identity must cross to the remote: dropping it silently runs the ask under the wrong identity.
func TestRemoteScriptRelaysIdentity(t *testing.T) {
	script, err := remoteScript("claude-code", "claude", "", RunOptions{Identity: "user"})
	if err != nil || !strings.Contains(script, " --user") {
		t.Fatalf("script = %s, err = %v; want --user relayed", script, err)
	}
	if _, err := remoteScript("claude-code", "claude", "", RunOptions{Identity: "sp"}); err == nil {
		t.Fatal("sp with no profile reached the remote with no unit to carry it")
	}
	script, err = remoteScript("claude-code", "claude", "", RunOptions{Identity: "sp", Provider: "databricks"})
	if err != nil || !strings.Contains(script, `"identity":"sp"`) || strings.Contains(script, " --user") {
		t.Fatalf("script = %s, err = %v; want identity sp in the overlay unit and no --user", script, err)
	}
}

// The confinement must cross to the remote: ApplyRouteOverlay exports it as env, which ssh drops, so it ran unconfined.
func TestRemoteScriptRelaysCoworker(t *testing.T) {
	t.Setenv(route.OverlayVar, `{"provider":"databricks","profile":"dev"}`)
	t.Setenv("AGENT_ERROR_FALLBACK", "") // the ambient mode would join the document
	script, err := remoteScript("claude-code", "codex", "", RunOptions{})
	if err != nil || !strings.Contains(script, `"provider":"databricks","profile":"dev"`) {
		t.Fatalf("script = %s, err = %v; want the databricks:dev overlay relayed", script, err)
	}
}

// The effort crosses as an overlay key merged into the confinement, never as --effort.
func TestRemoteScriptRelaysEffortAsOverlayKey(t *testing.T) {
	t.Setenv(route.OverlayVar, `{"provider":"databricks","profile":"dev"}`)
	t.Setenv("AGENT_ERROR_FALLBACK", "")
	script, err := remoteScript("claude-code", "codex", "", RunOptions{Effort: "high"})
	if err != nil || strings.Contains(script, "--effort") || strings.Count(script, "--overlay") != 1 || !strings.Contains(script, `"effort":"high"`) || !strings.Contains(script, `"profile":"dev"`) {
		t.Fatalf("script = %s, err = %v; want effort merged into the one --overlay document", script, err)
	}
}

// tools and fleet cross to the remote in the overlay document.
func TestRemoteScriptRelaysToolsFlags(t *testing.T) {
	script, err := remoteScript("claude-code", "copilot", "", RunOptions{Tools: true, Fleet: true})
	if err != nil || !strings.Contains(script, `"tools":true`) || !strings.Contains(script, `"fleet":true`) || strings.Contains(script, "--read-only") {
		t.Fatalf("script = %s, err = %v; want tools and fleet in --overlay, never --read-only", script, err)
	}
}

type recSink struct{ got []wire.Event }

func (s *recSink) Emit(ev wire.Event) error { s.got = append(s.got, ev); return nil }

// A remote's progress mark counts as streamed output, so a failed remote tool-only run is not replayed.
func TestRelayCountsProgressMark(t *testing.T) {
	line := `{"schema":1,"seq":2,"type":"progress"}` + "\n"
	rec := &recSink{}
	_, streamed, err := remoteEngine{agent: "copilot"}.relay(context.Background(), strings.NewReader(line), rec, func() {}, func() {})
	if err != nil || !streamed || len(rec.got) != 1 {
		t.Fatalf("streamed=%v err=%v events=%v; want the mark relayed and counted", streamed, err, rec.got)
	}
}

func TestResultFromEnvelopeKeepsFarProxy(t *testing.T) {
	res := resultFromEnvelope(wire.Envelope{Status: wire.StatusOK, Transport: &wire.Transport{Attempts: 1, Proxy: "shared"}}, "pi", nil)
	if got := wire.RanOn(res); !strings.HasSuffix(got, " · proxy shared") {
		t.Fatalf("ran on %q lacks the far proxy label", got)
	}
}

// A profile the registry places travels with its provider inside the overlay, never as a --profile flag.
func TestRemoteScriptProfileRidesOverlay(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv(route.OverlayVar, "")
	line, err := remoteScript("cc", "codex", "", RunOptions{Provider: "copilot"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(line, "--profile") || !strings.Contains(line, `"provider":"github"`) || !strings.Contains(line, `"profile":"copilot"`) {
		t.Fatalf("script %q, want provider and profile in the overlay and no --profile", line)
	}
	line, err = remoteScript("cc", "codex", "", RunOptions{Provider: "no-such-profile"})
	if err != nil || !strings.Contains(line, "--profile 'no-such-profile'") {
		t.Fatalf("script %q, err %v, want the flag kept for an unplaced profile", line, err)
	}
}
