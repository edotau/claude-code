package ask

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/route"
)

// A failed job's stderr tail may carry a key; result must not echo it raw.
func TestResultExitRedactsError(t *testing.T) {
	const key = "Zorbly-Quexmint-Pafflewod-Gruntle"
	redact.StubValues(t, []string{key})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	rc := resultExit(agent.Record{Status: "error", Error: "401 bad key " + key})
	os.Stderr = orig
	w.Close()
	out, _ := io.ReadAll(r)
	if rc != 1 || strings.Contains(string(out), key) {
		t.Errorf("rc=%d stderr=%q; want 1 and no raw key", rc, out)
	}
}

// A job that finished on its own between the read and the cancel is reported as finished, not cancelled.
func TestCancelJobReportsConcurrentFinish(t *testing.T) {
	const id = "20261118T150806.000-claude"
	old := cancelDispatch
	t.Cleanup(func() { cancelDispatch = old })
	cancelDispatch = func(context.Context, string, string, string) (agent.CancelResult, error) {
		return agent.CancelResult{ID: id, Status: "error", AlreadyFinished: true}, nil
	}
	rc, out, _ := hosttest.CaptureOutput(t, func() int { return CancelJob("agents cancel", "claude", id, "") })
	if want := id + " already finished: error\n"; rc != 0 || out != want {
		t.Errorf("rc=%d stdout=%q, want 0 and %q", rc, out, want)
	}
}

