package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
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
	_ "github.com/edotau/claude-code/internal/driver/claude"
	_ "github.com/edotau/claude-code/internal/driver/codex"
	_ "github.com/edotau/claude-code/internal/driver/copilot"
	_ "github.com/edotau/claude-code/internal/driver/gemini"
	_ "github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestStampAgentsDiffBatchFlag(t *testing.T) {
	code, _, stderr := runAgents(t, "diff", "--batch")
	if code != 2 || !strings.Contains(stderr, "--batch need --check") {
		t.Fatalf("batch without check: exit %d stderr %q", code, stderr)
	}
	for _, flag := range agentsSpec().Sub["diff"].Flags {
		if flag.Name == "batch" && flag.IsBool {
			return
		}
	}
	t.Fatal("--batch missing from completion")
}

func TestAgentTransferInterspersedFlags(t *testing.T) {
	old := transferAgent
	t.Cleanup(func() { transferAgent = old })
	for _, tc := range []struct {
		args []string
		note string
		wait bool
	}{
		{[]string{"note", "--wait", "--source", "fixture.jsonl"}, "note", true},
		{[]string{"--source", "fixture.jsonl", "--", "--wait"}, "--wait", false},
	} {
		called := false
		transferAgent = func(name, source, note string, wait bool) int {
			called = true
			if name != "codex" || source != "fixture.jsonl" || note != tc.note || wait != tc.wait {
				t.Errorf("transfer = %q, %q, %q, %v", name, source, note, wait)
			}
			return 7
		}
		if code := agentTransfer("codex", tc.args); code != 7 || !called {
			t.Errorf("exit %d, called %v", code, called)
		}
	}
}

// cfgDir points CLAUDE_CONFIG_DIR at a fresh temp dir and returns it.
func cfgDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	return dir
}

// runAgents runs cmdAgents and returns its exit code, stdout and stderr.
func runAgents(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return hosttest.CaptureOutput(t, func() int { return cmdAgents(args) })
}

// okAgents runs cmdAgents, fails unless it exits 0, and returns stdout.
func okAgents(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := runAgents(t, args...)
	if code != 0 {
		t.Fatalf("agents %v: exit %d, stderr=%s", args, code, stderr)
	}
	return stdout
}

func checkLostDispatches(t *testing.T, paths []string) {
	t.Helper()
	for _, p := range paths {
		m := readDispatch(t, p)
		if m["status"] != "error" || m["error"] != "lost: process gone" {
			t.Errorf("%s: status/error = %v/%v, want error/lost: process gone", filepath.Base(p), m["status"], m["error"])
		}
		if m["duration_ms"] != float64(3000) || m["agent"] != "codex" {
			t.Errorf("%s: other fields not preserved: %v", filepath.Base(p), m)
		}
	}
}

// deadPID returns the pid of a child that has already exited and been reaped.
func deadPID(t *testing.T) int {
	hosttest.SkipOnWindows(t, "unix tools")
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skipf("no true binary: %v", err)
	}
	return cmd.Process.Pid
}

func readDispatch(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return m
}

// `agents cancel -h` documents --lost and --dry-run (line widths: TestHelpFormat).
func TestAgentsHelpDocumentsCancelLost(t *testing.T) {
	code, _, stderr := runAgents(t, "cancel", "-h")
	if code != 0 || !strings.Contains(stderr, "--lost") || !strings.Contains(stderr, "--dry-run") {
		t.Errorf("agents cancel help must document --lost and --dry-run: exit %d:\n%s", code, stderr)
	}
}

func TestCmdAgentsCancelLostDryRunChangesNothing(t *testing.T) {
	cfgDir(t)
	dead := writeDispatch(t, "20261024T000001.000-codex", "running", deadPID(t), time.Hour)
	marker := filepath.Join(paths.StateDir(), "agents-inflight", "agent-"+strconv.Itoa(deadPID(t))+"-toolu_dead")
	hosttest.WriteRel(t, filepath.Dir(marker), filepath.Base(marker), "")
	before, _ := os.ReadFile(dead)

	stdout := okAgents(t, "cancel", "--lost", "--dry-run")
	if after, _ := os.ReadFile(dead); string(after) != string(before) {
		t.Errorf("--dry-run rewrote the record:\n%s", after)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("--dry-run removed a marker: %v", err)
	}
	if !strings.Contains(stdout, "000001") {
		t.Errorf("--dry-run should still print what it would change, got %q", stdout)
	}
}

func TestCmdAgentsCancelLostMarkers(t *testing.T) {
	cfgDir(t)
	dir := filepath.Join(paths.StateDir(), "agents-inflight")
	deadM := filepath.Join(dir, "agent-"+strconv.Itoa(deadPID(t))+"-toolu_dead")
	survivors := []string{
		filepath.Join(dir, "agent-"+strconv.Itoa(os.Getpid())+"-toolu_live"),
		filepath.Join(dir, ".lock"),
		filepath.Join(dir, "notes.txt"),
	}
	for _, p := range append([]string{deadM}, survivors...) {
		hosttest.WriteRel(t, filepath.Dir(p), filepath.Base(p), "")
	}
	okAgents(t, "cancel", "--lost")
	if _, err := os.Stat(deadM); !os.IsNotExist(err) {
		t.Errorf("dead-owner marker should be removed (err=%v)", err)
	}
	for _, p := range survivors {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must survive cancel --lost: %v", filepath.Base(p), err)
		}
	}
}

func TestCmdAgentsCancelLostMarksLostDispatches(t *testing.T) {
	cfgDir(t)
	dead := writeDispatch(t, "20261024T000001.000-codex", "running", deadPID(t), time.Hour)
	live := writeDispatch(t, "20261024T000002.000-codex", "running", os.Getpid(), time.Hour)
	done := writeDispatch(t, "20261024T000003.000-codex", "ok", deadPID(t), time.Hour)
	young := writeDispatch(t, "20261024T000004.000-codex", "running", 0, 5*time.Second)
	old0 := writeDispatch(t, "20261024T000005.000-codex", "running", 0, 10*time.Minute)

	stdout := okAgents(t, "cancel", "--lost")
	checkLostDispatches(t, []string{dead, old0})
	for _, p := range []string{live, young} {
		if m := readDispatch(t, p); m["status"] != "running" {
			t.Errorf("%s: alive/in-grace record was reaped: %v", filepath.Base(p), m["status"])
		}
	}
	if m := readDispatch(t, done); m["status"] != "ok" || m["error"] != nil {
		t.Errorf("finished record touched: %v", m)
	}
	if !strings.Contains(stdout, "000001") {
		t.Errorf("cancel --lost output should name the reaped dispatch, got %q", stdout)
	}
}

func TestCmdAgentsCancelLostNothingToDo(t *testing.T) {
	cfgDir(t)
	okAgents(t, "cancel", "--lost")
}

