package ask

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

func TestPrepareConcludesCancellation(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Provider: "test"}, time.Now())
	rec.Status, rec.PID = "running", os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	prepared, err := prepareRun(ctx, nil, rec.Request, &rec, nil)
	if prepared != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run prepared: %v, %v", prepared, err)
	}
	disk, err := agent.LoadRecord(rec.ID)
	if err != nil || disk.Status == "running" || disk.Progress != "" {
		t.Fatalf("cancelled run left running/queued: %+v, %v", disk, err)
	}
}

func TestPrepareConcludesFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Route: route.Route{Provider: "databricks", Profile: route.AutoArm}}, time.Now())
	rec.Status, rec.PID = "running", os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	oldPrepare := armPrepare
	t.Cleanup(func() { armPrepare = oldPrepare })
	armPrepare = func(*agent.Client, context.Context, agent.RunOptions, *agent.Record) (*agent.Prepared, error) {
		return nil, io.ErrUnexpectedEOF
	}
	run := &armRetry{agentName: "claude", tried: []string{"qa"}}
	if _, err := prepareRun(context.Background(), nil, rec.Request, &rec, run); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("prepare error = %v", err)
	}
	disk, err := agent.LoadRecord(rec.ID)
	if err != nil || disk.Status == "running" || disk.Progress != "" {
		t.Fatalf("prepare failure left running/queued: %+v, %v", disk, err)
	}
}

func TestCmdAskRefusesAmbiguousAncestryBeforeLaunch(t *testing.T) {
	previous := checkAncestry
	checkAncestry = func(context.Context) error { return io.EOF }
	t.Cleanup(func() { checkAncestry = previous })
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		return Cmd([]string{"--agent", "claude", "say ok"})
	})
	if code != 1 || !strings.Contains(stderr, "EOF") {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if got := agent.RecentRecords(1); len(got) != 0 {
		t.Fatalf("refused ask created dispatch records: %+v", got)
	}
}

// An env-wiped ask resolves its route under the recovered parent fence, not the ambient overlay.
func TestCmdAskRoutesUnderAncestorFence(t *testing.T) {
	prevCheck, prevCtx := checkAncestry, ancestorContext
	checkAncestry = func(context.Context) error { return nil }
	ancestorContext = func(ctx context.Context) context.Context {
		ctx, _ = agent.RunValues(ctx, map[string]string{route.OverlayVar: agentconfig.Overlay{Provider: "databricks", Profile: "qa"}.Doc()})
		return ctx
	}
	t.Cleanup(func() { checkAncestry, ancestorContext = prevCheck, prevCtx })
	dir := t.TempDir()
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv(route.OverlayVar, agentconfig.Overlay{Provider: "databricks", Profile: "dev"}.Doc())
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.example.com","auth":{"type":"none"}},`+
		`"qa":{"preset":"databricks","host":"https://qa.example.com","auth":{"type":"none"}}}}}`)
	code, out, stderr := hosttest.CaptureOutput(t, func() int {
		return Cmd([]string{"--agent", "claude", "--fallback", "none", "--dry-run", "x"})
	})
	if code != 0 || !strings.Contains(out, "databricks·qa") || strings.Contains(out, "databricks·dev") {
		t.Fatalf("exit = %d, want the parent's qa fence\nout=%s\nstderr=%s", code, out, stderr)
	}
}

type askRetryCase struct {
	name        string
	retry       bool
	flags       []string
	attachments []string
	wantTimeout time.Duration
	wantAttach  []string
	wantKeepEnv []string
}

func askRetryCases() []askRetryCase {
	return []askRetryCase{
		{name: "retry keeps recorded timeout and attachments", retry: true,
			wantTimeout: 5 * time.Minute, wantAttach: []string{"a.txt"}},
		{name: "retry typed timeout wins", retry: true, flags: []string{"--timeout", "2m"},
			wantTimeout: 2 * time.Minute, wantAttach: []string{"a.txt"}},
		{name: "fresh tools default", flags: []string{"--tools"},
			wantTimeout: agent.DefaultToolsTimeout},
		{name: "fresh tools typed timeout wins", flags: []string{"--tools", "--timeout", "5m"},
			wantTimeout: 5 * time.Minute},
		{name: "fresh without a tools flag gets tools on", wantTimeout: agent.DefaultToolsTimeout},
		{name: "fresh --tools=false stays toolless", flags: []string{"--tools=false"}, wantTimeout: agent.DefaultToolsTimeout},
		{name: "retry attachment replaces recorded", retry: true, attachments: []string{"b.txt"},
			wantTimeout: 5 * time.Minute, wantAttach: []string{"b.txt"}},
		{name: "retry repeated attachments accumulate", retry: true, attachments: []string{"b.txt", "c.txt"},
			wantTimeout: 5 * time.Minute, wantAttach: []string{"b.txt", "c.txt"}},
		{name: "fresh --keep-env is recorded", flags: []string{"--keep-env", "LANG,TZ"},
			wantTimeout: agent.DefaultToolsTimeout, wantKeepEnv: []string{"LANG", "TZ"}},
	}
}

// askRetryArgs builds the Cmd argv for a case, saving the recorded run first when it is a retry.
func askRetryArgs(t *testing.T, dir string, tt askRetryCase) ([]string, int) {
	t.Helper()
	args := []string{"--agent", "claude", "--fallback", "none", "--format", "json"}
	wantRecords := 1
	if tt.retry {
		opts := agent.RunOptions{
			Prompt: "say ok", Tools: true, Timeout: 5 * time.Minute,
			Attach: []string{filepath.Join(dir, "a.txt")},
		}
		rec := agent.NewRecord("claude", opts, time.Now().Add(-time.Hour))
		if err := rec.Save(); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--retry", rec.ID)
		wantRecords++
	}
	args = append(args, tt.flags...)
	for _, name := range tt.attachments {
		args = append(args, "--attach", filepath.Join(dir, name))
	}
	if !tt.retry {
		args = append(args, "say ok")
	}
	return args, wantRecords
}

func assertAskRetryRequest(t *testing.T, dir string, tt askRetryCase, req agent.RunOptions) {
	t.Helper()
	if req.Timeout != tt.wantTimeout {
		t.Errorf("timeout = %v, want %v", req.Timeout, tt.wantTimeout)
	}
	var wantAttach []string
	for _, name := range tt.wantAttach {
		wantAttach = append(wantAttach, filepath.Join(dir, name))
	}
	if !slices.Equal(req.Attach, wantAttach) {
		t.Errorf("attachments = %q, want %q", req.Attach, wantAttach)
	}
	if !slices.Equal(req.KeepEnv, tt.wantKeepEnv) {
		t.Errorf("keepEnv = %q, want %q", req.KeepEnv, tt.wantKeepEnv)
	}
}

