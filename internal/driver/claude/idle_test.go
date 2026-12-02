package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/proc"
)

type fakeLauncher struct{ bin string }

func (f fakeLauncher) Claude(context.Context, agent.ClaudeOptions, []string) (agent.ClaudeLaunch, error) {
	return agent.ClaudeLaunch{Binary: f.bin}, nil
}

// runFakeClaude runs claudeExec against a shell script standing in for claude, with an idle limit far above start-up.
func runFakeClaude(t *testing.T, script string) (wire.Result, error) {
	t.Helper()
	return runFakeClaudeIdle(t, 5*time.Second, script)
}

type fakeRun struct {
	res         wire.Result
	err         error
	limit, took time.Duration // of the final attempt
}

func fixed(script string) func(time.Duration) string {
	return func(time.Duration) string { return script }
}

// runFakeClaudeStall retries with a doubled limit (to 3.2 s) while the child was too slow to emit its first event.
func runFakeClaudeStall(t *testing.T, script func(limit time.Duration) string) fakeRun {
	t.Helper()
	limit := 100 * time.Millisecond
	for {
		start := time.Now()
		res, err := runFakeClaudeIdle(t, limit, script(limit))
		slow := errors.Is(err, agent.ErrStalled) && strings.Contains(err.Error(), "last event: none")
		if !slow || limit > 3*time.Second {
			return fakeRun{res, err, limit, time.Since(start)}
		}
		limit *= 2
	}
}

func runFakeClaudeIdle(t *testing.T, limit time.Duration, script string) (wire.Result, error) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Helper()
	old := claudeIdleLimit
	claudeIdleLimit = limit
	t.Cleanup(func() { claudeIdleLimit = old })
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return claudeAgent.Run(ctx, agent.RunOptions{Prompt: "x", Tools: true, Launcher: fakeLauncher{bin}}, wire.Discard)
}