func TestLiveProviderRetainedInHolderRecord(t *testing.T) {
	vaulttest.Use(t)
	cliEnv(t)
	cliFakes(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{"live-test":{"preset":"databricks","host":"https://test.cloud.databricks.com","auth":{"type":"pat"}}}}}`)
	vaulttest.Secret(t, "DATABRICKS_LIVE_TEST_PAT", "test-pat")
	code, out, stderr := runCLI(t, "ask", "--live", "--agent", "gemini", "--provider", "databricks", "--profile", "live-test", "--format", "json")
	if code != 1 {
		t.Fatalf("exit %d, want refused test-binary spawn\n%s\n%s", code, out, stderr)
	}
	recs := agent.RecentRecords(2)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want one saved holder request\n%s\n%s", recs, out, stderr)
	}
	if !recs[0].Live || recs[0].Request.Provider != "live-test" || recs[0].Request.Lead != "" { // live Build reads Provider
		t.Fatalf("holder request = %+v, want provider live-test and no lead", recs[0])
	}
}

func TestAbandonLiveReportsCancelFailureWithoutMarkingRecord(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Cleanup(agent.StubPollStepForTest(time.Millisecond)) // the refused pid's argv is re-read 5 times before Cancel fails
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "hi"}, time.Now())
	rec.PID = os.Getpid() // Cancel refuses this non-holder process before sending any signal.
	rec.Log = filepath.Join(t.TempDir(), "holder.log")
	rec.Status = "running"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("socket never appeared")
	err := abandonLive(&rec, cause)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "stop failed") {
		t.Fatalf("abandonLive = %v, want readiness cause and cancel failure", err)
	}
	got, err := agent.LoadRecord(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != "running" || got.Status != "running" || got.Error != "" {
		t.Fatalf("record = %+v (in-memory status %q), want unchanged running record", got, rec.Status)
	}
}

// A holder that never became ready leaves its record marked error with the cause, not running.
func TestAbandonLiveMarksRecordFailed(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "hi"}, time.Now())
	rec.Status = "running"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	abandonLive(&rec, errors.New("socket never appeared"))
	got, err := agent.LoadRecord(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "error" || got.Error != "socket never appeared" {
		t.Errorf("record = status %q error %q, want error / cause", got.Status, got.Error)
	}
}

// A live session keeps its flags.
func TestLiveRequestCarriesFlags(t *testing.T) {
	c := runConf{tools: true, noTools: true, fleet: true, enableMemory: true}
	got := liveRequest(t.Context(), &askRun{f: &askFlags{}, conf: c}, "claude")
	if !got.Tools || !got.NoTools || !got.Fleet || !got.EnableMemory {
		t.Errorf("live request lost a flag: %+v", got)
	}
}

// A live holder runs one hop with no chain: an inherited confinement's profile beats the typed or pinned one.
func TestLiveRequestStartsOnConfinedProfile(t *testing.T) {
	vaulttest.Use(t)
	for _, tc := range []struct{ confinement, typed, want string }{
		{"databricks:qa", "dev", "qa"},
		{"openai:acme", "", "acme"},
		{"", "dev", "dev"}, // unconfined: the typed profile stands
	} {
		confine(t, tc.confinement)
		if tc.confinement == "" {
			t.Setenv(route.OverlayVar, "")
		}
		if got := liveRequest(t.Context(), &askRun{f: &askFlags{}, conf: runConf{profile: tc.typed}}, "gemini").Provider; got != tc.want {
			t.Errorf("confinement %q, typed %q: Provider = %q, want %q", tc.confinement, tc.typed, got, tc.want)
		}
	}
}

// --live --user logs the identity on the request the holder will serve (the spawn itself is refused under go test).
func TestStartLiveRecordsIdentity(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv(paths.AgentBinDirEnv, filepath.Join(dir, "bin"))
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := askFlags{}
	if code, _, _ := hosttest.CaptureOutput(t, func() int { return startLive(t.Context(), &askRun{f: &f}, "claude", "user", "json") }); code != 1 {
		t.Fatalf("startLive = %d, want 1 (test binary is not relaunched)", code)
	}
	recs := agent.RecentRecords(1)
	if len(recs) != 1 || recs[0].Request.Identity != "user" || !recs[0].Live {
		t.Fatalf("records = %+v, want one live record with Identity user", recs)
	}
}

// Unsupported requests refuse at every lifecycle boundary before a record or child exists.
func TestPermissionLifecycleRefusesUnsupported(t *testing.T) {
	vaulttest.Use(t)
	cliEnv(t)
	for _, mode := range []string{"foreground", "background", "job", "batch", "live"} {
		t.Run(mode, func(t *testing.T) {
			checkPermissionBoundary(t, mode)
			if recs := agent.RecentRecords(10); len(recs) != 0 {
				t.Fatalf("%s saved records before refusal: %+v", mode, recs)
			}
		})
	}
}

func checkPermissionBoundary(t *testing.T, mode string) {
	t.Helper()
	req := agent.RunOptions{Agent: "codex", Prompt: "proof", NoTools: true}
	switch mode {
	case "batch":
		checkBatchBoundary(t, req)
	default:
		checkCLIBoundary(t, mode, req)
	}
}

func checkBatchBoundary(t *testing.T, req agent.RunOptions) {
	t.Helper()
	_, _, err := lineRequest(parsedLine{N: 1, Task: batchLine{Prompt: "proof"}}, "codex", req)
	if err == nil || !strings.Contains(err.Error(), "--no-tools") {
		t.Fatalf("batch refusal = %v", err)
	}
}

// checkCLIBoundary runs the foreground, background, job or live entry and expects exit 2 naming --no-tools.
func checkCLIBoundary(t *testing.T, mode string, req agent.RunOptions) {
	t.Helper()
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		if mode == "live" {
			return startLive(t.Context(), &askRun{f: &askFlags{}, conf: runConf{noTools: true}}, "codex", "", "json")
		}
		fs, _ := askFlagSet()
		var job *agent.Record
		if mode == "job" {
			job = &agent.Record{Request: req}
		}
		r := (&askRun{jobRec: job, out: io.Discard}).takeFlags(fs, &askFlags{format: "json", background: mode == "background"})
		r.conf.name = "codex"
		return r.prepareAndRun(context.Background(), req)
	})
	if code != 2 || !strings.Contains(stderr, "--no-tools") {
		t.Fatalf("%s refusal = %d, %s", mode, code, stderr)
	}
}

// jobsEnv gives the test its own dispatch store and a working directory that is its repo.
func jobsEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
}

// seedJob saves a codex record in this repo whose log holds body; a running one gets pid (this process when 0).
func seedJob(t *testing.T, age time.Duration, status, body string, pid int) agent.Record {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rec := agent.NewRecord("codex", agent.RunOptions{Prompt: "seed " + status}, time.Now().Add(-age))
	rec.Repo, rec.Status, rec.Log = cwd, status, filepath.Join(cwd, rec.ID+".log")
	if status == "running" {
		rec.PID = pid
	}
	if err := os.WriteFile(rec.Log, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	return rec
}

// finishAfter appends more to rec's log, then finishes it with runErr, once d has passed.
func finishAfter(rec agent.Record, d time.Duration, more string, runErr error) <-chan error {
	done := make(chan error, 1)
	go func() {
		time.Sleep(d)
		f, err := os.OpenFile(rec.Log, os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.WriteString(more)
			err = errors.Join(err, f.Close())
		}
		rec.Finish(wire.Result{SessionID: "sess-1"}, runErr, d)
		done <- errors.Join(err, rec.Save())
	}()
	return done
}

func runResult(t *testing.T, o ResultOptions) (code int, stdout, stderr string) {
	t.Helper()
	return hosttest.CaptureOutput(t, func() int { return Result(o) })
}

// result -f streams the log as the job writes it, then closes with the ask line and resume hint, not the log again.
func TestResultFollowStreamsLogThenTrailer(t *testing.T) {
	jobsEnv(t)
	rec := seedJob(t, time.Minute, "running", "first\n", os.Getpid())
	done := finishAfter(rec, 25*time.Millisecond, "second\n", nil)
	code, out, stderr := runResult(t, ResultOptions{Agent: "codex", Follow: true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr %q, want 0", code, stderr)
	}
	if !strings.HasPrefix(out, "first\nsecond\n") || strings.Count(out, "first") != 1 || !strings.Contains(out, "session: sess-1") {
		t.Errorf("stdout = %q, want the log once, then the session trailer", out)
	}
}

// A followed job that errors exits 1 with its error, and a followed job whose process vanished is reported lost.
func TestResultFollowErroredAndLost(t *testing.T) {
	hosttest.SkipOnWindows(t, "unix tools")
	jobsEnv(t)
	rec := seedJob(t, time.Minute, "running", "work\n", os.Getpid())
	done := finishAfter(rec, 25*time.Millisecond, "", errors.New("boom"))
	code, _, stderr := runResult(t, ResultOptions{Agent: "codex", Follow: true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code != 1 || !strings.Contains(stderr, "boom") {
		t.Errorf("errored: exit %d stderr %q, want 1 naming boom", code, stderr)
	}

	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	lost := seedJob(t, 0, "running", "", gone.Process.Pid)
	code, _, stderr = runResult(t, ResultOptions{Agent: "codex", Ref: lost.ID, Follow: true})
	if code != 1 || !strings.Contains(stderr, "is lost") {
		t.Errorf("lost: exit %d stderr %q, want 1 and \"is lost\"", code, stderr)
	}
}

// With json the envelope is the only output: a followed job waits for the end and streams no log ahead of it.
func TestResultFollowJSONPrintsOnlyEnvelope(t *testing.T) {
	jobsEnv(t)
	rec := seedJob(t, time.Minute, "running", "first\n", os.Getpid())
	done := finishAfter(rec, 25*time.Millisecond, "second\n", nil)
	code, out, _ := runResult(t, ResultOptions{Agent: "codex", Follow: true, Format: "json"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code != 0 || !json.Valid([]byte(out)) {
		t.Errorf("exit %d stdout %q, want exactly one JSON envelope", code, out)
	}
}

// A carrier streams its child's events, a takeover and Pi's events, each tagged via, then its own closing result.
func TestResultEventsForwardsChildLines(t *testing.T) {
	jobsEnv(t)
	rec := seedJob(t, time.Minute, "ok", "", 0)
	rec.Request.Carry = true
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	child := seedJob(t, 30*time.Second, "ok", "", 0)
	child.Parent = rec.ID
	if err := child.Save(); err != nil {
		t.Fatal(err)
	}
	pi := seedJob(t, 20*time.Second, "ok", "", 0)
	pi.Parent = rec.ID
	if err := pi.Save(); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{ // lines as a live carried run wrote them, host made up
		child.EventsPath(): `{"schema":1,"agent":"opencode","host":"devhost","seq":2,"t_ms":36,"type":"tool_use","tool":{"name":"read","id":"c1"}}` + "\n" +
			`{"schema":1,"agent":"opencode","host":"devhost","seq":5,"t_ms":0,"type":"result","status":"error"}` + "\n",
		pi.EventsPath():  `{"schema":1,"agent":"pi","host":"devhost","seq":1,"t_ms":9,"type":"text","text":"QuietMachine"}` + "\n",
		rec.EventsPath(): `{"schema":1,"host":"devhost","seq":1,"t_ms":0,"type":"result","status":"ok"}` + "\n",
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, out, stderr := runResult(t, ResultOptions{Ref: rec.ID, Events: true})
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr)
	}
	var got []string
	for _, ev := range decodeEvents(t, out) {
		got = append(got, ev.Type+"@"+ev.Via)
	}
	want := []string{"tool_use@" + child.ID, "takeover@" + pi.ID, "text@" + pi.ID, "result@"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("stream = %v, want %v", got, want)
	}
}

// --events copies the NDJSON event file as is, with no log trailer.
func TestResultEventsStreamsEventFile(t *testing.T) {
	jobsEnv(t)
	rec := seedJob(t, time.Minute, "ok", "log text\n", 0)
	const events = "{\"type\":\"a\"}\n{\"type\":\"b\"}\n"
	if err := os.WriteFile(rec.EventsPath(), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runResult(t, ResultOptions{Agent: "codex", Ref: rec.ID, Events: true})
	if code != 0 || out != events {
		t.Errorf("exit %d stdout %q, want the event file %q", code, out, events)
	}
}

// No id: the agent's newest finished job in this repo; a bare id finds its agent from the record; else a usage error.
func TestResultSelectsJob(t *testing.T) {
	jobsEnv(t)
	old := seedJob(t, 3*time.Minute, "ok", "old\n", 0)
	seedJob(t, 2*time.Minute, "ok", "new\n", 0)
	seedJob(t, time.Minute, "running", "busy\n", os.Getpid())
	for _, tc := range []struct {
		name string
		o    ResultOptions
		code int
		want string
	}{
		{"agent newest finished", ResultOptions{Agent: "codex"}, 0, "new\n"},
		{"bare id", ResultOptions{Ref: old.ID}, 0, "old\n"},
		{"neither", ResultOptions{}, 2, ""},
	} {
		code, out, _ := runResult(t, tc.o)
		if code != tc.code || !strings.HasPrefix(out, tc.want) || (tc.want != "" && strings.Contains(out, "busy")) {
			t.Errorf("%s: exit %d stdout %q, want exit %d starting %q", tc.name, code, out, tc.code, tc.want)
		}
	}
}

// Bare `agents status` lists recent dispatches as LogLine rows, or json records; an empty store says so.
func TestDispatchLogTextAndJSON(t *testing.T) {
	jobsEnv(t)
	if _, out, _ := hosttest.CaptureOutput(t, func() int { return DispatchLog("agents status", "text") }); !strings.Contains(out, "no dispatches logged yet") {
		t.Errorf("empty store stdout = %q, want the empty notice", out)
	}
	a := seedJob(t, 2*time.Minute, "ok", "", 0)
	b := seedJob(t, time.Minute, "error", "", 0)
	_, out, _ := hosttest.CaptureOutput(t, func() int { return DispatchLog("agents status", "text") })
	if !strings.Contains(out, a.ID) || !strings.Contains(out, b.ID) {
		t.Errorf("text stdout = %q, want both dispatch ids", out)
	}
	_, out, _ = hosttest.CaptureOutput(t, func() int { return DispatchLog("agents status", "json") })
	var recs []agent.Record
	if err := json.Unmarshal([]byte(out), &recs); err != nil || len(recs) != 2 {
		t.Errorf("json stdout = %q (%v), want two records", out, err)
	}
}

// send resumes a finished dispatch as a child with its posture; an expired wait or session-less one launches nothing.
func TestSendResumesFinishedDispatch(t *testing.T) {
	jobsEnv(t)
	t.Setenv("PATH", t.TempDir()) // no agent binary: the resume is recorded, then fails to start
	t.Setenv("HOME", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "outer")
	cwd, _ := os.Getwd()
	req := agent.RunOptions{Prompt: "first", Tools: true, Effort: "low", WorkDir: cwd}
	fin := agent.NewRecord("claude", req, time.Now().Add(-3*time.Hour))
	fin.Finish(wire.Result{SessionID: "sess-1"}, nil, time.Second)
	bare := agent.NewRecord("claude", req, time.Now().Add(-2*time.Hour))
	bare.Finish(wire.Result{}, nil, time.Second)
	busy := agent.NewRecord("claude", req, time.Now())
	busy.PID = os.Getpid()
	for _, r := range []agent.Record{fin, bare, busy} {
		if err := r.Save(); err != nil {
			t.Fatal(err)
		}
	}
	assertSendRefused(t, busy.ID, "timeout", 20*time.Millisecond, 3)
	assertSendRefused(t, bare.ID, "no session id", 0, 3)
	hosttest.CaptureOutput(t, func() int { return Send(fin.ID, "follow up", "json", 0) })
	recs := agent.RecentRecords(10)
	if len(recs) != 4 {
		t.Fatalf("%d records, want 4 (the resume is the only new one)", len(recs))
	}
	got := recs[0]
	if got.ID == fin.ID || got.Parent != fin.ID || got.Agent != "claude" || got.Depth != fin.Depth+1 {
		t.Errorf("resume record = id %s agent %s parent %q depth %d; want a new claude child of %s", got.ID, got.Agent, got.Parent, got.Depth, fin.ID)
	}
	assertResumedPosture(t, got.Request, cwd)
}

func assertSendRefused(t *testing.T, id, want string, timeout time.Duration, count int) {
	t.Helper()
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Send(id, "again", "text", timeout) })
	if code != 1 || !strings.Contains(stderr, want) || len(agent.RecentRecords(10)) != count {
		t.Fatalf("send %s: exit %d, stderr %q, %d records; want exit 1 naming %q and nothing launched",
			id, code, stderr, len(agent.RecentRecords(10)), want)
	}
}

func assertResumedPosture(t *testing.T, r agent.RunOptions, cwd string) {
	t.Helper()
	if !strings.HasPrefix(r.Prompt, "follow up") || r.SessionID != "sess-1" || !r.Tools || r.Effort != "low" || r.WorkDir != cwd {
		t.Errorf("resume request = %+v; want the record's session, tools, effort and workdir with the new prompt", r)
	}
}

func TestSendQueuesNoteUntilJobEnds(t *testing.T) {
	jobsEnv(t)
	defer func(d time.Duration) { sendPoll = d }(sendPoll)
	sendPoll = 5 * time.Millisecond
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "first"}, time.Now())
	rec.PID = os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		rec.Finish(wire.Result{SessionID: "sess-1"}, errors.New("original job failed"), time.Second)
		finished <- rec.Save()
	}()
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		return Send(rec.ID, "queued note", "json", 2*time.Second)
	})
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stderr, "job "+rec.ID+" running; note queued, resumes when it ends\n") {
		t.Errorf("stderr = %q, want queued notice first", stderr)
	}
	recs := agent.RecentRecords(2)
	if len(recs) != 2 || recs[0].Parent != rec.ID || recs[0].Request.Prompt != "queued note" ||
		recs[0].Request.SessionID != "sess-1" {
		t.Fatalf("resume records = %+v, want a child with the queued note and session", recs)
	}
	if code != 1 {
		t.Errorf("exit = %d, want child dispatch failure (no agent binary)", code)
	}
}

func TestSendParentFilesTheLiteralNoteOrSaysNoDispatcher(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "")
	t.Setenv(paths.SessionIDEnv, "main-sess")
	reg := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions")
	pid := strconv.Itoa(os.Getpid())
	if err := os.MkdirAll(reg, 0o700); err != nil || os.WriteFile(filepath.Join(reg, pid+".json"), []byte(`{"pid":`+pid+`,"sessionId":"main-sess"}`), 0o600) != nil {
		t.Fatal("register session", err)
	}
	for _, note := range []string{"done with x.go", "-", "@notes.txt"} {
		if code := NoteParent(note); code != 0 {
			t.Fatalf("NoteParent %q = %d, want 0", note, code)
		}
	}
	got, err := worktree.DrainErr("main-sess")
	if err != nil || len(got) != 3 || worktree.NoteText(got[0]) != "done with x.go" || worktree.NoteText(got[1]) != "-" || worktree.NoteText(got[2]) != "@notes.txt" {
		t.Fatalf("inbox = %+v, %v; want the three literal notes", got, err)
	}

	t.Setenv(paths.SessionIDEnv, "")
	if code := NoteParent("nobody"); code != 0 {
		t.Errorf("no parent: code %d, want 0", code)
	}
}

// A stalled, partial or quota job is a failure to `agents result`, like an error job.
func TestResultExitFailsCutoffStatuses(t *testing.T) {
	for _, st := range []string{"error", "stalled", "partial", "quota"} {
		if rc := resultExit(agent.Record{Status: st, Error: "cut off"}); rc != 1 {
			t.Errorf("status %q: rc = %d, want 1", st, rc)
		}
	}
	if rc := resultExit(agent.Record{Status: "ok"}); rc != 0 {
		t.Errorf("ok job: rc = %d, want 0", rc)
	}
}

func TestStreamChildrenPollsFastAndStopsWhenCarrierSettles(t *testing.T) {
	if childWait > 50*time.Millisecond || childWait < 20*time.Millisecond {
		t.Fatalf("childWait = %v, want 20-50ms", childWait)
	}
	oldWait, oldFind, oldAlive := childWait, findChild, carrierLive
	t.Cleanup(func() { childWait, findChild, carrierLive = oldWait, oldFind, oldAlive })
	looks := 0
	childWait = time.Millisecond
	findChild = func(string, map[string]bool) (agent.Record, bool) { looks++; return agent.Record{}, false }
	carrierLive = func(string) bool { return looks < 4 }
	if err := streamChildren(context.Background(), agent.Record{ID: "p"}, true, io.Discard); err != nil || looks != 4 {
		t.Fatalf("settled carrier: err=%v looks=%d, want nil and 4", err, looks)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	carrierLive = func(string) bool { return true }
	if err := streamChildren(ctx, agent.Record{ID: "p"}, true, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: err=%v, want context.Canceled", err)
	}
}

// A finished direct pi ask (runner pi, agent pi) owns its session; a pi-carried claude ask does not.
func TestCheckResumablePiOwnSession(t *testing.T) {
	own := agent.Record{ID: "1-pi", Agent: "pi", Runner: "pi", SessionID: "s"}
	if err := checkResumable(own); err != nil {
		t.Errorf("direct pi ask refused: %v", err)
	}
	carried := agent.Record{ID: "2-claude", Agent: "claude", Runner: "pi", RanAs: "pi", SessionID: "s"}
	if err := checkResumable(carried); err == nil {
		t.Error("pi-carried claude ask resumed as claude")
	}
}

func TestMsgToolsSendThenReadOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	call := func(sender, tool, args string) (string, error) {
		for _, tl := range msgTools(sender) {
			if tl.Name == tool {
				return tl.Call(context.Background(), json.RawMessage(args))
			}
		}
		t.Fatalf("no tool %s", tool)
		return "", nil
	}
	sent, err := call("a", "msg_send", `{"to":"#t","text":"hi"}`)
	first, _ := call("b", "msg_read", `{"chat":"#t"}`)
	again, _ := call("b", "msg_read", `{}`)
	_, badErr := call("a", "msg_send", `{"to":"nobody","text":"x"}`)
	if err != nil || sent != "#t 1 sent" || !strings.Contains(first, "#t 1 from a: hi") || again != "no new messages" || badErr == nil {
		t.Errorf("sent=%q err=%v first=%q again=%q badErr=%v", sent, err, first, again, badErr)
	}
}

// An env dispatch id that is stale or not an ancestor is ignored, so --from stays required outside a session.
func TestMsgDispatchIgnoresStaleID(t *testing.T) {
	vaulttest.Use(t)
	rec := agent.NewRecord("codex", agent.RunOptions{}, time.Now())
	rec.Status, rec.PID = "running", os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(proc.DispatchIDEnv, rec.ID)
	if got, ok := msgDispatch(); !ok || got.Agent != "codex" {
		t.Fatalf("live dispatch = %+v, %v", got, ok)
	}
	rec.PID = 1
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if _, ok := msgDispatch(); ok {
		t.Fatal("accepted a dispatch that is no ancestor")
	}
}

func TestMsgSendCallParentNote(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if text, err := msgSendCall("claude", json.RawMessage(`{"to":"@parent","text":"progress"}`)); err != nil || text != "no dispatcher to notify" {
		t.Fatalf("parent note = %q, %v", text, err)
	}
	if _, err := msgSendCall("claude", json.RawMessage(`{"to":"@parent","text":"x","files":["f"]}`)); err == nil {
		t.Fatal("parent note swallowed an attachment")
	}
}

func TestChatRosterJSONAndVendorFamilies(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#discover", "alpha", "hello", nil); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return RosterMsg("codex", "json") })
	var roster ChatRoster
	if code != 0 || json.Unmarshal([]byte(out), &roster) != nil || roster.Self != "codex" {
		t.Fatalf("roster: exit %d: %s %s", code, out, stderr)
	}
	if len(roster.Chats) != 2 || roster.Chats[0].Unread != 1 || len(roster.Peers) != 6 {
		t.Fatalf("roster = %+v", roster)
	}
	assertChatJSONKeys(t, out, "chats", []string{"chat", "kind", "unread", "total", "members", "last_seq", "last_ts", "last_from", "last_text"})
	assertChatJSONKeys(t, out, "peers", []string{"name", "kind", "online", "status", "model", "cwd", "pid", "dispatch_id"})
	assertOfflineVendors(t, roster.Peers)
}

func assertOfflineVendors(t *testing.T, peers []worktree.PeerInfo) {
	t.Helper()
	for _, peer := range peers {
		if peer.Online || peer.Kind != "vendor" || peer.Status != "offline" {
			t.Fatalf("offline vendor = %+v", peer)
		}
	}
}

func assertChatJSONKeys(t *testing.T, raw, field string, want []string) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatal(err)
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(envelope[field], &entries); err != nil || len(entries) == 0 {
		t.Fatalf("%s entries: %s, %v", field, raw, err)
	}
	got := []string{}
	for key := range entries[0] {
		got = append(got, key)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s keys = %v, want %v", field, got, want)
	}
}

func TestVendorPeersIncludesRunningDispatchMetadata(t *testing.T) {
	recs := []agent.Record{
		{ID: "live-one", Agent: "codex", Status: "running", PID: 123,
			Request: agent.RunOptions{Model: "model", WorkDir: "/repo"}},
		{ID: "live-two", Agent: "codex", Status: "running"},
		{ID: "finished", Agent: "gemini", Status: "ok"},
		{ID: "session", Agent: "claude", Status: "running"},
	}
	peers := vendorPeers(recs)
	if len(peers) != 7 || peers[0].DispatchID != "live-one" || peers[0].Model != "model" || peers[0].Cwd != "/repo" {
		t.Fatalf("vendor peers = %+v", peers)
	}
	if !peers[0].Online || peers[0].PID != 123 || peers[1].Name != "codex" {
		t.Fatalf("running vendors = %+v", peers[:2])
	}
}

func TestHistoryMsgJSONPeekAndJoin(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#thread", "alpha", "own", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.PostMsg("#thread", "beta", "reply", nil); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return HistoryMsg("#thread", "alpha", "json", 10, true) })
	var history worktree.ChatHistory
	if code != 0 || json.Unmarshal([]byte(out), &history) != nil || len(history.Messages) != 2 {
		t.Fatalf("history: exit %d: %s %s", code, out, stderr)
	}
	assertChatJSONKeys(t, out, "messages", []string{"schema", "seq", "ts", "from", "text", "files", "read_by", "unread"})
	unread, err := worktree.ReadMsgs("#thread", "alpha")
	if err != nil || len(unread) != 1 || unread[0].Text != "reply" {
		t.Fatalf("peek consumed inbox = %v, %v", unread, err)
	}
}

func TestJoinMsgEnrollsReader(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	code, _, _ := hosttest.CaptureOutput(t, func() int { return JoinMsg("#thread", "pi") })
	rooms, err := worktree.ChatsFor("pi")
	if code != 0 || err != nil || !slices.Contains(rooms, "#thread") {
		t.Fatalf("join = %d, %v, %v", code, rooms, err)
	}
}

func TestMsgMCPHistoryAndRoster(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#context", "alpha", "own", nil); err != nil {
		t.Fatal(err)
	}
	for _, tool := range msgTools("alpha") {
		if tool.Name == "msg_roster" {
			out, err := tool.Call(t.Context(), json.RawMessage(`{}`))
			var roster ChatRoster
			if err != nil || json.Unmarshal([]byte(out), &roster) != nil || roster.Self != "alpha" {
				t.Fatalf("MCP roster = %s, %v", out, err)
			}
		}
	}
}

func TestMsgMCPHistory(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#context", "alpha", "own", nil); err != nil {
		t.Fatal(err)
	}
	out, err := msgReadCall("alpha", json.RawMessage(`{"chat":"#context","history":1,"peek":true}`))
	var history worktree.ChatHistory
	if err != nil || json.Unmarshal([]byte(out), &history) != nil || len(history.Messages) != 1 {
		t.Fatalf("MCP history = %s, %v", out, err)
	}
	if _, err := msgReadCall("alpha", json.RawMessage(`{"history":1}`)); !errors.Is(err, worktree.ErrMsgInput) {
		t.Fatalf("history without chat = %v", err)
	}
}

func TestMsgViewModes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cases := []struct {
		args    []string
		pos     []string
		code    int
		handled bool
	}{
		{nil, nil, 0, false},
		{[]string{"--join"}, []string{"#new"}, 0, true},
		{[]string{"--history", "0", "--peek"}, []string{"#new"}, 0, true},
		{[]string{"--roster"}, nil, 0, true},
		{[]string{"--peek"}, nil, 2, true},
		{[]string{"--join", "--roster"}, nil, 2, true},
		{[]string{"--chat", "#new"}, nil, 2, true},
	}
	for _, tc := range cases {
		fs := flag.NewFlagSet("msg", flag.ContinueOnError)
		view := MsgViewFlags(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		handled := false
		code, _, _ := hosttest.CaptureOutput(t, func() int {
			var code int
			code, handled = view.Run(tc.pos, "pi", "json", nil)
			return code
		})
		if code != tc.code || handled != tc.handled {
			t.Fatalf("%v: code %d, handled %v", tc.args, code, handled)
		}
	}
}

func TestMsgTUICommandUsesBundleOrTSX(t *testing.T) {
	hosttest.SkipOnWindows(t, "fake executable")
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "mods", "agents-chat", "tui")
	for _, entry := range []string{"index.tsx", "dist/index.mjs"} {
		if err := paths.AtomicWrite(filepath.Join(root, entry), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd, err := msgTUICommand("#room", "codex")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{filepath.Join(dir, "node")}
		if entry == "index.tsx" {
			want = append(want, "--import", "tsx")
		}
		want = append(want, filepath.Join(root, entry), "--chat", "#room", "--from", "codex", "--config-dir", dir)
		if !slices.Equal(cmd.Args, want) || cmd.Dir != root {
			t.Fatalf("TUI command = %v (cwd %s), want %v", cmd.Args, cmd.Dir, want)
		}
	}
}