// The removed --permissions flag fails as unknown: exit 2 before any dispatch is recorded or launched.
func TestCmdAskPermissionsFlagUnknown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		return Cmd([]string{"--agent", "claude", "--fallback", "none", "--permissions", "x", "say ok"})
	})
	if code != 2 || !strings.Contains(stderr, "permissions") {
		t.Fatalf("exit = %d, stderr = %q; want 2 naming the unknown flag", code, stderr)
	}
	if n := len(agent.RecentRecords(2)); n != 0 {
		t.Fatalf("%d dispatch records written; the unknown flag must stop before launch", n)
	}
}

func TestCmdAskRetryFlags(t *testing.T) {
	for _, tt := range askRetryCases() {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
				writeFixtureFile(t, filepath.Join(dir, name), name)
			}
			args, wantRecords := askRetryArgs(t, dir, tt)
			code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(args) })
			if code != 1 {
				t.Fatalf("exit = %d, want 1 for unavailable agent; stderr=%s", code, stderr)
			}
			records := agent.RecentRecords(2)
			if len(records) != wantRecords {
				t.Fatalf("records = %d, want %d; stderr=%s", len(records), wantRecords, stderr)
			}
			if strings.Contains(stderr, "ask: dispatch") {
				t.Errorf("stderr = %q, want no dispatch line under --format json", stderr)
			}
			assertAskRetryRequest(t, dir, tt, records[0].Request)
		})
	}
}

// A resumed session keeps the model it ran on; a typed --model wins, an unknown session routes as before.
func TestCmdAskSessionKeepsRecordedModel(t *testing.T) {
	for _, tt := range []struct{ name, session, model, want, profile string }{
		{"resume keeps the recorded profile and model", "sess-1", "", "databricks-claude-sonnet-5-5", "qa"},
		{"typed model wins", "sess-1", "opus", "opus", ""},
		{"unknown session routes as before", "sess-2", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			claim := filepath.Join(dir, "dispatch.claim")
			t.Setenv(agent.DispatchClaimEnv, claim)
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			vaulttest.Use(t)
			vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{"qa":{"preset":"databricks","host":"https://qa.example.com","auth":{"type":"none"}}}}}`)
			rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "first"}, time.Now().Add(-time.Hour))
			rec.Finish(wire.Result{Provider: "qa", Model: "databricks-claude-sonnet-5-5", Invoked: "databricks-claude-sonnet-5-5", SessionID: "sess-1"}, nil, time.Second)
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			args := []string{"--agent", "claude", "--fallback", "none", "--format", "json", "--session", tt.session}
			if tt.model != "" {
				args = append(args, "--model", tt.model)
			}
			hosttest.CaptureOutput(t, func() int { return Cmd(append(args, "again")) })
			assertResumedRoute(t, agent.RecentRecords(1)[0].Request, tt.want, tt.profile)
			if os.Getenv(agent.DispatchClaimEnv) != "" {
				t.Fatal("dispatch claim leaked to child agents")
			}
			id, err := os.ReadFile(claim)
			if err != nil || string(id) != agent.RecentRecords(1)[0].ID {
				t.Fatalf("dispatch claim = %q, err=%v", id, err)
			}
			if err := agent.ClaimDispatchID(claim, "sibling"); !os.IsExist(err) {
				t.Fatalf("second claim = %v, want exclusive-create failure", err)
			}
			if got, err := os.ReadFile(claim); err != nil || string(got) != string(id) {
				t.Fatalf("claim overwritten: %q, err=%v", got, err)
			}
		})
	}
}

// assertResumedRoute checks a resumed request's plain model and, apart from it, its profile.
func assertResumedRoute(t *testing.T, req agent.RunOptions, model, profile string) {
	t.Helper()
	if req.Model != model {
		t.Errorf("request model = %q, want %q", req.Model, model)
	}
	if req.Provider != profile {
		t.Errorf("request profile = %q, want %q", req.Provider, profile)
	}
}

// --background and --job are mutually exclusive: Cmd must fail before doing any work.
func TestCmdAskBackgroundAndJobMutuallyExclusive(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		return Cmd([]string{"--background", "--job", "some-id", "say ok"})
	})
	if code == 0 {
		t.Fatalf("exit = %d, want non-zero for --background with --job; stderr=%s", code, stderr)
	}
	if !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("stderr = %q, want a mutually-exclusive message", stderr)
	}
}

// --job on a record that already finished is refused: only a fresh running, pid-less record may be run.
func TestCmdAskJobRefusesNonFreshRecord(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("codex", agent.RunOptions{Prompt: "p"}, time.Now())
	rec.Status = "ok"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--job", rec.ID}) })
	if code != 2 || !strings.Contains(stderr, "not a fresh background job") {
		t.Fatalf("exit %d stderr %q, want 2 and the not-a-fresh-job message", code, stderr)
	}
}

// lineCount counts whole lines of s equal to want.
func lineCount(s, want string) int {
	n := 0
	for l := range strings.SplitSeq(s, "\n") {
		if l == want {
			n++
		}
	}
	return n
}

// agyJobFixture logs agy in under a temp HOME and fakes the vendor binary with stderr noise plus a streamed answer.
func agyJobFixture(t *testing.T) {
	t.Helper()
	skipWithoutSh(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	marker := gemini.AgyLoginMarker(home)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := vault.SetAgentRecord("gemini", vault.AgentRecord{Route: route.Route{Profile: "antigravity"}}); err != nil { // no profile = off
		t.Fatal(err)
	}
	script := "cat > /dev/null\n" +
		"echo 'child-stderr-one' >&2\n" +
		"echo 'child-stderr-two' >&2\n" +
		`printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"answer-alpha\nanswer-beta\n"}}'` + "\n" +
		`printf '%s\n' '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"answer-alpha\nanswer-beta","num_turns":1}}'` + "\n"
	pathstest.FakeVendor(t, "agy", script)
}