// --detail is a superset of the default: a running dispatch from another repo stays listed.
func TestCmdAgentsTreeDetailKeepsRunningDispatches(t *testing.T) {
	cfgDir(t)
	writeDispatch(t, "20261024T000002.000-codex", "running", os.Getpid(), 72*time.Hour)
	if stdout := okAgents(t, "tree", "--detail", "--days", "1"); !strings.Contains(stdout, "000002") {
		t.Errorf("--detail dropped the running dispatch:\n%s", stdout)
	}
}

// `agents tree --format json` reads CLAUDE_CONFIG_DIR and emits the documented {sessions:[...]} schema.
func TestCmdAgentsTreeFormatJSON(t *testing.T) {
	dir := cfgDir(t)
	hosttest.WriteRel(t, dir, "projects/-Users-fake-repo/sess0001.jsonl",
		`{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"hello"},"cwd":"/Users/fake/repo","gitBranch":"main"}`)

	stdout := okAgents(t, "tree", "--days", "365", "--format", "json")
	var decoded struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(stdout), &decoded); err != nil {
		t.Fatalf("unmarshal stdout: %v\nstdout: %s", err, stdout)
	}
	if len(decoded.Sessions) != 1 || decoded.Sessions[0].ID != "sess0001" {
		t.Errorf("sessions = %+v, want one session sess0001", decoded.Sessions)
	}
}

// An unknown --format, removed --watch, and --jobs with --session are refused (exit 2) instead of running.
func TestCmdAgentsTreeRejectsBadFlags(t *testing.T) {
	cfgDir(t)
	for name, args := range map[string][]string{
		"unknown format":   {"tree", "--format", "xml"},
		"removed watch":    {"tree", "--watch"},
		"removed interval": {"tree", "--interval", "1s"},
		"jobs and session": {"tree", "--jobs", "--session", "s1"},
	} {
		if code, _, stderr := runAgents(t, args...); code != 2 || stderr == "" {
			t.Errorf("%s: exit %d stderr %q, want exit 2 with a message", name, code, stderr)
		}
	}
}

// agents tree --jobs lists active (running and unreaped lost) dispatches machine-wide without scanning sessions.
func TestCmdAgentsTreeJobsListsRunningAndLost(t *testing.T) {
	cfgDir(t)
	writeDispatch(t, "20261024T000002.000-codex", "running", os.Getpid(), 72*time.Hour)
	writeDispatch(t, "20261024T000004.000-gemini", "running", 2147483646, time.Hour)
	writeDispatch(t, "20261024T000003.000-codex", "ok", os.Getpid(), time.Minute)
	stdout := okAgents(t, "tree", "--jobs")
	for _, want := range []string{"active dispatches (1 running · 1 quiet · 1 lost)", "000002", "000004", "lost"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("--jobs missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "000003") {
		t.Errorf("finished dispatch listed by --jobs:\n%s", stdout)
	}
}

// agents tree --running lists running dispatches machine-wide, including other repos, ignoring --days.
func TestCmdAgentsTreeRunningListsDispatchesMachineWide(t *testing.T) {
	cfgDir(t)
	writeDispatch(t, "20261024T000002.000-codex", "running", os.Getpid(), 72*time.Hour)
	writeDispatch(t, "20261024T000003.000-codex", "ok", os.Getpid(), time.Minute)
	stdout := okAgents(t, "tree", "--days", "1", "--detail") // the default row carries no id
	if !strings.Contains(stdout, "000002") {
		t.Errorf("running dispatch from another repo missing:\n%s", stdout)
	}
	if strings.Contains(stdout, "000003") {
		t.Errorf("finished dispatch listed by default:\n%s", stdout)
	}
}

// The default text output renders a message when no sessions are in scope.
func TestCmdAgentsTreeTextNoSessions(t *testing.T) {
	cfgDir(t)
	if stdout := okAgents(t, "tree"); stdout == "" {
		t.Error("expected a \"no sessions in scope\" message on stdout")
	}
}

func writeDispatch(t *testing.T, id, status string, pid int, age time.Duration) string {
	t.Helper()
	p := filepath.Join(paths.StateDir(), "dispatch", id+".json")
	rec := map[string]any{"id": id, "time": time.Now().Add(-age).UTC().Format(time.RFC3339Nano), "agent": "codex",
		"request": map[string]any{}, "status": status, "pid": pid, "repo": "/some/other/repo", "duration_ms": 3000}
	b, _ := json.Marshal(rec)
	hosttest.WriteRel(t, filepath.Dir(p), filepath.Base(p), string(b))
	return p
}

// The core sub-verbs stay routed (presence, not exact membership): a renamed or dropped one silently stops routing.
func TestVendorSubverbsCoverContractVerbs(t *testing.T) {
	for _, w := range []string{"catalog", "review", "transfer", "profile"} {
		if _, ok := agentSubPages[w]; !ok {
			t.Errorf("vendorSubverbs missing %q", w)
		}
	}
}

// notAVendor is an unregistered agent: every lookup rejects it in-process, so routing never reaches a vendor binary.
const notAVendor = "zzz-not-a-vendor"

func agentVerb(name string, args []string) int { return cmdAgentVerb(name, args) }

// Each sub-verb reaches its own handler (proven by that handler's message); anything else launches.
func TestVendorVerbRouting(t *testing.T) {
	for _, tc := range []struct {
		name, vendor string
		args         []string
		code         int // -1: not asserted
		onStdout     bool
		prefix       bool
		want, not    string
	}{
		{"double dash forces launch", notAVendor, []string{"--", "status"}, -1, false, false, "unknown agent", notAVendor + " status:"},
		{"profile", notAVendor, []string{"profile"}, -1, false, false, notAVendor + " profile:", ""},
		{"ask is retired", "codex", []string{"ask", "x"}, 2, false, false, `codex: unknown subcommand "ask"`, ""},
		{"explore is retired", "codex", []string{"explore", "x"}, 2, false, false, `codex: unknown subcommand "explore"`, ""},
		{"retired after profile", "copilot", []string{"--profile", "dev", "ask", "x"}, 2, false, false, `copilot: unknown subcommand "ask"`, ""},
		{"retired after launch flags", "codex", []string{"--model", "gpt", "--print-env", "--profile=dev", "explore"}, 2, false, false,
			`codex: unknown subcommand "explore"`, ""},
		{"native flag stops the scan", notAVendor, []string{"--native", "ask"}, -1, false, false, "unknown agent", "unknown subcommand"},
		{"bare word launches", notAVendor, []string{"--native-flag", "x"}, -1, false, false, "unknown agent", ""},
		{"setup is retired", "codex", []string{"setup"}, 2, false, false, `codex: unknown subcommand "setup"`, ""},
		{"catalog extra arg", "codex", []string{"catalog", "unexpected"}, 2, false, false, "codex catalog: unexpected argument", ""},
		{"catalog help", "codex", []string{"catalog", "--help"}, 0, false, true, "usage: claude-code codex catalog", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return agentVerb(tc.vendor, tc.args) })
			got := stderr
			if tc.onStdout {
				got = stdout
			}
			if tc.code >= 0 && code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			if ok := strings.Contains(got, tc.want); tc.prefix {
				ok = strings.HasPrefix(got, tc.want)
				if !ok {
					t.Errorf("output %q lacks prefix %q", got, tc.want)
				}
			} else if !ok {
				t.Errorf("output %q lacks %q", got, tc.want)
			}
			if tc.not != "" && strings.Contains(got, tc.not) {
				t.Errorf("output %q must not contain %q", got, tc.not)
			}
		})
	}
}