const (
	initLine   = `{"type":"system","subtype":"init","session_id":"s","model":"m"}`
	toolUse    = `{"type":"assistant","session_id":"s","message":{"model":"m","content":[{"type":"tool_use","id":"t1","name":"Bash"}]}}`
	toolResult = `{"type":"user","session_id":"s","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	resultLine = `{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s"}`
)

// A claude that goes silent after system/init is a stalled failure naming the idle time and last event, and is killed.
func TestClaudeExecStallsWhenSilent(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := runFakeClaudeStall(t, fixed("echo $$ > "+pidFile+"\necho '"+initLine+"'\nexec sleep 30\n"))
	err := r.err
	if !errors.Is(err, agent.ErrStalled) {
		t.Fatalf("err = %v, want ErrStalled", err)
	}
	if r.took > 30*r.limit {
		t.Errorf("stall took %s, want about the idle limit %s", r.took, r.limit)
	}
	if !strings.Contains(err.Error(), r.limit.String()) || !strings.Contains(err.Error(), "last event: system") {
		t.Errorf("err = %v, want the idle duration and last event type", err)
	}
	e := retry.Classify("claude", err, false)
	if e.Kind != retry.KindFatal || agent.StatusOf(e) != wire.StatusStalled {
		t.Errorf("kind = %v, status = %q", e.Kind, agent.StatusOf(e))
	}
	raw, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid == 0 || proc.Alive(pid) {
		t.Errorf("child pid %d still alive after the stall", pid)
	}
}

// A stream of only api_retry events is a stall naming the retries; text between them re-arms the window.
func TestClaudeExecAPIRetryIsNotActivity(t *testing.T) {
	retry401 := retryLine(401)
	r := runFakeClaudeStall(t, func(limit time.Duration) string {
		gap := strconv.FormatFloat((limit / 4).Seconds(), 'f', 3, 64)
		return "echo '" + initLine + "'\nfor i in 1 2; do echo '" + retry401 +
			"'\nsleep " + gap + "\ndone\nexec sleep 30\n"
	})
	if !errors.Is(r.err, agent.ErrStalled) || !strings.Contains(r.err.Error(), "no model output") || !strings.Contains(r.err.Error(), "(401)") {
		t.Fatalf("err = %v, want a stall naming the 401 retries", r.err)
	}
	retry429 := retryLine(429)
	r = runFakeClaudeStall(t, func(limit time.Duration) string {
		gap := strconv.FormatFloat((limit / 4).Seconds(), 'f', 3, 64)
		return "echo '" + initLine + "'\nfor i in 1 2; do echo '" + retry429 + "'\nsleep " + gap + "\ndone\nexec sleep 30\n"
	})
	if !errors.Is(r.err, agent.ErrStalled) || !strings.Contains(r.err.Error(), "(429)") {
		t.Fatalf("err = %v, want a stall naming the 429 retries", r.err)
	}
	r = runFakeClaudeStall(t, func(limit time.Duration) string {
		gap := strconv.FormatFloat((limit / 4).Seconds(), 'f', 3, 64)
		return "echo '" + initLine + "'\nfor i in 1 2 3 4 5 6; do echo '" + retry401 + "'\necho '" + textLine +
			"'\nsleep " + gap + "\ndone\necho '" + resultLine + "'\n"
	})
	if r.err != nil || r.res.Answer != "done" {
		t.Fatalf("res = %+v, err = %v; text must keep the run alive", r.res, r.err)
	}
}

// watched is a recorded stream fed straight to parseClaudeEvents under an idle watch whose kill is counted.
type watched struct {
	res   wire.Result
	err   error
	wd    *idleWatch
	kills int
}

func parseWatched(lines ...string) watched {
	w := watched{}
	w.wd = newIdleWatch(time.Minute, func() { w.kills++ })
	defer w.wd.Stop()
	w.res, w.err = parseClaudeEvents(newBR(strings.Join(lines, "\n")+"\n"), false, w.wd, wire.Discard, nil)
	return w
}

func retryLine(status int) string {
	return `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":1,"error_status":` + strconv.Itoa(status) + `}`
}

const textLine = `{"type":"assistant","session_id":"s","message":{"model":"m","content":[{"type":"text","text":"hi"}]}}`

// Recorded streams, no claude: three 401 retries kill as an auth failure; text resets the count; 429s never count.
func TestClaudeExecRejectedLogin(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		check func(*testing.T, watched)
	}{
		{"three 401s end early", []string{initLine, retryLine(401), retryLine(401), retryLine(401)}, checkRejected},
		{"text resets the 401 count", []string{initLine, retryLine(401), retryLine(401), textLine, retryLine(401), retryLine(401), resultLine}, checkFinished},
		{"429 retries are never an auth failure", []string{initLine, retryLine(429), retryLine(429), retryLine(429), retryLine(429), retryLine(429), resultLine}, checkFinished},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.check(t, parseWatched(c.lines...)) })
	}
}

// One real subprocess: three 401 retries from a child that then sleeps end the run early as an auth failure.
func TestClaudeExecRejectedLoginKillsChild(t *testing.T) {
	const idle = 5 * time.Second // far above start-up, so only the early end can finish the run quickly
	start := time.Now()
	rl := "echo '" + retryLine(401) + "'\n"
	_, err := runFakeClaudeIdle(t, idle, "echo '"+initLine+"'\n"+strings.Repeat(rl, 3)+"exec sleep 30\n")
	var re *retry.Error
	if !errors.As(err, &re) || re.Kind != retry.KindAuth || errors.Is(err, agent.ErrStalled) || time.Since(start) > idle/2 {
		t.Fatalf("took %v, err = %v; want a prompt auth-kind error", time.Since(start), err)
	}
}

// A child that never emits an event still trips the startup watchdog.
func TestClaudeExecStallsBeforeFirstEvent(t *testing.T) {
	_, err := runFakeClaudeIdle(t, 100*time.Millisecond, "exec sleep 30\n")
	if !errors.Is(err, agent.ErrStalled) || !strings.Contains(err.Error(), "last event: none") {
		t.Fatalf("err = %v, want ErrStalled with no event seen", err)
	}
}