// runAskJobIntoLog mirrors agent.Spawn: the job child's own stdout and stderr are the log file, which it returns.
func runAskJobIntoLog(t *testing.T) string {
	t.Helper()
	rec := agent.NewRecord("gemini", agent.RunOptions{Prompt: "p", WorkDir: t.TempDir()}, time.Now())
	rec.Log = rec.LogPath()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(rec.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = lf, lf
	code := Cmd([]string{"--job", rec.ID, "--native", "--fallback", "none"})
	os.Stdout, os.Stderr = oldOut, oldErr
	lf.Close()
	b, err := os.ReadFile(rec.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("exit %d; log:\n%s", code, b)
	}
	return string(b)
}

// A --job run's stdout+stderr are the log, so the vendor child's stderr is teed once and the answer not doubled.
func TestCmdAskJobLogEachLineOnce(t *testing.T) {
	agyJobFixture(t)
	got := runAskJobIntoLog(t)
	for _, line := range []string{"child-stderr-one", "child-stderr-two", "answer-alpha", "answer-beta"} {
		if n := lineCount(got, line); n != 1 {
			t.Errorf("log line %q appears %d times, want exactly once:\n%s", line, n, got)
		}
	}
	// Job mode now also streams the formatted event lines live, and never the raw NDJSON.
	if !strings.Contains(got, "▸ assistant: answer-alpha") || !strings.Contains(got, "▸ result: answer-alpha") {
		t.Errorf("log lacks the ▸ event lines:\n%s", got)
	}
	if strings.Contains(got, `{"event"`) {
		t.Errorf("log holds raw NDJSON:\n%s", got)
	}
}

func ndjson(t *testing.T, evs ...wire.Event) []string {
	t.Helper()
	var out []string
	for i, ev := range evs {
		ev.Schema, ev.Seq, ev.DispatchID = wire.EventSchema, int64(i+1), "REMOTE-ID"
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

func resultEvent(env wire.Envelope) wire.Event {
	env.Schema = wire.EnvelopeSchema
	return wire.Event{Type: wire.EventResult, Host: "remotebox", Envelope: &env}
}

func assertRelayedStream(t *testing.T, evs []wire.Event) string {
	t.Helper()
	var types []string
	for _, ev := range evs {
		types = append(types, ev.Type)
	}
	if got, want := strings.Join(types, ","), "start,text,tool_use,result"; got != want {
		t.Fatalf("types = %s, want %s", got, want)
	}
	local := evs[0].DispatchID
	if local == "" || local == "REMOTE-ID" {
		t.Fatalf("start must carry the local dispatch id, got %q", local)
	}
	for _, ev := range evs[1:3] {
		if ev.Host != "remotebox" {
			t.Errorf("%s lost the remote host stamp: %q", ev.Type, ev.Host)
		}
		if ev.DispatchID != local {
			t.Errorf("%s dispatch_id %q, want local %q", ev.Type, ev.DispatchID, local)
		}
	}
	return local
}

func assertRelayedEnvelope(t *testing.T, got *wire.Envelope, local string) {
	t.Helper()
	if got == nil || got.Usage == nil || got.Usage.CostUSD != 0.0123 || string(got.Structured) != `{"k":1}` {
		t.Fatalf("result envelope lost remote fields: %+v", got)
	}
	if got.SessionID != "sess-9" || got.Answer != "hi there" || got.DispatchID != local {
		t.Fatalf("result envelope lost remote fields: %+v", got)
	}
	if !slices.Contains(got.Emulated, "--output-schema") {
		t.Errorf("emulated = %v", got.Emulated)
	}
	assertDropped(t, got.Dropped, "--attach", "--keep-env", "--effort")
}

func assertDropped(t *testing.T, dropped []string, want ...string) {
	t.Helper()
	for _, d := range want {
		if !slices.Contains(dropped, d) {
			t.Errorf("dropped %v lacks %s", dropped, d)
		}
	}
}

// ask --host over a fake ssh: remote start dropped, events keep the host stamp, envelope carried, banner logged.
func TestAskHostRelaysRemoteStream(t *testing.T) {
	env := wire.Envelope{Status: wire.StatusOK, Agent: "claude", Answer: "hi there", SessionID: "sess-9",
		Usage:      &wire.Usage{InputTokens: 3, OutputTokens: 4, CostUSD: 0.0123},
		Structured: json.RawMessage(`{"k":1}`), Emulated: []string{"--output-schema"}, Dropped: []string{"--effort"}}
	lines := ndjson(t,
		wire.Event{Type: wire.EventStart, Host: "remotebox"},
		wire.Event{Type: wire.EventText, Host: "remotebox", Text: "hi there"},
		wire.Event{Type: wire.EventToolUse, Host: "remotebox", Tool: &wire.ToolRef{ID: "t1", Name: "Read"}},
		resultEvent(env))
	hostFixture(t, "Welcome to fakehost banner", lines, 0)
	att := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(att, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := captureAskStdout(t, "--host", "fakehost", "--format", "stream-json",
		"--attach", att, "--keep-env", "FOO", "do it")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "banner") {
		t.Fatalf("banner leaked to stdout:\n%s", out)
	}
	evs := decodeEvents(t, out)
	local := assertRelayedStream(t, evs)
	assertRelayedEnvelope(t, evs[3].Envelope, local)
	logb, err := os.ReadFile(filepath.Join(paths.DispatchDir(), local+".log"))
	if err != nil || !strings.Contains(string(logb), "Welcome to fakehost banner") {
		t.Fatalf("banner not in dispatch log (err %v):\n%s", err, logb)
	}
}

func lastEnvelope(t *testing.T, out string) *wire.Envelope {
	t.Helper()
	evs := decodeEvents(t, out)
	e := evs[len(evs)-1]
	if e.Type != wire.EventResult || e.Envelope == nil {
		t.Fatalf("no result event last:\n%s", out)
	}
	return e.Envelope
}

func TestAskHostErrorClassification(t *testing.T) {
	cases := []struct {
		name, kind, msg string
		exit            int
		lines           func(*testing.T) []string
	}{
		{"ssh 255", "transient", "connection failed", 255, func(*testing.T) []string { return nil }},
		{"exit without result", "fatal", "stream-json", 3, func(*testing.T) []string { return nil }},
		{"remote schema error", "schema", "remote fakehost:", 0, func(t *testing.T) []string {
			return ndjson(t, resultEvent(wire.Envelope{Status: wire.StatusError, Agent: "claude",
				Error: &wire.EnvelopeError{Kind: "schema", Message: "answer fails the schema"}}))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var lines []string
			if c.lines != nil {
				lines = c.lines(t)
			}
			hostFixture(t, "", lines, c.exit)
			code, out := captureAskStdout(t, "--host", "fakehost", "--format", "stream-json", "go")
			if code == 0 {
				t.Fatalf("want a failure exit:\n%s", out)
			}
			env := lastEnvelope(t, out)
			if env.Error == nil || env.Error.Kind != c.kind || !strings.Contains(env.Error.Message, c.msg) {
				t.Fatalf("want kind %s containing %q, got %+v", c.kind, c.msg, env.Error)
			}
		})
	}
}

func TestAskHostRefusesLocalOnlyModes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, extra := range [][]string{{"--background"}, {"--job", "abc"}, {"--batch", "-"}} {
		args := append([]string{"--host", "fakehost", "--format", "json"}, extra...)
		code, out := captureAskStdout(t, append(args, "task")...)
		if code == 0 || !strings.Contains(out, "--host cannot be combined") {
			t.Errorf("%v: code %d, out %q", extra, code, out)
		}
	}
}

// recordingRemote wraps the fixture's remote bin so each invocation appends its argv line to the returned file.
func recordingRemote(t *testing.T, bin string) string {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	calls := filepath.Join(t.TempDir(), "calls")
	inner := bin + ".inner"
	if err := os.Rename(bin, inner); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\nexec '" + inner + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return calls
}

func readCalls(t *testing.T, calls string) []string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func remoteCallOverlay(t *testing.T, call string) agentconfig.Overlay {
	t.Helper()
	_, doc, ok := strings.Cut(call, "--overlay ")
	var ov agentconfig.Overlay
	if !ok || strings.Count(call, "--overlay ") != 1 || json.NewDecoder(strings.NewReader(doc)).Decode(&ov) != nil {
		t.Fatalf("remote command lacks a single JSON overlay: %s", call)
	}
	return ov
}

// The caller's --fallback reaches the remote ask instead of a hard-coded none.
func TestAskHostForwardsFallback(t *testing.T) {
	lines := ndjson(t, resultEvent(wire.Envelope{Status: wire.StatusOK, Agent: "claude", Answer: "ok"}))
	bin := hostFixture(t, "", lines, 0)
	calls := recordingRemote(t, bin)
	if code, out := captureAskStdout(t, "--host", "fakehost", "--fallback", "agents",
		"--format", "json", "go"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := readCalls(t, calls); len(got) != 1 || remoteCallOverlay(t, got[0]).Fallback != "agents" {
		t.Fatalf("remote argv %q lacks fallback agents in overlay", got)
	}
}

// A rejected --env must never echo its value: the flag parser prints the value of a failing Set.
func TestAskEnvRejectionNeverEchoesValue(t *testing.T) {
	for _, arg := range []string{"ANTHROPIC_API_KEY=supersecret", "HARNESS_VAULT_KEY=supersecret", "supersecret"} {
		code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--env", arg, "hi"}) })
		if code == 0 || strings.Contains(stdout+stderr, "supersecret") {
			t.Errorf("--env %s: code=%d, value leaked or accepted:\nstdout=%q\nstderr=%q", arg, code, stdout, stderr)
		}
	}
}

// ask --retry of a --host dispatch replays it on the same host through the same remote binary, never locally.
func TestAskRetryOfHostDispatchRunsRemote(t *testing.T) {
	lines := ndjson(t, resultEvent(wire.Envelope{Status: wire.StatusOK, Agent: "claude", Answer: "ok"}))
	bin := hostFixture(t, "", lines, 0)
	calls := recordingRemote(t, bin)
	code, out := captureAskStdout(t, "--host", "fakehost", "--format", "json", "go")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	var env wire.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.DispatchID == "" {
		t.Fatalf("no dispatch id (%v):\n%s", err, out)
	}
	if code, out = captureAskStdout(t, "--retry", env.DispatchID, "--format", "json"); code != 0 {
		t.Fatalf("retry exit %d:\n%s", code, out)
	}
	if got := readCalls(t, calls); len(got) != 2 {
		t.Fatalf("remote ran %d times, want 2 (the retry ran locally): %q", len(got), got)
	}
}

// ask --retry keeps the original --fallback policy instead of reverting to the all default.
func TestAskRetryKeepsFallbackPolicy(t *testing.T) {
	lines := ndjson(t, resultEvent(wire.Envelope{Status: wire.StatusOK, Agent: "claude", Answer: "ok"}))
	bin := hostFixture(t, "", lines, 0)
	calls := recordingRemote(t, bin)
	code, out := captureAskStdout(t, "--host", "fakehost", "--fallback", "none", "--format", "json", "go")
	var env wire.Envelope
	if err := json.Unmarshal([]byte(out), &env); code != 0 || err != nil {
		t.Fatalf("exit %d (%v):\n%s", code, err, out)
	}
	if rec, err := agent.LoadRecord(env.DispatchID); err != nil || rec.FallbackPolicy != "none" || rec.Overlay == nil || rec.Overlay.Fallback != "none" {
		t.Fatalf("stored fallback policy lost: record %+v, err %v", rec, err)
	}
	if code, out = captureAskStdout(t, "--retry", env.DispatchID, "--format", "json"); code != 0 {
		t.Fatalf("retry exit %d:\n%s", code, out)
	}
	if got := readCalls(t, calls); len(got) != 2 || remoteCallOverlay(t, got[0]).Fallback != "none" || remoteCallOverlay(t, got[1]).Fallback != "none" {
		t.Fatalf("retry argv %q, want fallback none in overlay", got)
	}
}

// A failure after selector resolution publishes the resolved agent, not the raw --agents key.
func TestAskFailureEnvelopeCarriesResolvedRunner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	defs := `{"sec":{"prompt":"Be strict.","agent":"codex"}}`
	args := []string{"--agents", defs, "--agent", "sec", "--format", "json", "--background", "--env", "A=b", "x"}
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(args) })
	var env struct{ Agent string }
	if err := json.Unmarshal([]byte(stdout), &env); err != nil || code != 2 {
		t.Fatalf("exit %d, stdout %q, err %v, stderr %q; want a usage envelope", code, stdout, err, stderr)
	}
	if env.Agent != "codex" {
		t.Fatalf("envelope agent = %q, want the resolved agent codex", env.Agent)
	}
}