// Vendor help uses the shared page and exits successfully.
func TestVendorVerbHelpFlag(t *testing.T) {
	for _, flagArg := range []string{"-h", "--help", "help"} {
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return agentVerb("codex", []string{flagArg}) })
		if code != 0 {
			t.Errorf("vendorVerb(codex, %q) exit %d, want 0", flagArg, code)
		}
		if !strings.HasPrefix(stderr, "usage: claude-code codex") {
			t.Errorf("vendorVerb(codex, %q) stderr missing usage header: %q", flagArg, stderr)
		}
		for _, want := range []string{"  catalog", "select the model for this launch"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("vendorVerb(codex, %q) help missing %q: %s", flagArg, want, stderr)
			}
		}
	}
}

// A blurb without a conversion must render verbatim, not with a %!(EXTRA ...) tail.
func TestAgentSubPageHasNoFormatDebris(t *testing.T) {
	for verb := range agentSubPages {
		if about := agentSubPage("codex", verb).About; strings.Contains(about, "%!") || strings.Contains(about, "%s") {
			t.Errorf("%s about = %q", verb, about)
		}
	}
}

func saveResultRecord(t *testing.T, status, errMsg string) agent.Record {
	t.Helper()
	cwd, _ := os.Getwd()
	rec := agent.NewRecord("codex", agent.RunOptions{Prompt: "p"}, time.Now())
	rec.Status, rec.Error = status, errMsg
	rec.Repo = agent.RepoRoot(context.Background(), cwd)
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestAgentsResultRecordExit(t *testing.T) {
	for _, tc := range []struct {
		name, status, errMsg string
		flags                []string
		code                 int
	}{
		{"error record", "error", "boom happened", nil, 1},
		{"error record json", "error", "boom happened", []string{"--format", "json"}, 1},
		{"ok record", "ok", "", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgDir(t)
			rec := saveResultRecord(t, tc.status, tc.errMsg)
			args := append(slices.Clone(tc.flags), rec.ID)
			code, _, stderr := runAgents(t, append([]string{"result"}, args...)...)
			if code != tc.code || strings.Contains(stderr, "error: boom happened") != (tc.code == 1) ||
				(tc.code == 0 && strings.Contains(stderr, "error:")) {
				t.Errorf("exit %d stderr %q, want exit %d (error line only when 1)", code, stderr, tc.code)
			}
		})
	}
}

// seedTailJob saves a finished codex record whose log holds body and returns its id.
func seedTailJob(t *testing.T, status, body string) string {
	t.Helper()
	cfgDir(t)
	cwd := t.TempDir()
	logPath := filepath.Join(cwd, "job.log")
	if err := os.WriteFile(logPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := agent.NewRecord("codex", agent.RunOptions{Prompt: "tail me"}, time.Now())
	rec.Repo, rec.Status, rec.Log = cwd, status, logPath
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	return rec.ID
}

func TestAgentsResultFollow(t *testing.T) {
	for _, tc := range []struct {
		name, status, body, id string // id "" tails the seeded job
		code                   int
		stdout, stderr         string // stdout is exact when set, stderr a substring
		stdoutHas              string
	}{
		{"finished ok job prints its log", "ok", "line one\nline two\n", "", 0, "line one\nline two\n", "", ""},
		{"error job prints log and exits 1", "error", "boom\n", "", 1, "", "", "boom"},
		{"unknown id fails with prefix", "ok", "x\n", "zzzzzzzz", 1, "", "agents result:", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seedTailJob(t, tc.status, tc.body)
			if tc.id != "" {
				id = tc.id
			}
			code, stdout, stderr := runAgents(t, "result", id, "-f")
			if code != tc.code || !strings.Contains(stdout, tc.stdoutHas) || !strings.Contains(stderr, tc.stderr) {
				t.Errorf("result -f = exit %d stdout %q stderr %q, want exit %d stdout %q%q stderr %q",
					code, stdout, stderr, tc.code, tc.stdout, tc.stdoutHas, tc.stderr)
			}
		})
	}
}