func checkFinished(t *testing.T, w watched) {
	if w.err != nil || w.res.Answer != "done" || w.wd.rejected || w.kills != 0 {
		t.Fatalf("res = %+v, err = %v, rejected = %v, kills = %d; want a finished run", w.res, w.err, w.wd.rejected, w.kills)
	}
}

func checkRejected(t *testing.T, w watched) {
	err := w.wd.stalledErr(w.err)
	var re *retry.Error
	if w.kills != 1 || !errors.As(err, &re) || re.Kind != retry.KindAuth || re.AuthReason == "" || errors.Is(err, agent.ErrStalled) ||
		!strings.Contains(err.Error(), "login rejected (401)") || strings.Contains(err.Error(), "<profile>") {
		t.Fatalf("kills = %d, err = %v; want one kill and a prompt auth-kind error with a reason", w.kills, err)
	}
	named := (&idleWatch{row: "dev", status: 401, retries: 3}).rejectedErr().Error()
	if !strings.Contains(named, "--profile dev`") || strings.Contains(named, "<profile>") {
		t.Fatalf("named row: %s", named)
	}
}

func checkStalled(t *testing.T, r fakeRun) {
	if !errors.Is(r.err, agent.ErrStalled) {
		t.Fatalf("err = %v, want ErrStalled", r.err)
	}
	if r.took > 30*r.limit {
		t.Errorf("stall took %s, want about the idle limit %s", r.took, r.limit)
	}
	if !strings.Contains(r.err.Error(), r.limit.String()) || !strings.Contains(r.err.Error(), "last event: system") {
		t.Errorf("err = %v, want the idle duration and last event type", r.err)
	}
	e := retry.Classify("claude", r.err, false)
	if e.Kind != retry.KindFatal || agent.StatusOf(e) != wire.StatusStalled {
		t.Errorf("kind = %v, status = %q", e.Kind, agent.StatusOf(e))
	}
}

func checkLingered(t *testing.T, r fakeRun) {
	if r.err != nil || r.res.Answer != "done" {
		t.Fatalf("res = %+v, err = %v; want the complete answer and a nil error", r.res, r.err)
	}
	if r.took > 30*r.limit {
		t.Errorf("run took %s, want about the idle limit %s", r.took, r.limit)
	}
}

func checkSilent(t *testing.T, r fakeRun) {
	if !errors.Is(r.err, agent.ErrSilent) || !strings.Contains(r.err.Error(), "last event: assistant") {
		t.Fatalf("err = %v, want ErrSilent after the last assistant event", r.err)
	}
}

// Real idle windows on a shell claude: silence stalls, lingering after a result succeeds, speaking then silence fails.
func TestClaudeExecIdleWindow(t *testing.T) {
	cases := []struct {
		name   string
		script string // %s is the pid file
		check  func(*testing.T, fakeRun)
	}{
		{"silent after init is a stall", "echo $$ > %s\necho '" + initLine + "'\nexec sleep 30\n", checkStalled},
		{"lingering after a successful result succeeds", "echo $$ > %s\necho '" + resultLine + "'\nexec sleep 30\n", checkLingered},
		{"silence before a result still fails", "echo $$ > %s\necho '" + textLine + "'\nexec sleep 30\n", checkSilent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			r := runFakeClaudeStall(t, fixed(strings.Replace(c.script, "%s", "'"+strings.ReplaceAll(pidFile, "'", `'\''`)+"'", 1)))
			c.check(t, r)
			raw, _ := os.ReadFile(pidFile)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid == 0 || proc.Alive(pid) {
				t.Errorf("child pid %d still alive after the run", pid)
			}
		})
	}
}

func TestClaudeLiveStallsWhenSilent(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	old := claudeIdleLimit
	claudeIdleLimit = 100 * time.Millisecond
	t.Cleanup(func() { claudeIdleLimit = old })
	// the stub stays silent and alive until the test closes its stdin, not for a fixed time
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nread -r prompt\nread -r hold\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*claudeIdleLimit) // scales with the idle window
	defer cancel()
	backend := claudeAgent.NewLive()
	cmd, _, _, err := backend.Build(ctx, agent.RunOptions{Tools: true, Launcher: fakeLauncher{bin}})
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); cancel(); _ = cmd.Wait() }()
	if err := backend.WriteTurn(stdin, "hello"); err != nil {
		t.Fatal(err)
	}
	_, err = backend.Parse(bufio.NewReader(stdout), wire.Discard, nil)
	if !errors.Is(err, agent.ErrStalled) {
		t.Fatalf("live turn err = %v; want ErrStalled before outer deadline", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("live turn waited for outer deadline: %v", ctx.Err())
	}
}