// captureAskStdout runs Cmd and returns its exit code and stdout.
func captureAskStdout(t *testing.T, args ...string) (int, string) {
	t.Helper()
	code, stdout, _ := hosttest.CaptureOutput(t, func() int { return Cmd(args) })
	return code, stdout
}

func decodeEvents(t *testing.T, s string) []wire.Event {
	t.Helper()
	var evs []wire.Event
	for l := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		var ev wire.Event
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("line %q is not an event: %v", l, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

// streamTypesAndText returns the comma-joined event types and the concatenated text, checking seq rises.
func streamTypesAndText(t *testing.T, evs []wire.Event) (string, string) {
	t.Helper()
	var types []string
	var text strings.Builder
	for i, ev := range evs {
		types = append(types, ev.Type)
		if ev.Type == wire.EventText {
			if ev.Sep {
				text.WriteString("\n")
			}
			text.WriteString(ev.Text)
		}
		if i > 0 && ev.Seq <= evs[i-1].Seq {
			t.Errorf("seq not strictly increasing at %d: %d after %d", i, ev.Seq, evs[i-1].Seq)
		}
	}
	return strings.Join(types, ","), text.String()
}

func assertEventsLogMirrors(t *testing.T, evs []wire.Event, dispatchID, secret string) {
	t.Helper()
	logb, err := os.ReadFile(filepath.Join(paths.DispatchDir(), dispatchID+".events.jsonl"))
	if err != nil {
		t.Fatalf("events log missing: %v", err)
	}
	logged := decodeEvents(t, string(logb))
	if len(logged) != len(evs) {
		t.Fatalf("events log has %d events, stdout %d", len(logged), len(evs))
	}
	for i := range logged {
		if logged[i].Type != evs[i].Type {
			t.Errorf("log event %d type %s, stdout %s", i, logged[i].Type, evs[i].Type)
		}
	}
	if strings.Contains(string(logb), secret) || !strings.Contains(string(logb), "[redacted]") {
		t.Errorf("events log must redact the secret:\n%s", logb)
	}
}

// ask --format stream-json over a fake claude: ordered spans, answer equals streamed text, events log mirrors stdout.
func TestAskStreamJSONSpansEventsAndLog(t *testing.T) {
	skipWithoutSh(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	secret := "Zorbly-Quexmint-Pafflewod-Gruntle"
	redact.StubValues(t, []string{secret})
	pathstest.FakeNativeClaude(t, "cat > /dev/null\n"+
		`printf '%s\n' '{"type":"assistant","session_id":"s1","message":{"model":"m","content":[{"type":"text","text":"hello "},{"type":"tool_use","id":"tu1","name":"Read"}]}}'`+"\n"+
		`printf '%s\n' '{"type":"assistant","parent_tool_use_id":"tu1","message":{"model":"m","content":[{"type":"text","text":"SUBAGENT"}]}}'`+"\n"+
		`printf '%s\n' '{"type":"assistant","session_id":"s1","message":{"model":"m","content":[{"type":"text","text":"token `+secret+`"}]}}'`+"\n"+
		`printf '%s\n' '{"type":"result","subtype":"success","session_id":"s1","result":"hello \ntoken `+secret+`"}'`+"\n")

	code, out := captureAskStdout(t, "--format", "stream-json", "--fallback", "none", "say hi")
	if code != 0 {
		t.Fatalf("exit %d; stdout:\n%s", code, out)
	}
	evs := decodeEvents(t, out)
	types, text := streamTypesAndText(t, evs)
	if want := "start,text,tool_use,text,result"; types != want {
		t.Fatalf("types = %v, want %s", types, want)
	}
	if strings.Contains(text, "SUBAGENT") {
		t.Errorf("a parent_tool_use_id turn leaked into text events: %q", text)
	}
	res := evs[len(evs)-1]
	if res.Envelope == nil || res.Envelope.Answer != text {
		t.Fatalf("result envelope answer = %+v, concatenated text = %q", res.Envelope, text)
	}
	if res.DispatchID == "" || res.Envelope.DispatchID != res.DispatchID {
		t.Errorf("dispatch ids: result %q, envelope %+v", res.DispatchID, res.Envelope)
	}
	assertEventsLogMirrors(t, evs, res.DispatchID, secret)
}

// A failure before any run (unknown model route, missing binary) prints exactly one result event.
func TestAskStreamJSONPreRunFailureOneResultEvent(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	code, out := captureAskStdout(t, "--format", "stream-json", "--agent", "nosuchagent", "hi")
	if code == 0 {
		t.Fatalf("want a failing exit; stdout:\n%s", out)
	}
	evs := decodeEvents(t, out)
	if len(evs) != 1 || evs[0].Type != wire.EventResult || evs[0].Envelope == nil || evs[0].Envelope.Status == "" {
		t.Fatalf("want exactly one result event with an envelope, got %d: %s", len(evs), out)
	}
}

type askOutcome struct {
	code int
	out  string
}

// waitFakeVendorReady polls for the ready marker, failing if the run ends first or the vendor never starts.
func waitFakeVendorReady(t *testing.T, ready string, done <-chan askOutcome) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			return
		}
		select {
		case o := <-done:
			t.Fatalf("run ended before stdin closed: %+v", o)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("fake claude never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// With --stdin-framed the prompt ends at a NUL; stdin closing after that cancels a run that is still blocked.
func TestAskStdinFramedCancelsOnEOF(t *testing.T) {
	skipWithoutSh(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ready := filepath.Join(t.TempDir(), "ready")
	pathstest.FakeNativeClaude(t, "cat > /dev/null\ntouch "+ready+"\nexec sleep 60\n")
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn := os.Stdin
	os.Stdin = pr
	defer func() { os.Stdin = oldIn }()
	if _, err := pw.WriteString("do it\x00"); err != nil {
		t.Fatal(err)
	}
	done := make(chan askOutcome, 1)
	go func() {
		code, out := captureAskStdout(t, "--format", "json", "--fallback", "none", "--stdin-framed")
		done <- askOutcome{code, out}
	}()
	waitFakeVendorReady(t, ready, done)
	start := time.Now()
	pw.Close()
	o := <-done
	if o.code == 0 || !strings.Contains(o.out, `"kind":"canceled"`) {
		t.Fatalf("want a canceled failure, got code %d:\n%s", o.code, o.out)
	}
	if d := time.Since(start); d >= 30*time.Second { // the fake vendor sleeps 60s unless cancelled
		t.Fatalf("run survived stdin EOF for %s", d)
	}
}

func TestCmdAskPackFlagExitsTwo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	if code, _, _ := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--index", "x"}) }); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// TestMain runs in the hermetic host (hosttest): no live provider pins, vault or vendor CLIs are reachable.
func TestMain(m *testing.M) {
	WireUI()
	agent.NoticeOut = io.Discard
	agent.StubProxyForTest("http://127.0.0.1:9999", "rtr-secret-test") // the batch/envelope tests reach the proxy
	agent.StubRefreshListingForTest()
	agentconfig.SetCatalogWarn(io.Discard)
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	// an empty non-repo cwd: each dispatch's write watch would otherwise `git status` the live checkout
	cwd, err := os.MkdirTemp("", "ask-cwd")
	if err == nil {
		err = os.Chdir(cwd)
	}
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cleanup()
	_ = os.RemoveAll(cwd)
	_ = os.RemoveAll(armSharedBin.dir)
	_ = os.RemoveAll(linkedFakes.dir)
	_ = os.RemoveAll(cliSharedBin.dir)
	os.Exit(code)
}

// D1: a named --profile leads with the ladder unless --fallback none pins it to one hop.
func TestResolveLeadNamedProfileLeads(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{"qa":{"preset":"databricks",`+
		`"host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}}}}}`)
	cases := []struct {
		args               []string
		wantLead, wantProv string
	}{
		{[]string{"--profile", "qa"}, "qa", ""},
		{[]string{"--profile", "qa", "--fallback", "agents"}, "qa", ""},
		{[]string{"--profile", "qa", "--fallback", "none"}, "", "qa"},
		{[]string{"--profile", "databricks:qa", "--fallback", "none"}, "", "databricks·qa"},
		{[]string{"--profile", "databricks·qa", "--fallback", "none"}, "", "databricks·qa"},
	}
	for _, c := range cases {
		fs, f := askFlagSet()
		if err := fs.Parse(c.args); err != nil {
			t.Fatal(err)
		}
		r := (&askRun{ag: "codex"}).takeFlags(fs, f)
		if code, done := r.resolveLead(); done {
			t.Fatalf("%v: resolveLead exit %d", c.args, code)
		}
		if r.lead != c.wantLead || r.conf.profile != c.wantProv {
			t.Errorf("%v: lead %q profile %q, want lead %q profile %q", c.args, r.lead, r.conf.profile, c.wantLead, c.wantProv)
		}
	}
}

// personaFixture writes agents/tester.md and other.md under a temp config dir with no agent binary on PATH.
func personaFixture(t *testing.T) (other string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir) // no agent binary: the run fails after the record is saved
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	def := "---\nname: tester\ndescription: Tests things\ntools: Read, Grep\nmodel: sonnet\n---\nYou test.\n"
	if err := os.WriteFile(filepath.Join(dir, "agents", "tester.md"), []byte(def), 0o644); err != nil {
		t.Fatal(err)
	}
	other = filepath.Join(dir, "other.md")
	if err := os.WriteFile(other, []byte("---\ndescription: By path\n---\nYou are by path.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return other
}

// askLoggedRequest runs Cmd against the missing agent binary and returns the request it logged.
func askLoggedRequest(t *testing.T, args ...string) agent.RunOptions {
	t.Helper()
	if code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(args) }); code != 1 {
		t.Fatalf("exit = %d, want 1 for unavailable agent; stderr=%s", code, stderr)
	}
	return agent.RecentRecords(1)[0].Request
}

func assertTesterPersona(t *testing.T, p *agent.Schema) {
	t.Helper()
	if p == nil || p.Name != "tester" || p.Description != "Tests things" || p.Prompt != "You test." || p.Model != "sonnet" ||
		len(p.Tools) != 2 || p.Tools[0] != "Read" {
		t.Fatalf("named persona = %+v", p)
	}
}

// --agent vendor:persona loads agents/<name>.md or a path into the logged request; --retry replays it without the flag.
func TestAskPersonaLoadsAndRetryKeepsIt(t *testing.T) {
	other := personaFixture(t)
	ask := func(args ...string) agent.RunOptions { return askLoggedRequest(t, args...) }
	base := []string{"--fallback", "none", "--format", "json"}
	p := ask(append(base, "--agent", "claude:tester", "go")...).Persona
	assertTesterPersona(t, p)
	if p := ask(append(base, "--agent", "claude:"+other, "go")...).Persona; p == nil || p.Name != "other" || p.Prompt != "You are by path." {
		t.Fatalf("path persona = %+v", p)
	}
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "again", Persona: p}, time.Now().Add(-time.Hour))
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if got := ask(append(base, "--retry", rec.ID)...).Persona; got == nil || got.Name != "tester" {
		t.Fatalf("retry persona = %+v, want tester", got)
	}
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(append(base, "--agent", "claude:nope", "go")) })
	if code != 2 || stderr == "" {
		t.Fatalf("unknown persona: exit %d stderr %q, want 2 with a message", code, stderr)
	}
}

// --as is checked against the resolved agent: a claude persona passes, any other agent exits 2.
func TestAskAsChecksResolvedAgent(t *testing.T) {
	personaFixture(t)
	base := []string{"--fallback", "none", "--format", "json", "--as", "sp"}
	run := func(sel string) (int, string) {
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(append(append([]string{}, base...), "--agent", sel, "go")) })
		return code, stderr
	}
	if code, stderr := run("claude:tester"); code != 1 || strings.Contains(stderr, "applies to claude only") {
		t.Errorf("claude persona: exit %d stderr %q, want 1 (agent unavailable) with --as accepted", code, stderr)
	}
	for _, sel := range []string{"codex", "codex:tester"} {
		if code, stderr := run(sel); code != 2 || !strings.Contains(stderr, "applies to claude only") {
			t.Errorf("--agent %s --as sp: exit %d stderr %q, want 2 with \"applies to claude only\"", sel, code, stderr)
		}
	}
}