// writeEvents writes evs as JSON lines to the record's events file.
func writeEvents(t *testing.T, rec agent.Record, evs []wire.Event) {
	t.Helper()
	var b strings.Builder
	for _, ev := range evs {
		line, _ := json.Marshal(ev)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(rec.EventsPath(), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// seedClaudeJob saves a finished claude record, an hour old, with a log and no events file.
func seedClaudeJob(t *testing.T) agent.Record {
	t.Helper()
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "say hi"}, time.Now().Add(-time.Hour))
	rec.Repo = t.TempDir()
	rec.Status, rec.SessionID, rec.DurationMs = "ok", "sess-1", 42
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec.LogPath(), []byte("hi there\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return rec
}

func checkJobTailEvents(t *testing.T, code int, out string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 3 {
		t.Fatalf("result --events = %d, %d lines %q, want 3 events then exit", code, len(lines), out)
	}
	for i, want := range []string{wire.EventStart, wire.EventText, wire.EventResult} {
		var ev wire.Event
		if err := json.Unmarshal([]byte(lines[i]), &ev); err != nil || ev.Type != want {
			t.Errorf("line %d = %q, want type %s", i, lines[i], want)
		}
	}
}

// jobResultJSON runs `agents result <id> --format json` and decodes the envelope.
func jobResultJSON(t *testing.T, id string) (wire.Envelope, string) {
	t.Helper()
	code, stdout, stderr := runAgents(t, "result", id, "--format", "json")
	var got wire.Envelope
	if err := json.Unmarshal([]byte(stdout), &got); err != nil || code != 0 {
		t.Fatalf("result json = %d %q: %v", code, stdout, err)
	}
	return got, stderr
}

func TestAgentsCancelNotRunning(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	if code, _, _ := runAgents(t, "cancel", rec.ID); code == 0 {
		t.Error("cancel of a finished job exited 0, want an error")
	}
}

// status/result resolve a claude dispatch by id and read its events.
func TestAgentsJobLifecycleClaude(t *testing.T) {
	cfgDir(t)
	env := wire.NewEnvelope(wire.Result{Agent: "claude", Answer: "from-event", SessionID: "sess-1"}, nil, "")
	rec := seedClaudeJob(t)
	env.DispatchID = rec.ID
	writeEvents(t, rec, []wire.Event{
		{Schema: 1, Seq: 0, Type: wire.EventStart},
		{Schema: 1, Seq: 1, Type: wire.EventText, Text: "hi"},
		{Schema: 1, Seq: 2, Type: wire.EventResult, Envelope: &env},
	})

	code, out, _ := runAgents(t, "status", rec.ID)
	if code != 0 || !strings.Contains(out, rec.ID) || !strings.Contains(out, "ok") {
		t.Errorf("status = %d %q, want 0 with id and ok", code, out)
	}
	if got, _ := jobResultJSON(t, rec.ID); got.Answer != "from-event" || got.DispatchID != rec.ID {
		t.Errorf("envelope = %+v, want the result event's", got)
	}
	code, out, _ = runAgents(t, "result", rec.ID, "--events", "-f")
	checkJobTailEvents(t, code, out)
}

// An old record with no events file rebuilds its envelope from record + log.
func TestAgentsResultJSONWithoutEvents(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	got, _ := jobResultJSON(t, rec.ID)
	if got.Answer != "hi there\n" || got.SessionID != "sess-1" || got.DispatchID != rec.ID || got.Agent != "claude" {
		t.Errorf("rebuilt envelope = %+v, want log answer, session and id from the record", got)
	}
}

// An oversized event line warns on stderr and stdout stays a valid envelope.
func TestAgentsResultWarnsOnUnreadableEvents(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	if err := os.WriteFile(rec.EventsPath(), []byte(strings.Repeat("x", 17<<20)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, stderr := jobResultJSON(t, rec.ID)
	if got.Answer != "hi there\n" {
		t.Errorf("answer = %q, want the log rebuilt into the envelope", got.Answer)
	}
	if !strings.Contains(stderr, rec.ID) || !strings.Contains(stderr, "token too long") {
		t.Errorf("stderr = %q, want a warning naming the dispatch and the scan error", stderr)
	}
}

// labelConfig is a config dir whose agents/ defines Plan, so the dispatch type gate allows it.
func labelConfig(t *testing.T) {
	t.Helper()
	hosttest.WriteRel(t, cfgDir(t), "agents/Plan.md", "---\nname: Plan\nmodel: inherit\n---\n")
}

func TestAgentsLabelPrintsPrefix(t *testing.T) {
	labelConfig(t)
	code, out, stderr := hosttest.CaptureOutput(t, func() int {
		return cmdAgentsLabel([]string{"Plan", "--session-model", "databricks-claude-opus-5-5"})
	})
	if code != 0 || out != "databricks-claude-opus-5-5: \n" || stderr != "" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q, want the session prefix only", code, out, stderr)
	}
}

func TestAgentsLabelEmptyMeansNoPrefix(t *testing.T) {
	labelConfig(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Chdir(t.TempDir())
	for typ, want := range map[string]string{"Explore": "haiku:|sonnet:|opus:", "Plan": ""} { // Explore: the hook pins a tier per brief
		for _, format := range []string{"text", "json"} {
			t.Run(typ+"/"+format, func(t *testing.T) {
				code, out, stderr := hosttest.CaptureOutput(t, func() int { return cmdAgentsLabel([]string{typ, "--format", format}) })
				if code != 0 || stderr != "" {
					t.Fatalf("exit = %d, stderr = %q, want success without diagnostics", code, stderr)
				}
				if format == "text" {
					wantOut := want
					if want != "" {
						wantOut += "\n"
					}
					if out != wantOut {
						t.Fatalf("stdout = %q, want %q", out, want)
					}
					return
				}
				var row map[string]json.RawMessage
				if err := json.Unmarshal([]byte(out), &row); err != nil {
					t.Fatal(err)
				}
				if got := string(row["label"]); got != strconv.Quote(want) {
					t.Fatalf("JSON label = %s, want %q", got, want)
				}
			})
		}
	}
}

// A type the hook refuses prints its block reason and fails, never a prefix the hook would not accept.
func TestAgentsLabelRefusedType(t *testing.T) {
	labelConfig(t)
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return cmdAgentsLabel([]string{"not-a-type", "--session-model", "s"}) })
	if code != 1 || out != "" || !strings.Contains(stderr, `subagent_type "not-a-type" is not on the roster`) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q, want exit 1 and the block reason", code, out, stderr)
	}
}

// The label refuses the --profile values ask refuses, with ask's message.
func TestAgentsLabelRefusesProfileAskRefuses(t *testing.T) {
	labelConfig(t)
	for profile, want := range map[string]string{"auto": "profile auto is not in the registry; auto is an overlay value",
		"nosuch": "profile nosuch is not in the registry"} {
		code, out, stderr := hosttest.CaptureOutput(t, func() int {
			return cmdAgentsLabel([]string{"Plan", "--profile", profile, "--session-model", "s"})
		})
		if code != 1 || out != "" || !strings.Contains(stderr, want) {
			t.Errorf("--profile %s: exit = %d, stdout = %q, stderr = %q, want exit 1 and %q", profile, code, out, stderr, want)
		}
	}
}

func TestAgentsLabelStdoutFailure(t *testing.T) {
	labelConfig(t)
	hosttest.ClosedStdout(t)
	if code := cmdAgentsLabel([]string{"Plan", "--session-model", "databricks-claude-opus-5-5"}); code != 1 {
		t.Fatalf("exit = %d, want 1 when writing the prefix fails", code)
	}
}

// requireLostOutput reruns run with a closed stdout and wants exit 1, diagnostic and the write error on stderr.
func requireLostOutput(t *testing.T, run func() int, diagnostic string) {
	t.Helper()
	full := closedFile(t)
	code, _, stderr := hosttest.CaptureOutput(t, func() int {
		original := os.Stdout
		os.Stdout = full
		defer func() { os.Stdout = original }()
		return run()
	})
	if code != 1 || !strings.Contains(stderr, diagnostic) || !strings.Contains(stderr, os.ErrClosed.Error()) {
		t.Fatalf("lost output: exit %d, stderr %q; want exit 1 with %q and write error", code, stderr, diagnostic)
	}
}

func TestAgentsResultReportsTextWriteFailure(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	rec.Log = rec.LogPath()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	run := func() int { return cmdAgents([]string{"result", rec.ID}) }
	code, stdout, stderr := hosttest.CaptureOutput(t, run)
	if code != 0 || !strings.Contains(stdout, "hi there") {
		t.Fatalf("result control: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	requireLostOutput(t, run, "agents result: write output:")
}

// A failed dispatch makes `agents wait` print one row per id, in order, and exit 1.
func TestAgentsWaitExitsOneWhenAnyDispatchErrored(t *testing.T) {
	cfgDir(t)
	okRec, errRec := seedClaudeJob(t), seedClaudeJob(t)
	errRec.ID, errRec.Status = errRec.ID+"-e", "error"
	if err := errRec.Save(); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runAgents(t, "wait", okRec.ID, errRec.ID)
	rows := strings.Split(strings.TrimSpace(out), "\n")
	if code != 1 || len(rows) != 2 || !strings.HasPrefix(rows[0], okRec.ID+" done ") || !strings.HasPrefix(rows[1], errRec.ID+" error ") {
		t.Fatalf("wait = %d %q (stderr %q), want two rows done/error and exit 1", code, out, stderr)
	}
	if code, _, _ := runAgents(t, "wait"); code != 2 {
		t.Errorf("wait without ids = %d, want 2", code)
	}
}

// `agents wait` on a dispatch still running at --timeout exits 4, not the 1 of a failed dispatch.
func TestAgentsWaitTimeoutExitsFour(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	rec.Status, rec.PID, rec.Time = "running", os.Getpid(), time.Now()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runAgents(t, "wait", rec.ID, "--timeout", "50ms")
	if code != 4 || !strings.HasPrefix(out, rec.ID+" timeout ") {
		t.Fatalf("wait = %d %q (stderr %q), want a timeout row and exit 4", code, out, stderr)
	}
}

// `agents result --verdict` prints a status line and only the last --lines non-empty answer lines.
func TestAgentsResultVerdictPrintsStatusAndTail(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	rec.Log = rec.LogPath()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec.Log, []byte("a\n\nb\nc\nd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := okAgents(t, "result", rec.ID, "--verdict", "--lines", "2")
	if want := rec.ID + " claude ok 42ms\nc\nd\n"; out != want {
		t.Fatalf("verdict = %q, want %q", out, want)
	}
	var env struct {
		DispatchID string   `json:"dispatch_id"`
		Verdict    []string `json:"verdict"`
	}
	if err := json.Unmarshal([]byte(okAgents(t, "result", rec.ID, "--verdict", "--lines", "2", "--format", "json")), &env); err != nil ||
		env.DispatchID != rec.ID || strings.Join(env.Verdict, ",") != "c,d" {
		t.Fatalf("verdict json = %+v, %v; want the envelope id and verdict [c d]", env, err)
	}
	if code, _, _ := runAgents(t, "result", rec.ID, "--verdict", "--save", filepath.Join(t.TempDir(), "x")); code != 2 {
		t.Errorf("--verdict with --save = %d, want 2", code)
	}
}

// `agents result --save F` writes exactly what plain `agents result` prints and prints one summary line.
func TestAgentsResultSaveMatchesPlainResult(t *testing.T) {
	cfgDir(t)
	rec := seedClaudeJob(t)
	rec.Log = rec.LogPath()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	plain := okAgents(t, "result", rec.ID)
	dest := filepath.Join(t.TempDir(), "out.txt")
	out := okAgents(t, "result", rec.ID, "--save", dest, "--head", "1")
	saved, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("saved %d B, %d lines -> %s\nhi there\n", len(plain), strings.Count(plain, "\n"), dest)
	if string(saved) != plain || out != want {
		t.Fatalf("saved %q, stdout %q; want the plain result %q and stdout %q", saved, out, plain, want)
	}
	if code, _, _ := runAgents(t, "result", rec.ID, "--head", "1"); code != 2 {
		t.Errorf("--head without --save = %d, want 2", code)
	}
}

func TestAgentsTreeReportsJSONWriteFailure(t *testing.T) {
	cfgDir(t)
	run := func() int { return cmdAgents([]string{"tree", "--format", "json"}) }
	code, stdout, stderr := hosttest.CaptureOutput(t, run)
	if code != 0 || !json.Valid([]byte(stdout)) {
		t.Fatalf("tree control: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	requireLostOutput(t, run, "agents tree:")
}

// serveSuccessfulLiveTurn answers one live request on listener with a result event; the channel yields its error.
func serveSuccessfulLiveTurn(t *testing.T, listener net.Listener) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			done <- err
			return
		}
		var request wire.LiveRequest
		if err := json.NewDecoder(conn).Decode(&request); err != nil {
			done <- err
			return
		}
		env := wire.NewEnvelope(wire.Result{Agent: "claude", Answer: "turn complete"}, nil, "")
		done <- json.NewEncoder(conn).Encode(wire.Event{Type: wire.EventResult, Envelope: &env})
	}()
	return done
}

// liveSendFixture registers a live claude record and a unix socket for it (short path: sun_path limit).
func liveSendFixture(t *testing.T) (agent.Record, net.Listener) {
	t.Helper()
	dir, err := os.MkdirTemp("", "send-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "live"}, time.Now())
	rec.ID, rec.Live, rec.PID = "send-test", true, os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", agent.LiveSocket(rec.ID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	return rec, listener
}

func TestLiveSendReportsJSONWriteFailure(t *testing.T) {
	rec, listener := liveSendFixture(t)
	run := func() int { return cmdAgentsSend([]string{rec.ID, "hello", "--format", "json"}) }
	done := serveSuccessfulLiveTurn(t, listener)
	code, stdout, stderr := hosttest.CaptureOutput(t, run)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code != 0 || !strings.Contains(stdout, "turn complete") || !json.Valid([]byte(stdout)) {
		t.Fatalf("send control: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	done = serveSuccessfulLiveTurn(t, listener)
	requireLostOutput(t, run, "agents send: write output:")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// profileCmd runs agentProfile and returns its exit code, stdout and stderr.
func profileCmd(t *testing.T, name string, args ...string) (int, string, string) {
	t.Helper()
	return hosttest.CaptureOutput(t, func() int { return agentProfile(name, args) })
}

func TestAgentProfileClearAndOff(t *testing.T) {
	vaulttest.UseFreshKey(t)
	assertCopilotProfileOff(t)
	assertClaudeProfileOffRefused(t)
	assertCodexProfilePins(t)
}

// assertCopilotProfileOff covers copilot's off/profile transitions and claude's refusal.
func assertCopilotProfileOff(t *testing.T) {
	t.Helper()
	onOff := func(name string) (int, string, string) { return profileCmd(t, name, "--off") }
	pin := func(name string) string { return vault.GetAgentRecord(name).Route.Profile }

	// copilot off leaves its record without a profile.
	if code, out, errOut := onOff("copilot"); code != 0 || !strings.Contains(out, "copilot: off") || pin("copilot") != "" {
		t.Fatalf("copilot off: code=%d out=%q err=%q pin=%q", code, out, errOut, pin("copilot"))
	}
	// profile with no args reports the off state.
	if code, out, _ := profileCmd(t, "copilot"); code != 0 || !strings.Contains(out, "off") {
		t.Fatalf("copilot profile: code=%d out=%q", code, out)
	}
	// on is a profile: with none recorded the agent stays off, and setting one switches it on.
	if code, _, errOut := profileCmd(t, "copilot", "copilot"); code != 0 || !agent.AgentActive("copilot") {
		t.Fatalf("copilot profile copilot: code=%d active=%v err=%q", code, agent.AgentActive("copilot"), errOut)
	}
	if code, _, errOut := onOff("copilot"); code != 0 || agent.AgentActive("copilot") {
		t.Fatalf("copilot off with a profile: code=%d active=%v err=%q", code, agent.AgentActive("copilot"), errOut)
	}
}

// assertClaudeProfileOffRefused checks that claude cannot be turned off.
func assertClaudeProfileOffRefused(t *testing.T) {
	t.Helper()
	onOff := func(name string) (int, string, string) { return profileCmd(t, name, "--off") }
	// claude has no active pin.
	if code, _, errOut := onOff("claude"); code == 0 || !strings.Contains(errOut, "always on") {
		t.Fatalf("claude off: code=%d err=%q", code, errOut)
	}
}

// assertCodexProfilePins covers codex's unknown-profile refusal, set and --clear.
func assertCodexProfilePins(t *testing.T) {
	t.Helper()
	pin := func(name string) string { return vault.GetAgentRecord(name).Route.Profile }
	// unknown profile is refused and leaves the pin unset.
	if code, _, _ := profileCmd(t, "codex", "nosuchprofile"); code == 0 || pin("codex") != "" {
		t.Fatalf("codex profile nosuchprofile: code=%d pin=%q", code, pin("codex"))
	}
	for _, tc := range []struct {
		args []string
		want string
	}{{[]string{"openai"}, "openai"}, {[]string{"--clear"}, "chatgpt"}} {
		if code, _, errOut := profileCmd(t, "codex", tc.args...); code != 0 || pin("codex") != tc.want {
			t.Fatalf("codex profile %v: code=%d pin=%q err=%q", tc.args, code, pin("codex"), errOut)
		}
	}
}

// The per-vendor help names the profile row and shows the NAME placeholder on the launch --profile flag.
func TestVendorHelpHarnessProfileRows(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	cfgDir(t)
	t.Setenv("HOME", t.TempDir())
	for _, vendor := range []string{"codex", "copilot", "gemini"} {
		text := renderHelpPage(agentPage(vendor))
		if !strings.Contains(text, "show or set "+vendor+"'s profile; --clear = own login; --off") {
			t.Errorf("%s help lacks the profile row:\n%s", vendor, text)
		}
		want := "harness profile for this launch"
		if vendor == "codex" {
			want += " (codex's own: -p NAME)"
		}
		if !strings.Contains(text, "--profile NAME") {
			t.Fatalf("%s help has no `--profile NAME` flag row:\n%s", vendor, text)
		}
		if !strings.Contains(strings.Join(strings.Fields(text), " "), want) {
			t.Errorf("%s help lacks flag usage %q:\n%s", vendor, want, text)
		}
		checkCommandRows(t, text)
		for line := range strings.SplitSeq(text, "\n") {
			if w := termWidth(line); w > 80 {
				t.Errorf("%s help line %q has %d columns, want <=80", vendor, line, w)
			}
		}
	}
}

type capabilitySchemaRow struct {
	Name, Binary string
	Caps         map[string]string
	Events       []string
}

func assertCapabilitySchemaRow(t *testing.T, r capabilitySchemaRow) {
	t.Helper()
	for _, k := range []string{"cost", "background", "live", "remote", "env", "system-prompt"} {
		if r.Caps[k] == "" {
			t.Errorf("%s: caps lacks %s", r.Name, k)
		}
	}
	if r.Binary == "" || !slices.Contains(r.Events, "start") || !slices.Contains(r.Events, "result") {
		t.Errorf("%s: binary %q events %v", r.Name, r.Binary, r.Events)
	}
}

// agents --format json carries each agent's binary, the cost/background/live/remote levels and its event kinds.
func TestAgentsJSONCapabilitySchema(t *testing.T) {
	cfgDir(t)
	out, err := json.Marshal(agent.Summaries())
	if err != nil {
		t.Fatal(err)
	}
	var rows []capabilitySchemaRow
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatal(err, string(out))
	}
	byName := map[string]int{}
	for i, r := range rows {
		byName[r.Name] = i
		assertCapabilitySchemaRow(t, r)
	}
	if c := rows[byName["claude"]]; c.Caps["live"] != "native" || c.Caps["cost"] != "native" {
		t.Errorf("claude caps = %v, want live and cost native", c.Caps)
	}
	if g := rows[byName["gemini"]]; g.Binary != "agy" || g.Caps["live"] != "native" {
		t.Errorf("gemini = %+v, want binary agy and live native", g)
	}
}

// `agents brief` prints the Owned line the diff verifier reads back; an implementation brief needs --own.
func TestAgentsBriefRendersOwnedAndRejectsMissingOwn(t *testing.T) {
	task := filepath.Join(t.TempDir(), "task.md")
	if err := os.WriteFile(task, []byte("Do the thing.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := okAgents(t, "brief", "--task", task, "--own", "internal/a.go", "--own", "internal/b.go",
		"--report", "/tmp/r.md", "--verify", "go build ./...", "--agent", "codex")
	if got := agent.ParseOwned(out); !slices.Equal(got, []string{"internal/a.go", "internal/b.go"}) {
		t.Errorf("Owned round trip = %q\n%s", got, out)
	}
	for _, want := range []string{"Do the thing.", "Report: /tmp/r.md", "implementation; edit only owned files",
		"Verify: go build ./...\n", "Agent: codex\nOwned:"} {
		if !strings.Contains(out, want) {
			t.Errorf("brief lacks %q:\n%s", want, out)
		}
	}
	if code, _, _ := runAgents(t, "brief", "--task", task, "--read-only"); code != 2 {
		t.Errorf("brief --read-only exit %d, want 2: the flag is gone", code)
	}
	for _, args := range [][]string{
		{"brief", "--task", task}, {"brief", "--own", "a.go"},
		{"brief", "--task", task, "--own", "a.go"},
		{"brief", "--task", task, "--verify", "go build ./..."},
		{"brief", "--task", task, "--own", "a.go", "--verify", " \t"},
		{"brief", "--task", task, "--own", "", "--verify", "go build ./..."},
		{"brief", "--task", task, "--own", " \t", "--verify", "go build ./..."},
		{"brief", "--task", task, "--role", "unknown", "--own", "a.go", "--verify", "go vet ./..."},
	} {
		if code, _, _ := runAgents(t, args...); code != 2 {
			t.Errorf("agents %v exit %d, want 2", args, code)
		}
	}
}

func TestAgentsBriefRolesAndHeaders(t *testing.T) {
	ro := okAgents(t, "brief", "--role", "researcher", "--objective", "map pkg", "--context", "internal/agent")
	for _, want := range []string{"Role: researcher\n", "Mode: read-only research\n", "Objective: map pkg\n", "Context: internal/agent\n", "## Role: Researcher\n"} {
		if !strings.Contains(ro, want) {
			t.Errorf("researcher brief lacks %q:\n%s", want, ro)
		}
	}
	custom := okAgents(t, "brief", "--mode", "read-only review", "--objective", "check spec", "--method", "custom", "--acceptance", "verdict printed")
	for _, want := range []string{"Mode: read-only review\n", "Objective: check spec\n", "Method: custom\n", "Acceptance: verdict printed\n"} {
		if !strings.Contains(custom, want) {
			t.Errorf("mode brief lacks %q:\n%s", want, custom)
		}
	}
}

// TestAgentsDispatchWaves exercises validation and a fixture-plan dry run through the CLI handler.
func TestAgentsDispatchWaves(t *testing.T) {
	plan := filepath.Join("testdata", "plan.md")
	for _, tc := range []struct {
		name    string
		args    []string
		code    int
		message string
	}{
		{"role", []string{"--waves", plan, "--dry-run", "explore"}, 2, "no role or task"},
		{"task", []string{"--waves", plan, "some task"}, 2, "no role or task"},
		{"missing plan", []string{"--waves", filepath.Join(t.TempDir(), "missing.md")}, 2, ""},
		{"stdin overlay", []string{"--waves", plan, "--overlay", "-"}, 2, "--overlay -"},
		{"background dry run", []string{"--waves", plan, "--background", "--dry-run"}, 2, "--background"},
		{"background status", []string{"--waves", plan, "--background", "--status"}, 2, "--background"},
		{"dry run", []string{"--waves", plan, "--dry-run"}, 0, ""},
		{"range", []string{"--waves", plan, "--wave", "2-3", "--dry-run"}, 0, ""},
		{"bad range", []string{"--waves", plan, "--wave", "3-2"}, 2, "invalid wave range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := hosttest.CaptureOutput(t, func() int { return cmdAgentsAsk(tc.args) })
			if code != tc.code || !strings.Contains(stderr, tc.message) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, out, stderr, tc.code, tc.message)
			}
			if tc.code == 0 && out == "" {
				t.Fatal("dry run printed no packages")
			}
		})
	}
}

// A hook file naming a retired module is stale to --check and rewritten by sync, keeping foreign entries.
func TestSyncAgentConfigsRewritesRetiredHookModule(t *testing.T) {
	hosttest.HermeticEnv(t)
	home := os.Getenv("HOME")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	hooksFile := filepath.Join(home, ".codex", "hooks.json")
	stale := `{"hooks":{"PreToolUse":[` +
		`{"hooks":[{"type":"command","command":"HARNESS_HOOK_AGENT=codex $HOME/.claude/bin/claude-code hook PreToolUse --docs-plan-gate"}]},` +
		`{"matcher":"Bash","hooks":[{"type":"command","command":"my-own-hook"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(hooksFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksFile, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := syncAgentConfigs("codex", "text", false, true); code != 1 {
		t.Fatalf("--check exit = %d, want 1 (stale hook file)", code)
	}
	if code := syncAgentConfigs("codex", "text", false, false); code != 0 {
		t.Fatalf("sync exit = %d, want 0", code)
	}
	b, err := os.ReadFile(hooksFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "docs-plan-gate") || !strings.Contains(string(b), "my-own-hook") {
		t.Errorf("hooks.json after sync:\n%s", b)
	}
	if code := syncAgentConfigs("codex", "text", false, true); code != 0 {
		t.Errorf("--check after sync exit = %d, want 0", code)
	}
}

// syncHome is a hermetic HOME that is a harness home, with the given agent homes created.
func syncHome(t *testing.T, agentHomes ...string) string {
	t.Helper()
	hosttest.HermeticEnv(t)
	home := os.Getenv("HOME")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	for _, h := range agentHomes {
		if err := os.MkdirAll(filepath.Join(home, h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// A hooks file that does not parse fails sync and --check by name, stays untouched, and does not stop the other agents.
func TestSyncAgentConfigsMalformedHooksFile(t *testing.T) {
	home := syncHome(t, ".gemini", ".codex")
	bad := filepath.Join(home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(bad), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{true, false} {
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return syncAgentConfigs("", "text", false, check) })
		if code != 1 || !strings.Contains(stderr, bad) || !strings.Contains(stderr, "gemini") {
			t.Errorf("check=%v: exit %d, stderr %q; want 1 naming gemini and %s", check, code, stderr, bad)
		}
	}
	if b, _ := os.ReadFile(bad); string(b) != "{broken" {
		t.Errorf("malformed file rewritten to %q", b)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); err != nil {
		t.Errorf("codex was not synced after gemini failed: %v", err)
	}
}

// An agent whose home does not exist is skipped by sync, --check and --dry-run, and its home is never created.
func TestSyncAgentConfigsSkipsAbsentAgentHome(t *testing.T) {
	home := syncHome(t)
	for _, mode := range []struct{ dry, check bool }{{false, false}, {false, true}, {true, false}} {
		code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return syncAgentConfigs("", "text", mode.dry, mode.check) })
		if code != 0 || !strings.Contains(stdout, "skipped gemini") {
			t.Errorf("%+v: exit %d, stdout %q, stderr %q; want 0 naming the skipped gemini", mode, code, stdout, stderr)
		}
		for _, h := range []string{".gemini", ".codex", ".copilot"} {
			if _, err := os.Stat(filepath.Join(home, h)); err == nil {
				t.Errorf("%+v: sync created %s", mode, h)
			}
		}
	}
}

// A codex or copilot hooks file respaced but equal in value is current: --check passes and sync leaves its bytes alone.
func TestSyncAgentConfigsRespacedHooksAreCurrent(t *testing.T) {
	home := syncHome(t, ".codex", ".copilot")
	if code := syncAgentConfigs("", "text", false, false); code != 0 {
		t.Fatalf("first sync exit = %d", code)
	}
	var before = map[string][]byte{}
	for _, p := range []string{".codex/hooks.json", ".copilot/hooks/claude-code-harness.json"} {
		path := filepath.Join(home, p)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		respaced := []byte(strings.Replace(string(b), `"hooks"`, `"hooks"   `, 1))
		if err := os.WriteFile(path, respaced, 0o600); err != nil {
			t.Fatal(err)
		}
		before[path] = respaced
	}
	for _, check := range []bool{true, false} {
		if code := syncAgentConfigs("", "text", false, check); code != 0 {
			t.Errorf("check=%v: exit %d, want 0 (respaced file is current)", check, code)
		}
	}
	for path, want := range before {
		if got, _ := os.ReadFile(path); string(got) != string(want) {
			t.Errorf("%s rewritten:\n%s", path, got)
		}
	}
}

func TestAgentProviderArgs(t *testing.T) {
	vaulttest.UseFreshKey(t)
	for _, name := range []string{"dev", "qa"} {
		if err := providers.SetProviderFields(name, map[string]any{"preset": "databricks", "host": "https://example.cloud.databricks.com", "auth": map[string]any{"type": "pat"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, agent string
		args, want  []string
		err         string
	}{
		{"owner", "copilot", []string{"databricks", "-p", "dev", "-p", "this is a prompt"}, []string{"--profile", "dev", "-p", "this is a prompt"}, ""},
		{"equals", "copilot", []string{"databricks", "--profile=dev"}, []string{"--profile", "dev"}, ""},
		{"long", "codex", []string{"databricks", "--profile", "qa"}, []string{"--profile", "qa"}, ""},
		{"words after profile", "copilot", []string{"databricks", "-p", "dev", "review", "x"}, []string{"--profile", "dev", "review", "x"}, ""},
		{"no profile", "copilot", []string{"databricks", "ask", "x"}, nil, "copilot databricks: name a profile: -p"},
		{"bare", "copilot", []string{"databricks"}, nil, "copilot databricks: name a profile: -p"},
		{"missing", "copilot", []string{"databricks", "-p"}, nil, "requires a profile name"},
		{"missing long", "copilot", []string{"databricks", "--profile"}, nil, "requires a profile name"},
		{"empty", "copilot", []string{"databricks", "--profile="}, nil, "requires a profile name"},
		{"other provider", "copilot", []string{"databricks", "-p", "chatgpt"}, nil, "profile \"chatgpt\" does not belong to databricks"},
		{"unknown", "copilot", []string{"hello", "-p", "dev"}, []string{"hello", "-p", "dev"}, ""},
		{"claude", "claude", []string{"databricks", "-p", "dev"}, []string{"databricks", "-p", "dev"}, ""},
		{"gemini", "gemini", []string{"databricks", "-p", "dev"}, []string{"databricks", "-p", "dev"}, ""},
		{"opencode", "opencode", []string{"databricks", "-p", "dev"}, []string{"databricks", "-p", "dev"}, ""},
		{"escape", "copilot", []string{"--", "databricks", "-p", "dev"}, []string{"--", "databricks", "-p", "dev"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := agentProviderArgs(tc.agent, tc.args)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("args = %q, error = %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestAgentsBriefPath(t *testing.T) {
	for _, args := range [][]string{{"brief", "--path"}, {"brief", "--path", "codex"}} {
		out := okAgents(t, args...)
		path := strings.TrimSuffix(out, "\n")
		t.Cleanup(func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		})
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(path) || info.Size() != 0 || strings.Contains(path, "\n") {
			t.Fatalf("bad path %q", out)
		}
	}
	for _, args := range [][]string{
		{"brief", "--path", "--task", "-"}, {"brief", "--path", "--read-only"},
		{"brief", "--path", "codex", "copilot"}, {"brief", "--path", "--own", "x"},
	} {
		if code, _, _ := runAgents(t, args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestAgentLaunchDoubleDash(t *testing.T) {
	original := agentLaunch
	t.Cleanup(func() { agentLaunch = original })
	for _, name := range []string{"codex", "copilot", "gemini", "opencode"} {
		t.Run(name, func(t *testing.T) {
			for _, prefix := range [][]string{nil, {"--model", "before", "--print-env"}} {
				vendor := []string{"--help", "--profile", "vendor", "--model=after", "--print-env", "--", "databricks"}
				args := append(append(slices.Clone(prefix), "--"), vendor...)
				called := false
				agentLaunch = func(gotName string, got []string) int {
					called = true
					opts, rest, err := agent.ParseLaunchArgs(got, false)
					if err != nil || gotName != name || !slices.Equal(rest, vendor) || opts.Provider != "" || opts.PrintEnv != (len(prefix) > 0) {
						t.Fatalf("name=%s opts=%+v rest=%q err=%v", gotName, opts, rest, err)
					}
					if len(prefix) > 0 && opts.Model != "before" {
						t.Fatalf("model=%q", opts.Model)
					}
					return 0
				}
				if rc := cmdAgentVerb(name, args); rc != 0 || !called {
					t.Fatalf("rc=%d called=%v", rc, called)
				}
			}
		})
	}
}

func TestAgentReviewFormat(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		rc, _, stderr := hosttest.CaptureOutput(t, func() int {
			return agentReview("codex", []string{"--format", format, "--commit", "HEAD", "--uncommitted"})
		})
		if rc != 1 || !strings.Contains(stderr, "at most one of") {
			t.Fatalf("format=%s rc=%d stderr=%s", format, rc, stderr)
		}
	}
}

// A scope flag given twice is refused, not read as the last value with the focus words dropped.
func TestAgentReviewRefusesRepeatedScopeFlag(t *testing.T) {
	rc, _, stderr := hosttest.CaptureOutput(t, func() int {
		return agentReview("codex", []string{"--base", "main", "audit", "--base", "release", "--commit", "HEAD"})
	})
	if rc != 2 || !strings.Contains(stderr, "--base given more than once") || !strings.Contains(stderr, "after --") {
		t.Fatalf("rc=%d stderr=%s", rc, stderr)
	}
}

// Given a reap that panics or lags, agents ask joins it, keeps ask's exit code and reports the panic on stderr.
func TestCmdAgentsAskJoinsContainedReap(t *testing.T) {
	cfgDir(t)
	original := reapLost
	t.Cleanup(func() { reapLost = original })
	usage := []string{"--format", "bogus"}
	want, _, _ := runAgents(t, append([]string{"ask"}, usage...)...)
	if want == 0 {
		t.Fatal("bogus --format must fail")
	}
	finished := false
	reapLost = func() { time.Sleep(20 * time.Millisecond); finished = true }
	if rc, _, _ := runAgents(t, append([]string{"ask"}, usage...)...); rc != want || !finished {
		t.Errorf("slow reap: rc=%d (want %d) finished=%v", rc, want, finished)
	}
	reapLost = func() { panic("reap boom") }
	rc, _, stderr := runAgents(t, append([]string{"ask"}, usage...)...)
	if rc != want || !strings.Contains(stderr, "agents reap: panic: reap boom") {
		t.Errorf("panicking reap: rc=%d (want %d) stderr=%s", rc, want, stderr)
	}
}

func TestIsReadOnlyBrief(t *testing.T) {
	t.Parallel()
	if !agent.IsReadOnlyBrief("Owned: null\nMode: read-only; do not edit files\n\nTask:\nx") ||
		agent.IsReadOnlyBrief("Owned: []\nMode: implementation\n\nMode: read-only") {
		t.Error("IsReadOnlyBrief misreads the brief header")
	}
}