// Given a tool runs longer than the idle limit, Then the run completes: silence while a tool executes is not a stall.
func TestClaudeExecToolRunDoesNotStall(t *testing.T) {
	r := runFakeClaudeStall(t, func(limit time.Duration) string {
		pause := strconv.FormatFloat((limit * 3 / 2).Seconds(), 'f', 3, 64) // silence past the window, tool still running
		return "echo '" + initLine + "'\necho '" + toolUse + "'\nsleep " + pause + "\necho '" + toolResult + "'\necho '" + resultLine + "'\n"
	})
	if r.err != nil || r.res.Answer != "done" {
		t.Fatalf("res = %+v, err = %v", r.res, r.err)
	}
}

// Given the stream ends without a result and claude then exits 7, Then the exit status survives: EOF means no kill.
func TestClaudeExecParseErrorAfterEOFKeepsExitStatus(t *testing.T) {
	_, err := runFakeClaude(t, "echo '"+initLine+"'\nexec >&-\nsleep 0.1\nexit 7\n")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 || !errors.Is(err, errNoResult) {
		t.Fatalf("err = %v; want exit code 7 (not a kill) joined with errNoResult", err)
	}
}

// Given claude emits an error result and keeps running, Then the run fails promptly with that error, not the stall.
func TestClaudeExecMidStreamParseErrorKillsChild(t *testing.T) {
	const idle = 5 * time.Second // far above a loaded child's start-up, so only the kill can end the run early
	start := time.Now()
	errLine := `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","session_id":"s"}`
	_, err := runFakeClaudeIdle(t, idle, "echo '"+initLine+"'\necho '"+errLine+"'\nexec sleep 30\n")
	if err == nil || !strings.Contains(err.Error(), "boom") || errors.Is(err, agent.ErrStalled) || time.Since(start) > 2*idle {
		t.Fatalf("took %v, err = %v; want a prompt kill keeping the result error", time.Since(start), err)
	}
}

// Given a top-level tool_use then tool_result, Then each message is decoded once, shared by the stream and idle watch.
func TestParseClaudeEventsDecodesEachMessageOnce(t *testing.T) {
	orig := decodeMessage
	calls := 0
	decodeMessage = func(raw json.RawMessage) claudeMessage { calls++; return orig(raw) }
	t.Cleanup(func() { decodeMessage = orig })
	w := newIdleWatch(time.Minute, func() {})
	defer w.Stop()
	stream := strings.Join([]string{initLine, toolUse, toolResult, resultLine}, "\n") + "\n"
	if _, err := parseClaudeEvents(bufio.NewReader(strings.NewReader(stream)), false, w, wire.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("decodes = %d, want 2 (one per assistant/user message)", calls)
	}
}

func TestParseClaudeEventsWrittenOnlyOnSuccess(t *testing.T) {
	use := func(id, name, path string) string {
		return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{"file_path":"` + path + `"}}]}}`
	}
	res := func(id, isErr string) string {
		return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":` + isErr + `,"content":"x"}]}}`
	}
	stream := strings.Join([]string{initLine, use("a", "Write", "/x/a.txt"), res("a", "false"),
		use("b", "Edit", "/x/b.txt"), res("b", "true"), use("c", "Read", "/x/c.txt"), res("c", "false"), resultLine}, "\n") + "\n"
	got, err := parseClaudeEvents(bufio.NewReader(strings.NewReader(stream)), false, nil, wire.Discard, nil)
	if err != nil || !slices.Equal(got.Written, []string{"/x/a.txt"}) {
		t.Fatalf("Written = %v, err = %v; want only /x/a.txt", got.Written, err)
	}
}