// The retired ask flags are undefined: each exits 2 with the flag parser's usage error.
func TestRetiredAskFlagsAreUndefined(t *testing.T) {
	for _, argv := range [][]string{{"--follow"}, {"--follow-idle", "5s"}, {"--retry-agent", "codex"}, {"--host-bin", "x"}, {"--log"}} {
		cliEnv(t)
		code, out, stderr := runCLI(t, append([]string{"ask"}, append(argv, "hi")...)...)
		if code != 2 || !strings.Contains(out+stderr, "flag provided but not defined: -"+strings.TrimPrefix(argv[0], "--")) {
			t.Errorf("%v: exit %d, output %q, want exit 2 \"flag provided but not defined\"", argv, code, out+stderr)
		}
	}
}

// runCLI runs `claude-code agents ask <argv>` in-process (argv[0] is "ask"); returns exit code, stdout and stderr.
func runCLI(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	return hosttest.CaptureOutput(t, func() int { return Cmd(argv[1:]) })
}

// skipWithoutSh skips tests whose fake CLIs (vendors, ssh, gh) are sh scripts, which Windows cannot exec.
func skipWithoutSh(t *testing.T) {
	t.Helper()
	if os.PathSeparator == '\\' {
		t.Skip("fake CLIs are sh scripts")
	}
}

// cliEnv is a hermetic config dir + HOME with the agy login marker, so every fake CLI looks logged in.
func cliEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("HARNESS_ARM_HOST", "")         // no host-salted workspace tie-break: ties rank by name
	t.Setenv("OPENCODE_API_KEY", "test-key") // an own-login route for opencode
	if err := vault.UpdateAgentRecords(func(recs map[string]vault.AgentRecord) {
		for name, profile := range map[string]string{"codex": "chatgpt", "gemini": "antigravity", "opencode": "nvidia"} {
			recs[name] = vault.AgentRecord{Route: route.Route{Profile: profile}}
		}
	}); err != nil {
		t.Fatal(err)
	}
	marker := gemini.AgyLoginMarker(home)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cliFakes installs a stand-in child per CLI agent (copilot rides the SDK and is covered in copilot_gate_test.go).
func cliFakes(t *testing.T) {
	t.Helper()
	skipWithoutSh(t)
	cliSharedBin.once.Do(func() {
		cliSharedBin.dir, cliSharedBin.err = os.MkdirTemp("", "cli-fakes")
		if cliSharedBin.err != nil {
			return
		}
		for name, body := range cliFakeBodies {
			if cliSharedBin.err = os.WriteFile(filepath.Join(cliSharedBin.dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); cliSharedBin.err != nil {
				return
			}
		}
	})
	if cliSharedBin.err != nil {
		t.Fatal(cliSharedBin.err)
	}
	t.Setenv(paths.AgentBinDirEnv, cliSharedBin.dir)
}

var cliFakeBodies = map[string]string{
	"claude": "cat > /dev/null\n" +
		`printf '%s\n' '{"type":"system","subtype":"init","session_id":"sc","model":"claude-sonnet-5-5"}'` + "\n" +
		`printf '%s\n' '{"type":"assistant","message":{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"hello"}]}}'` + "\n" +
		`printf '%s\n' '{"type":"result","result":"hello","usage":{"input_tokens":3,"output_tokens":2}}'`,
	"codex": `[ "$1" = login ] && { echo "Logged in using ChatGPT"; exit 0; }` + "\n" + "cat > /dev/null; echo hello",
	"gemini": "cat > /dev/null\n" +
		`printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"hello"}}'` + "\n" +
		`printf '%s\n' '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"hello","num_turns":1,"usage":{"input_tokens":3,"output_tokens":2}}}'`,
	"opencode": "true\n" +
		`printf '%s\n' '{"type":"text","sessionID":"so","part":{"text":"hello"}}'` + "\n" +
		`printf '%s\n' '{"type":"step_finish","sessionID":"so","part":{"tokens":{"Input":3,"Output":2}}}'`,
}

// cliMarker is a fake child that records its invocation (never a `login` probe) by touching a file.
func cliMarker(t *testing.T, vendor, body string) string {
	t.Helper()
	skipWithoutSh(t)
	marker := filepath.Join(t.TempDir(), vendor+".ran")
	bin := pathstest.FakeVendor(t, vendor, `[ "$1" = login ] && { echo "Logged in using ChatGPT"; exit 0; }`+"\n"+
		"touch "+marker+"\n"+body)
	if vendor == "claude" {
		t.Setenv(paths.AgentBinDirEnv, filepath.Dir(bin))
	}
	return marker
}

var profileFor = map[string]string{"claude": "", "codex": "chatgpt", "gemini": "", "opencode": ""}

func decodeEnvelope(t *testing.T, out string) map[string]any {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
		t.Fatalf("stdout is not one JSON envelope: %v\n%s", err, out)
	}
	return env
}

// Every agent's --format json success emits the one standard envelope.
func TestEnvelopeContractSuccess(t *testing.T) {
	cliEnv(t)
	cliFakes(t)
	noUsage := map[string]bool{"codex": true}
	for _, name := range []string{"claude", "codex", "gemini", "opencode"} {
		t.Run(name, func(t *testing.T) {
			code, out, stderr := runCLI(t, "ask", "--agent", name, "--profile", profileFor[name], "--fallback", "none", "--native", "--format", "json", "say hello")
			if code != 0 {
				t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out, stderr)
			}
			env := decodeEnvelope(t, out)
			checkSuccessEnvelopeFields(t, env, name)
			checkSuccessEnvelopeUsage(t, env, name, noUsage[name])
		})
	}
}

func checkSuccessEnvelopeFields(t *testing.T, env map[string]any, name string) {
	t.Helper()
	if env["schema"] != float64(1) {
		t.Errorf("schema = %v, want 1", env["schema"])
	}
	if env["status"] != "ok" {
		t.Errorf("status = %v, want ok", env["status"])
	}
	if env["agent"] != name {
		t.Errorf("agent = %v, want %s", env["agent"], name)
	}
	// opencode on its own login picks its own model and reports none; the key must still be present.
	if m, ok := env["model"].(string); !ok || (m == "" && name != "opencode") {
		t.Errorf("model = %v, want non-empty", env["model"])
	}
	if id, _ := env["dispatch_id"].(string); id == "" {
		t.Errorf("dispatch_id = %v, want non-empty", env["dispatch_id"])
	}
}

func checkSuccessEnvelopeUsage(t *testing.T, env map[string]any, name string, noUsage bool) {
	t.Helper()
	if v, ok := env["fallback_from"]; !ok || v != nil {
		t.Errorf("fallback_from = %v (present=%v), want explicit null", v, ok)
	}
	// A fake run can finish in under 1 ms, so 0 is a valid truncated duration.
	if d, ok := env["duration_ms"].(float64); !ok || d < 0 {
		t.Errorf("duration_ms = %v, want a number >= 0", env["duration_ms"])
	}
	if noUsage {
		if v, ok := env["usage"]; !ok || v != nil {
			t.Errorf("usage = %v (present=%v), want explicit null: %s reports none", v, ok, name)
		}
	} else if _, ok := env["usage"].(map[string]any); !ok {
		t.Errorf("usage = %v, want an object", env["usage"])
	}
}

// A resume whose launch fails returns an error and never runs another agent's engine.
func TestResumeNeverFallsBack(t *testing.T) {
	cliEnv(t)
	codexRan := cliMarker(t, "codex", "echo 'codex: boom' >&2; exit 1")
	others := map[string]string{
		"claude":   cliMarker(t, "claude", "exit 1"),
		"agy":      cliMarker(t, "agy", "exit 1"),
		"opencode": cliMarker(t, "opencode", "exit 1"),
	}
	code, out, stderr := runCLI(t, "ask", "--agent", "codex", "--session", "sess-1", "continue please")
	if code == 0 {
		t.Errorf("exit = 0, want non-zero: the resumed session's launch failed\nstdout: %s", out)
	}
	if _, err := os.Stat(codexRan); err != nil {
		t.Fatalf("the codex agent was never reached (%v); the test proves nothing\nstderr: %s", err, stderr)
	}
	for name, marker := range others {
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("resume fell back and ran %s; a session belongs to one agent\nstderr: %s", name, stderr)
		}
	}
}

// --profile given to resume reaches the agent's target resolution instead of being dropped.
func TestResumeForwardsProfile(t *testing.T) {
	cliEnv(t)
	cliMarker(t, "codex", "echo ok")
	code, out, stderr := runCLI(t, "ask", "--agent", "codex", "--session", "sess-1", "--profile", "no-such-profile", "continue")
	if code == 0 {
		t.Errorf("exit = 0, want non-zero for an unknown --profile\nstdout: %s", out)
	}
	if !strings.Contains(stderr+out, "no-such-profile") {
		t.Errorf("output never names the --profile given to resume:\nstdout: %s\nstderr: %s", out, stderr)
	}
}

// Every usage failure in --format json mode prints one parseable error envelope and keeps its exit code.
func TestJSONModeFailuresPrintEnvelope(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		code int
	}{
		{"conflicting tools flags", []string{"ask", "--format", "json", "--tools", "--no-tools", "hi"}, 2},
		{"invalid fallback", []string{"ask", "--format", "json", "--fallback", "bogus", "hi"}, 2},
		{"missing prompt", []string{"ask", "--format", "json"}, 2},
		{"retry of unknown id", []string{"ask", "--format", "json", "--retry", "no-such-id"}, 1},
	}
	cliEnv(t)
	cliFakes(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, stderr := runCLI(t, c.argv...)
			if code != c.code {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, c.code, out, stderr)
			}
			env := decodeEnvelope(t, out)
			if env["status"] != "error" {
				t.Errorf("status = %v, want error: %s", env["status"], out)
			}
			e, ok := env["error"].(map[string]any)
			if !ok || e["message"] == "" {
				t.Fatalf("error = %#v, want {kind,message}", env["error"])
			}
			if c.name != "retry of unknown id" && e["kind"] != "usage" {
				t.Errorf("error.kind = %v, want usage", e["kind"])
			}
		})
	}
}

// Prepare's refusal of an old <AGENT>_MODEL=<profile>:<model> pin (ErrModelRoute over a PrefixError) exits 2.
func TestPrepareExitCodePrefixedPin(t *testing.T) {
	cliEnv(t)
	t.Setenv("CODEX_MODEL", "auto:opus")
	q := agent.QueryFor(t.Context(), agent.ModelQuery{Agent: "codex"})
	_, err := agent.ResolveModel(nil, q.Route, q.Model, q, time.Now())
	if got := prepareExitCode(err); got != 2 {
		t.Errorf("prepareExitCode(%v) = %d, want 2", err, got)
	}
}

// An unknown --profile is a caller error: all five agents report an error envelope of kind usage, not fatal.
func TestUnknownProfileErrorEnvelopeIsUsageKindForAllAgents(t *testing.T) {
	cliEnv(t)
	cliFakes(t)
	for _, name := range []string{"claude", "codex", "copilot", "gemini", "opencode"} {
		t.Run(name, func(t *testing.T) {
			code, out, stderr := runCLI(t, "ask", "--agent", name, "--profile", "nosuch", "--fallback", "none", "--format", "json", "x")
			if code != 1 {
				t.Errorf("exit = %d, want 1\nstderr: %s", code, stderr)
			}
			env := decodeEnvelope(t, out)
			if env["status"] != "error" {
				t.Errorf("status = %v, want error", env["status"])
			}
			e, _ := env["error"].(map[string]any)
			if e["kind"] != "usage" {
				t.Errorf("error.kind = %v, want usage: %s", e["kind"], out)
			}
			if m, _ := e["message"].(string); m == "" {
				t.Errorf("error.message = %v, want non-empty", e["message"])
			}
		})
	}
}

func TestAskJSONStdoutFailureExitsNonzero(t *testing.T) {
	cliEnv(t)
	cliFakes(t)
	args := []string{"--agent", "claude", "--fallback", "none", "--format", "json", "say hello"}
	if code, out := captureAskStdout(t, args...); code != 0 {
		t.Fatalf("healthy stdout: exit %d, output %q", code, out)
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if os.IsNotExist(err) {
		t.Skip("/dev/full is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := full.Close(); err != nil {
			t.Error(err)
		}
	})
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		previous := os.Stdout
		os.Stdout = full
		defer func() { os.Stdout = previous }()
		return Cmd(args)
	})
	if code != 1 || !strings.Contains(stderr, "no space left on device") {
		t.Fatalf("full stdout: exit %d, stderr %q; want exit 1 reporting the write error", code, stderr)
	}
	if records := agent.RecentRecords(1); len(records) != 1 || records[0].Status != "ok" {
		t.Fatalf("dispatch must succeed independently of stdout: %+v", records)
	}
}

const acmeProvider = `"providers":{"openai":{"acme":{"protocol":"openai","base_url":"https://acme.example/v1","auth":{"type":"none"}}}}`

// writeFixtureFile creates path (with parents) holding content.
func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// A route refusal concludes a job's own record, records a prompted task once with its request, and none without a task.
func TestRefuseRecords(t *testing.T) {
	cases := []struct {
		name, prompt, batch string
		job                 bool
		want                int
	}{
		{"prompted task", "fix the parser", "", false, 1},
		{"blank prompt", "  ", "", false, 0},
		{"batch base", "fix the parser", "tasks.jsonl", false, 0},
		{"background job", "job task", "", true, 1},
	}
	for _, c := range cases {
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		fs, f := askFlagSet()
		f.batchSrc = c.batch
		r := (&askRun{ctx: t.Context(), ag: "codex", prompt: c.prompt}).takeFlags(fs, f)
		r.conf.tools = true
		if c.job { // a running job record: the refusal must conclude it, never add a second
			rec := agent.ClaimRecord("codex", agent.RunOptions{Prompt: c.prompt, Tools: true}, time.Now())
			r.jobRec = &rec
		}
		if code, _ := refuse(r, &agent.PreflightError{}, route.FallbackNone); code != 1 {
			t.Fatalf("%s: exit %d, want 1", c.name, code)
		}
		recs, err := agent.ReadRecent(5)
		if err != nil || len(recs) != c.want {
			t.Fatalf("%s: records = %d, %v, want %d", c.name, len(recs), err, c.want)
		}
		if c.want == 1 && (recs[0].Status != "error" || recs[0].Request.Prompt != c.prompt || !recs[0].Request.Tools) {
			t.Errorf("%s: record status %q prompt %q tools %v, want this ask's failed record", c.name, recs[0].Status, recs[0].Request.Prompt, recs[0].Request.Tools)
		}
	}
}

// A job restores auto provenance; a retry must not grant failover to a newly typed route or inherited fence.
func TestMarkAutoReplayRoute(t *testing.T) {
	for _, tc := range []struct {
		name              string
		job, typed, fence bool
		want              string
	}{
		{"job", true, false, false, "dev"},
		{"retry", false, false, false, "dev"},
		{"typed route", false, true, false, ""},
		{"overlay fence", false, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &askRun{ctx: withValues(t.Context(), confinement(t.Context(), "databricks", "dev")),
				f: &askFlags{retry: "record"}, replayed: agent.RunOptions{AutoArm: true}, flagRoute: tc.typed}
			if tc.job {
				r.jobRec = &agent.Record{Request: r.replayed}
				r.f.retry = ""
			}
			if tc.fence {
				r.ov.Provider, r.ov.Profile = "databricks", "dev"
			}
			r.markAuto(false, false)
			if r.auto != tc.want {
				t.Fatalf("auto = %q, want %q", r.auto, tc.want)
			}
			wantProvider := ""
			if tc.want != "" {
				wantProvider = router.RouteDatabricks
			}
			if got := agent.AutoFailoverProvider(r.ctx); got != wantProvider {
				t.Fatalf("failover = %q, want %q", got, wantProvider)
			}
		})
	}
}

func TestJoinRecallDefersBackgroundToJobChild(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "HOME", "PATH"} {
		t.Setenv(k, dir)
	}
	bank := filepath.Join(paths.MemoryStoreDir(), "conventions.md")
	if err := os.MkdirAll(filepath.Dir(bank), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bank, []byte("# Conventions\n\n- deploy pipeline staging signoff rule <!-- id:00000001 -->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := "stage the deploy pipeline staging signoff rollout " + strings.Repeat("and verify the result ", 10)
	parent := &askRun{ctx: t.Context(), f: &askFlags{background: true}, conf: runConf{tools: true}}
	if got := parent.joinRecall(false, task)(); strings.Contains(got, "<memory-recall>") {
		t.Fatalf("background parent attached recall: %q", got)
	}
	child := &askRun{ctx: t.Context(), f: &askFlags{}, conf: runConf{tools: true}, jobRec: &agent.Record{ID: "job-1"}}
	withLoop := agent.MarkReviewLoop(agent.RunOptions{Tools: true, Prompt: task}).Prompt
	if got := child.joinRecall(false, withLoop)(); strings.Count(got, "<memory-recall>") != 1 || strings.Contains(got, agent.ReviewLoopRule) {
		t.Fatalf("job child recall = %q, want one recall block on the base prompt", got)
	}
	if child.jobRec == nil || child.jobRec.ID != "job-1" {
		t.Fatalf("jobRec not restored: %+v", child.jobRec)
	}
}
