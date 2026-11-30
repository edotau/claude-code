package ask

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/hooks/dispatchhook"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Given pack flags that cannot work together or alone, askPack refuses each; valid ones build the request's spec.
func TestAskPackFlagCombos(t *testing.T) {
	refused := []struct {
		name string
		args []string
		want string
	}{
		{"index alone", []string{"--index"}, "--index needs"},
		{"max-files alone", []string{"--max-files", "3"}, "--max-files needs"},
		{"max-file-bytes alone", []string{"--max-file-bytes", "9"}, "--max-file-bytes needs"},
		{"negative max-files", []string{"--dirs", ".", "--max-files", "-1"}, "negative"},
		{"batch", []string{"--dirs", ".", "--batch", "-"}, "--batch"},
		{"live", []string{"--files", "*.go", "--live"}, "--live"},
		{"remote", []string{"--diff", "--host", "box"}, "--host"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			fs, f := askFlagSet()
			if err := fs.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			if _, err := askPack(fs, f, f.conf.host); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("askPack(%v) = %v, want an error containing %q", tt.args, err, tt.want)
			}
		})
	}
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--dirs", "a,b", "--index", "--max-files", "0", "--diff"}); err != nil {
		t.Fatal(err)
	}
	f.pack, _ = askPack(fs, f, f.conf.host)
	req, _ := (&askRun{ctx: t.Context(), f: f}).request("task")
	if p := req.Pack; p == nil || len(p.Dirs) != 2 || !p.Diff || !p.Index || !p.IndexOnly {
		t.Fatalf("request.Pack = %+v, want dirs a,b + diff + index + index-only", p)
	}
}

// Ties the --effort help to the harness scale.
func TestEffortFlagHelpListsTheScale(t *testing.T) {
	fs, _ := askFlagSet()
	if got := fs.Lookup("effort").Usage; got != "reasoning effort: minimal|low|medium|high|xhigh|max" {
		t.Errorf("--effort usage = %q", got)
	}
}

// attachFlag.Set resolves a real file to an absolute path and errors on anything else.
func TestAttachFlagSet(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	writeFixtureFile(t, f, "hi")

	var a attachFlag
	if err := a.Set(f); err != nil {
		t.Fatalf("Set(%q): %v", f, err)
	}
	if len(a) != 1 || a[0] != f {
		t.Errorf("a = %q, want [%q]", a, f)
	}

	if err := a.Set(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("Set on a missing path: want an error, got nil")
	}
	if err := a.Set(dir); err == nil {
		t.Error("Set on a directory: want an error, got nil")
	}
}

// --keep-env comma-splits each occurrence and accumulates across repeats.
func TestKeepEnvFlagSet(t *testing.T) {
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--keep-env", "DATABRICKS_HOST,DATABRICKS_TOKEN", "--keep-env", "HOME"}); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !slices.Equal(f.conf.keepEnv, []string{"DATABRICKS_HOST", "DATABRICKS_TOKEN", "HOME"}) {
		t.Errorf("keepEnv = %q, want accumulated comma-split names", f.conf.keepEnv)
	}
}

// attachFlag.Set rejects binary files up front (NUL, invalid UTF-8) and accepts multibyte UTF-8 text.
func TestAttachFlagSetRejectsBinary(t *testing.T) {
	dir := t.TempDir()
	var a attachFlag
	for name, data := range map[string]string{"nul.bin": "ab\x00cd", "bad.dat": "\xff\xfe\x80"} {
		f := filepath.Join(dir, name)
		writeFixtureFile(t, f, data)
		err := a.Set(f)
		if err == nil || !strings.Contains(err.Error(), "binary file") || !strings.Contains(err.Error(), name) {
			t.Errorf("Set(%s): err = %v, want a binary-file error naming the path", name, err)
		}
	}
	if len(a) != 0 {
		t.Errorf("a = %q, want nothing recorded for rejected files", a)
	}
	f := filepath.Join(dir, "utf8.txt")
	writeFixtureFile(t, f, "héllo 世界")
	if err := a.Set(f); err != nil || len(a) != 1 {
		t.Errorf("Set(multibyte text): err = %v, a = %q, want accepted", err, a)
	}
}

// A retried or backgrounded dispatch must keep --no-tools; without it the tools come back on.
func TestApplyRecordRoundTripsNoTools(t *testing.T) {
	r := &askRun{f: &askFlags{}}
	_ = r.applyRecordTo(agent.Record{Agent: "claude", Request: agent.RunOptions{NoTools: true}}, io.Discard)
	if !r.conf.noTools || r.conf.tools {
		t.Errorf("noTools=%v tools=%v; want noTools on, tools off", r.conf.noTools, r.conf.tools)
	}
	// Negative control: a record without NoTools clears an earlier value.
	r.conf.noTools = true
	_ = r.applyRecordTo(agent.Record{Agent: "claude", Request: agent.RunOptions{Tools: true}}, io.Discard)
	if r.conf.noTools || !r.conf.tools {
		t.Errorf("noTools=%v tools=%v; want tools on, noTools off", r.conf.noTools, r.conf.tools)
	}
}

// A replayed record keeps its --runner cli, so code mode is rechecked against the own CLI.
func TestApplyRecordRestoresRunner(t *testing.T) {
	r := &askRun{f: &askFlags{}}
	_ = r.applyRecordTo(agent.Record{Agent: "codex", Request: agent.RunOptions{Runner: "cli"}}, io.Discard)
	if r.conf.runner != "cli" {
		t.Errorf("runner = %q, want own", r.conf.runner)
	}
	if mode, why, _ := validateCodemode("on", "codex", r.conf.runner, true, false); mode != "off" || why == "" {
		t.Errorf("own runner codemode = %q %q, want off with a reason", mode, why)
	}
}

// A line with neither --tools nor --no-tools gets tools on; either typed flag, even =false, is honored.
func TestDefaultToolsOn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{{nil, true}, {[]string{"--tools"}, true}, {[]string{"--tools=false"}, false}, {[]string{"--no-tools"}, false}} {
		fs, f := askFlagSet()
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		defaultTools(fs, &f.conf)
		if f.conf.tools != tc.want {
			t.Errorf("args %v: tools = %v, want %v", tc.args, f.conf.tools, tc.want)
		}
	}
}

// --read-only is gone: ask, a --brief key and a batch line key fail as unknown.
func TestReadOnlyFlagIsGone(t *testing.T) {
	fs, _ := askFlagSet()
	if err := fs.Parse([]string{"--read-only"}); err == nil {
		t.Error("ask accepted --read-only")
	}
	if _, _, err := briefParts(`{"read-only":true,"prompt":"x"}`, strings.NewReader("")); err == nil {
		t.Error("brief accepted read-only")
	}
	lines, err := readTaskLines(strings.NewReader(`{"prompt":"p","read-only":true}` + "\n"))
	if err != nil || len(lines) != 1 {
		t.Fatalf("readTaskLines = %d lines, %v", len(lines), err)
	}
	if _, err := parseTask(lines[0], "codex", agent.RunOptions{}, false, t.TempDir(), map[string]bool{}); err == nil {
		t.Error("batch line accepted read-only")
	}
}

func TestResolveAskPromptBoundsStdin(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdin
	os.Stdin = r
	writerDone := make(chan struct{})
	go writeOversizePrompt(w, writerDone)
	t.Cleanup(func() {
		os.Stdin = original
		_ = r.Close()
		_ = w.Close()
		<-writerDone
	})
	type result struct {
		prompt string
		err    error
	}
	results := make(chan result, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		prompt, err := resolveAskPrompt("-")
		results <- result{prompt, err}
	}()
	t.Cleanup(func() { _ = r.Close(); <-readerDone })
	select {
	case got := <-results:
		want := agent.PromptTooLarge(agent.MaxPromptBytes+1, agent.MaxPromptBytes)
		if got.prompt != "" || !errors.Is(got.err, agent.ErrPromptTooLarge) || got.err.Error() != want.Error() {
			t.Fatalf("resolveAskPrompt = (%q, %v), want empty prompt and %q", got.prompt, got.err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("resolveAskPrompt waited for EOF instead of stopping at MaxPromptBytes+1")
	}
}

func writeOversizePrompt(w *os.File, done chan<- struct{}) {
	defer close(done)
	chunk := []byte(strings.Repeat("x", 4<<10))
	for range 4096 {
		if _, err := w.Write(chunk); err != nil {
			return
		}
	}
	// Keep the write end open until cleanup: even a finite oversized stream must not require EOF.
}

func TestAskJobRestoresRecordedLead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "say ok", Lead: "qa"}, time.Now())
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--job", rec.ID}); err != nil {
		t.Fatal(err)
	}
	r := (&askRun{ctx: t.Context()}).takeFlags(fs, f)
	if code, done := r.applyRecord(); done || code != 0 {
		t.Fatalf("applyRecord = %d, %v", code, done)
	}
	if got, _ := r.request(r.prompt); got.Lead != "qa" {
		t.Fatalf("job lead = %q, want qa", got.Lead)
	}
}

func TestAskRetryPreservesRecordedLead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "say ok", Lead: "recorded-profile"}, time.Now())
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, flag, wantLead, wantRoute string
	}{
		{"recorded lead", "", "recorded-profile", ""},
		{"profile override", "--profile", "", "replacement-profile"},
		{"provider override", "--provider", "", "replacement-profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--retry", rec.ID}
			if tc.flag != "" {
				args = append(args, tc.flag, "replacement-profile")
			}
			fs, f := askFlagSet()
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			r := (&askRun{ctx: t.Context(), args: args}).takeFlags(fs, f)
			if code, done := loadAskRetry(r); done || code != 0 {
				t.Fatalf("loadAskRetry = %d, %v", code, done)
			}
			if got, _ := r.request(r.prompt); got.Lead != tc.wantLead {
				t.Fatalf("replayed lead = %q, want %q", got.Lead, tc.wantLead)
			}
			if got := r.conf.profile + r.conf.provider; got != tc.wantRoute {
				t.Fatalf("explicit route = %q, want %q", got, tc.wantRoute)
			}
		})
	}
}

// A lead that fell back from dev to qa replays as a qa lead: the request records the profile the retry leads on.
func TestRetryLeadFollowsAnsweringRoute(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"none"}},`+
		`"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"none"}}}}}`)
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "x", Provider: "dev", Lead: "dev"}, time.Now())
	rec.RanRoute = route.Route{Provider: "databricks", Profile: "qa"}
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	args := []string{"--retry", rec.ID}
	fs, f := askFlagSet()
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	r := (&askRun{ctx: t.Context(), args: args}).takeFlags(fs, f)
	if code, done := loadAskRetry(r); done || code != 0 {
		t.Fatalf("loadAskRetry = %d, %v", code, done)
	}
	if got, _ := r.request(r.prompt); got.Lead != "qa" || got.Provider != "qa" {
		t.Fatalf("replayed lead %q profile %q, want qa for both", got.Lead, got.Provider)
	}
}

// A retried run keeps the recorded user identity into its own record; a typed --user sets it.
func TestRetryKeepsRecordedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"recorded --user", nil, "user"},
		{"typed --user", []string{"--user"}, "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliEnv(t)
			cliFakes(t)
			rec := agent.NewRecord("claude", agent.RunOptions{Fallback: route.FallbackNone, Prompt: "reply ok",
				Identity: "user", WorkDir: t.TempDir()}, time.Now())
			rec.FallbackPolicy, rec.Status = route.FallbackNone, "error"
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			code, out, stderr := runCLI(t, append([]string{"ask", "--retry", rec.ID, "--format", "json"}, tc.args...)...)
			if code != 0 {
				t.Fatalf("retry: %d, %s, %s", code, out, stderr)
			}
			if got := agent.RecentRecords(5)[0]; got.ID == rec.ID || got.Request.Identity != tc.want {
				t.Fatalf("retried record %s identity %q, want %q", got.ID, got.Request.Identity, tc.want)
			}
		})
	}
}

// The record's identity replays as --user, the flag that reaches the credentials; typed keys keep their precedence.
func TestRecordOverlayReplaysIdentity(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"none"}}}}}`)
	for _, tc := range []struct {
		name, asked string
		args        []string
		typed       agentconfig.Overlay
		flagRoute   bool
		want        string
	}{
		{"unit identity", "", nil, agentconfig.Overlay{}, false, ""},
		{"recorded --user", "user", nil, agentconfig.Overlay{}, false, "user"},
		{"typed --user", "", []string{"--user"}, agentconfig.Overlay{}, false, "user"},
		{"typed overlay identity", "", nil, agentconfig.Overlay{Provider: "databricks", Profile: "qa", Identity: "user"}, false, "user"},
		{"typed route drops the unit's", "", nil, agentconfig.Overlay{}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "x", Identity: tc.asked}, time.Now())
			rec.Overlay = &agent.StoredOverlay{Provider: "databricks", Profile: "qa", Identity: "sp"}
			fs, f := askFlagSet()
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			r := (&askRun{ctx: t.Context(), typedOv: tc.typed, ovTyped: !tc.typed.Route().IsZero(), flagRoute: tc.flagRoute}).takeFlags(fs, f)
			if err := r.mergeRecordOverlay(rec); err != nil {
				t.Fatal(err)
			}
			if f.identity != tc.want {
				t.Fatalf("replayed --user %q, want %q", f.identity, tc.want)
			}
		})
	}
}

// A --retry rejoins its recorded parent only from that parent's tree, or top-level while the parent runs.
func TestAskRetryLineage(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Now()
	parent := agent.NewRecord("claude", agent.RunOptions{Prompt: "p"}, now)
	parent.Depth, parent.Status = 1, "ok"
	caller := agent.NewRecord("gemini", agent.RunOptions{Prompt: "g"}, now.Add(time.Millisecond))
	child := agent.NewRecord("codex", agent.RunOptions{Prompt: "c"}, now.Add(2*time.Millisecond))
	child.Parent, child.Depth = parent.ID, 2
	live := agent.NewRecord("claude", agent.RunOptions{Prompt: "l"}, now.Add(3*time.Millisecond))
	liveChild := agent.NewRecord("codex", agent.RunOptions{Prompt: "lc"}, now.Add(4*time.Millisecond))
	liveChild.Parent, liveChild.Depth = live.ID, 1
	sibling := agent.NewRecord("gemini", agent.RunOptions{Prompt: "s"}, now.Add(5*time.Millisecond))
	sibling.Parent, sibling.Depth = parent.ID, 2
	for _, rec := range []agent.Record{parent, caller, child, live, liveChild, sibling} {
		if err := rec.Save(); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, caller, callerDepth, wantParent string
		rec                                   agent.Record
		wantDepth                             int
	}{
		{"caller is the parent, depth env stale", parent.ID, "4", parent.ID, child, 2},
		{"caller descends from the parent", sibling.ID, "2", parent.ID, child, 2},
		{"top level, parent finished", "", "", "", child, 0},
		{"top level, parent running", "", "", live.ID, liveChild, 1},
		{"nested caller in another tree", caller.ID, "0", caller.ID, child, 1},
		{"send resumes under itself", child.ID, "2", child.ID, child, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vals := proc.Values{}
			if tc.caller != "" {
				vals[proc.DispatchIDEnv], vals[proc.DispatchDepthEnv] = tc.caller, tc.callerDepth
			}
			_, values := agent.RunValues(retryLineage(proc.WithValues(t.Context(), vals), tc.rec), nil)
			got := agent.NewRecord("codex", agent.RunOptions{Prompt: "c", Values: values}, time.Now())
			if got.Parent != tc.wantParent || got.Depth != tc.wantDepth {
				t.Fatalf("retry lineage = %q depth %d, want %q depth %d", got.Parent, got.Depth, tc.wantParent, tc.wantDepth)
			}
		})
	}
}

func TestAskRetryWorkdir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	here, typed, gone := t.TempDir(), t.TempDir(), t.TempDir()+"/removed"
	sub := t.TempDir()
	for _, tc := range []struct {
		name, cwd, tree, repo, flag, want string
		fail                              bool
	}{
		{"recorded repo", "", "", here, "", here, false},
		{"recorded cwd", sub, here, "/elsewhere", "", sub, false},
		{"recorded tree", "", here, "/elsewhere", "", here, false},
		{"missing dir refused", "", "", gone, "", gone, true},
		{"typed wins", "", "", gone, typed, typed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "p", TimeoutTyped: true}, time.Now())
			rec.Cwd, rec.Tree, rec.Repo = tc.cwd, tc.tree, tc.repo
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			args := []string{"--retry", rec.ID}
			if tc.flag != "" {
				args = append(args, "--workdir", tc.flag)
			}
			fs, f := askFlagSet()
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			r := (&askRun{ctx: t.Context(), args: args}).takeFlags(fs, f)
			code, done := loadAskRetry(r)
			if tc.fail != (done && code == 2) {
				t.Fatalf("loadAskRetry = %d, %v, fail want %v", code, done, tc.fail)
			}
			if !tc.fail && (f.workdir != tc.want || !r.conf.timeoutTyped) { // the record's timeout_typed must survive the replay
				t.Fatalf("workdir = %q, want %q", f.workdir, tc.want)
			}
		})
	}
}

// --retry keeps the recorded fallback policy over AGENT_ERROR_FALLBACK; a record without one takes the env mode.
func TestAskRetryFallbackFromEnv(t *testing.T) {
	for _, tc := range []struct{ recorded, env, want string }{
		{"pin", "all", "pin"}, {"none", "1", "none"}, {"", "pin", "pin"}, {"", "none", "none"}, {"", "1", "all"}, {"", "", "none"},
	} {
		t.Run(tc.recorded+"/"+tc.env, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv(router.EnvFallback, tc.env)
			rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "p"}, time.Now())
			rec.FallbackPolicy = tc.recorded
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			args := []string{"--retry", rec.ID}
			fs, f := askFlagSet()
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			mode, _ := router.FallbackSetting(t.Context(), "")
			r := (&askRun{ctx: t.Context(), args: args}).takeFlags(fs, f)
			r.conf.fallback = router.ParseFallback(mode) // runCtx does this before the phases when --fallback is not typed
			if code, done := loadAskRetry(r); done || code != 0 {
				t.Fatalf("loadAskRetry = %d, %v", code, done)
			}
			if r.conf.fallback != tc.want {
				t.Fatalf("fallback = %q, want %q", r.conf.fallback, tc.want)
			}
		})
	}
}

// Given a limit-only, budget, env or codexNetwork overlay, overlayLocal refuses --live/--host for all but limits.
func TestOverlayLocalRefusalNamesKeys(t *testing.T) {
	cases := []struct {
		name, doc, want string
	}{
		{"limits pass", `{"maxChildren":2,"maxTreeTokens":9}`, ""},
		{"budget", `{"budgetUSD":1.5}`, "budgetUSD/budgetCredits"},
		{"env", `{"set":{"A":"b"}}`, "set/unset/keep cannot"},
		{"codexNetwork", `{"codexNetwork":true}`, "overlay codexNetwork cannot"},
	}
	for _, c := range cases {
		ov, err := agentconfig.LoadOverlayContext(context.Background(), c.doc, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		err = overlayLocal(ov, true, "")
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
	}
}

// Flags parse in any position and the dispatch hooks predict the same route; "--" ends flags, an unknown one exits 2.
func TestParseAskArgsFlagPositions(t *testing.T) {
	rows := []struct {
		name    string
		args    []string
		pos     []string
		tools   bool
		profile string
		code    int
	}{
		{"flag after prompt", []string{"do x", "--tools"}, []string{"do x"}, true, "", 0},
		{"flag before prompt", []string{"--tools", "do x"}, []string{"do x"}, true, "", 0},
		{"value flag after prompt", []string{"do x", "--profile", "qa"}, []string{"do x"}, false, "qa", 0},
		{"value flag before prompt", []string{"--profile", "qa", "do x"}, []string{"do x"}, false, "qa", 0},
		{"flag=value after prompt", []string{"do x", "--profile=qa"}, []string{"do x"}, false, "qa", 0},
		{"flag=value before prompt", []string{"--profile=qa", "do x"}, []string{"do x"}, false, "qa", 0},
		{"after -- is verbatim", []string{"--tools", "--", "a", "--tools", "--profile", "qa"}, []string{"a", "--tools", "--profile", "qa"}, true, "", 0},
		{"dash prompt after --", []string{"--", "-1 is wrong"}, []string{"-1 is wrong"}, false, "", 0},
		{"dash prompt without --", []string{"-1 is wrong"}, nil, false, "", 2},
		{"unknown trailing flag", []string{"do x", "--foo"}, nil, false, "", 2},
		{"quoted prompt with a flag word", []string{"explain --tools please"}, []string{"explain --tools please"}, false, "", 0},
		{"stdin dash", []string{"-", "--tools"}, []string{"-"}, true, "", 0},
	}
	for _, r := range rows {
		fs, f := askFlagSet()
		fs.SetOutput(io.Discard)
		pos, code, _ := parseAskArgs(fs, r.args)
		if code != r.code || !slices.Equal(pos, r.pos) || f.conf.tools != r.tools || f.conf.profile != r.profile {
			t.Errorf("%s: got pos %q code %d tools %v profile %q, want %q %d %v %q", r.name, pos, code, f.conf.tools, f.conf.profile, r.pos, r.code, r.tools, r.profile)
		}
		w, ok := dispatchhook.ParseAskWords(r.args)
		if ok != (r.code == 0) || ok && (!slices.Equal(w.Pos, r.pos) || w.Has("tools") != r.tools || w.Value("profile") != r.profile) {
			t.Errorf("%s: hook predicts pos %q ok %v tools %v profile %q, ask ran %q %d %v %q",
				r.name, w.Pos, ok, w.Has("tools"), w.Value("profile"), r.pos, r.code, r.tools, r.profile)
		}
	}
}

// Every flag ask registers parses the same in the hooks' grammar: a bool takes no value, any other takes the next word.
func TestHookGrammarCoversEveryAskFlag(t *testing.T) {
	fs, _ := askFlagSet()
	fs.VisitAll(func(f *flag.Flag) {
		args := []string{"--" + f.Name, "v", "task"}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			args = []string{"--" + f.Name, "task"}
		}
		w, ok := dispatchhook.ParseAskWords(args)
		if !ok || !w.Has(f.Name) || !slices.Equal(w.Pos, []string{"task"}) {
			t.Errorf("--%s: hooks parse %q ok %v pos %q", f.Name, args, ok, w.Pos)
		}
	})
}

func TestRefuseAgentWord(t *testing.T) {
	for _, tc := range []struct {
		args []string
		bad  bool
	}{
		{[]string{"copilot", "reply OK"}, true},
		{[]string{"--agent", "copilot", "copilot", "x"}, false},
		{[]string{"--", "copilot", "is", "great"}, false},
		{[]string{"codexes", "go"}, false},
	} {
		fs, _ := askFlagSet()
		pos, code, done := parseAskArgs(fs, tc.args)
		if done {
			t.Fatalf("%v: parse exit %d", tc.args, code)
		}
		if err := refuseAgentWord(fs, tc.args, pos); (err != nil) != tc.bad {
			t.Errorf("%v: err=%v, want refusal=%v", tc.args, err, tc.bad)
		}
	}
}

// A retry of a cut-off run leaves its route only when no model, agent or --fallback none pins it.
func TestMoveOffCutoff(t *testing.T) {
	cut := func(agentName, kind string) agent.Record {
		return agent.Record{ID: "r1", Agent: agentName, Cutoff: kind}
	}
	for _, tc := range []struct {
		name, args, fallback string
		rec                  agent.Record
		typedModel           bool
		wantAgent, wantNote  string
	}{
		{"moves", "", "all", cut("codex", agent.CutoffIdle), false, "claude", "retrying on claude"},
		{"typed model", "", "all", cut("codex", agent.CutoffIdle), true, "codex", "a typed model"},
		{"fallback none", "", "none", cut("codex", agent.CutoffDeadline), false, "codex", "--fallback none"},
		{"model auto typed", "--model=auto", "all", cut("codex", agent.CutoffDeadline), false, "claude", "retrying on claude"},
		{"claude failed", "", "all", cut("claude", agent.CutoffStall), false, "claude", "claude failed"},
		{"agent typed", "--agent=codex", "all", cut("codex", agent.CutoffIdle), false, "codex", ""},
		{"cancelled", "", "all", cut("codex", agent.CutoffCancelled), false, "codex", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, f := askFlagSet()
			args := strings.Fields(tc.args)
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			r := (&askRun{ctx: t.Context()}).takeFlags(fs, f)
			r.conf.name, r.conf.model, r.conf.fallback, r.conf.modelTyped = tc.rec.Agent, cmp.Or(r.conf.model, "gpt-x"), tc.fallback, tc.typedModel
			var note strings.Builder
			moveOffCutoff(r, tc.rec, &note, "")
			if r.conf.name != tc.wantAgent || (tc.wantNote == "") != (note.Len() == 0) || !strings.Contains(note.String(), tc.wantNote) {
				t.Fatalf("agent %q note %q, want %q containing %q", r.conf.name, note.String(), tc.wantAgent, tc.wantNote)
			}
			if tc.wantAgent == "claude" && tc.rec.Agent != "claude" && r.conf.model != "" {
				t.Fatalf("model %q kept across the move", r.conf.model)
			}
		})
	}
}

// A plain resubmit of a task that cut off within the hour follows the --retry rule; success or age lifts it.
func TestGuardResubmit(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, fallback, ran string
		typed               bool
		age                 time.Duration
		cleared             bool
		wantAgent, wantNote string
	}{
		{"untyped moves", "all", "codex", false, 5 * time.Minute, false, "claude", "(5m0s ago) cut off (stall) on codex; retrying on claude (--model or --fallback none keeps"},
		{"typed keeps", "all", "codex", true, 5 * time.Minute, false, "codex", "a typed model"},
		{"fallback none keeps", "none", "codex", false, 5 * time.Minute, false, "codex", "--fallback none"},
		{"claude cut off keeps", "all", "claude", false, 5 * time.Minute, false, "claude", "claude failed"},
		{"older than 60 minutes", "all", "codex", false, 61 * time.Minute, false, "codex", ""},
		{"success cleared it", "all", "codex", false, 5 * time.Minute, true, "codex", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			rec := agent.Record{ID: "r1", Agent: tc.ran, Request: agent.RunOptions{Model: "gpt-x", Prompt: "task"}}
			rec.Finish(wire.Result{}, agent.ErrStalled, 0)
			if err := rec.NoteCutoff(now.Add(-tc.age)); err != nil {
				t.Fatal(err)
			}
			if tc.cleared {
				ok := rec
				ok.Finish(wire.Result{}, nil, 0)
				if err := ok.NoteCutoff(now); err != nil {
					t.Fatal(err)
				}
			}
			fs, f := askFlagSet()
			if err := fs.Parse([]string{"--agent=" + tc.ran}); err != nil { // a resubmit always types --agent
				t.Fatal(err)
			}
			r := (&askRun{ctx: t.Context()}).takeFlags(fs, f)
			r.conf.name, r.conf.model, r.conf.fallback, r.conf.modelTyped = tc.ran, "gpt-x", tc.fallback, tc.typed
			var note strings.Builder
			guardResubmit(r, "task \n", &note, now)
			if r.conf.name != tc.wantAgent || (tc.wantNote == "") != (note.Len() == 0) || !strings.Contains(note.String(), tc.wantNote) {
				t.Fatalf("agent %q note %q, want %q containing %q", r.conf.name, note.String(), tc.wantAgent, tc.wantNote)
			}
		})
	}
}

// --model auto asks for rotation and pins nothing, so a cut-off retry of it moves; a real id stays typed.
func TestMarkTypedAutoIsNoPin(t *testing.T) {
	for model, want := range map[string]bool{"auto": false, "opus": true, "databricks-gpt-6-astra": true} {
		fs, f := askFlagSet()
		if err := fs.Parse([]string{"--model", model}); err != nil {
			t.Fatal(err)
		}
		markTyped(fs, &f.conf)
		if f.conf.modelTyped != want {
			t.Fatalf("--model %s typed = %v, want %v", model, f.conf.modelTyped, want)
		}
	}
}

// A typed route is taken whole: --profile names its own row's provider, never the session's, and a record's qa never mixes in.
func TestFlagRouteTakenWhole(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"key","env":"DEV_WS_TOKEN"}}}}}`)
	t.Setenv(providers.EnvSessionProfile, "ultra")
	parse := func(args ...string) (*flag.FlagSet, *askFlags) {
		fs, f := askFlagSet()
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return fs, f
	}
	if _, f := parse("--profile", "dev"); flagRoute(&f.conf) != (route.Route{Provider: "databricks", Profile: "dev"}) {
		t.Errorf("--profile dev under an ultra session = %+v, want {databricks dev}", flagRoute(&f.conf))
	}
	fs, f := parse("--provider", "databricks")
	r := (&askRun{ctx: t.Context(), ag: "opencode", recCoworker: route.Route{Provider: "databricks", Profile: "qa"}, flagRoute: true}).takeFlags(fs, f)
	value, err := confinementValue(r)
	if got := r.poolValue(value); err != nil || got != (route.Route{Provider: "databricks", Profile: "auto"}) {
		t.Errorf("record qa with --provider databricks: confinement %+v (err %v), want databricks:auto", got, err)
	}
	ov := agentconfig.Overlay{Provider: "databricks", Profile: "dev"}
	fs, f = parse("--profile", "dev")
	if err := flagConflict(fs, &f.conf, f.identity, flagRoute(&f.conf), ov); err != nil {
		t.Errorf("equal --profile dev and overlay dev: %v, want none", err)
	}
	fs, f = parse("--model", "opus")
	if err := flagConflict(fs, &f.conf, f.identity, flagRoute(&f.conf), agentconfig.Overlay{Model: "sonnet"}); err == nil {
		t.Error("--model opus against overlay sonnet: want a conflict")
	}
}

func TestRecoverClaimReleasedOnlyByHolder(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("t", agent.RunOptions{Prompt: "x"}, time.Now().Add(-time.Minute)) // in budget
	rec.Status = "error"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ctx := func() context.Context {
		return context.WithValue(context.Background(), recoverKey{}, &recoverClaim{from: rec.ID})
	}
	a, b := ctx(), ctx()
	if err := claimRecover(a); err != nil {
		t.Fatal(err)
	}
	if err := claimRecover(b); err == nil {
		t.Fatal("second claim must be refused")
	}
	releaseRecover(b) // the loser must not drop the winner's claim
	if err := claimRecover(ctx()); err == nil {
		t.Fatal("loser's release freed the winner's claim")
	}
	releaseRecover(a) // an early failure frees it
	if err := claimRecover(ctx()); err != nil {
		t.Fatalf("claim leaked after release: %v", err)
	}
}

// A live holder is refused with checkResumable's own text, so the message is the one users already see.
func TestClaimRecoverLiveHolderKeepsMessage(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("t", agent.RunOptions{Prompt: "x"}, time.Now())
	rec.PID = os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), recoverKey{}, &recoverClaim{from: rec.ID})
	want := checkResumable(rec)
	if err := claimRecover(ctx); err == nil || want == nil || err.Error() != want.Error() {
		t.Fatalf("claimRecover of a live holder = %v, want %v", err, want)
	}
}

func TestValidateCodemodeTable(t *testing.T) {
	cases := []struct {
		mode, ag string
		direct   bool
		want     string
		reason   bool
	}{
		{"on", "claude", true, "on", false},
		{"on", "claude", false, "off", true},
		{"only", "claude", true, "off", true},
		{"on", "opencode", false, "on", false},
		{"only", "opencode", false, "off", true},
		{"on", "codex", true, "off", true},
		{"off", "codex", true, "", false},
	}
	for _, c := range cases {
		got, why, err := validateCodemode(c.mode, c.ag, "", true, c.direct)
		if err != nil || got != c.want || (why != "") != c.reason {
			t.Errorf("validateCodemode(%q, %q, direct=%v) = %q, %q, %v", c.mode, c.ag, c.direct, got, why, err)
		}
	}
	if _, _, err := validateCodemode("onn", "claude", "", true, true); err == nil {
		t.Error("a misspelled mode must still error")
	}
}

func TestCodemodeRouteGuards(t *testing.T) {
	for _, ag := range []string{"claude", "opencode"} {
		if got, why, err := validateCodemode("on", ag, "", false, true); err != nil || got != "off" || why == "" {
			t.Errorf("%s --codemode on without tools = %q, %q, %v", ag, got, why, err)
		}
	}
}

func TestCodemodeLineAndDirectRoute(t *testing.T) {
	if directRoute("", "") || directRoute("databricks", "dev") || !directRoute("anthropic", "") {
		t.Error("directRoute must be true only for an explicit anthropic route")
	}
	line := agent.RunOptions{Codemode: "on", Tools: true, Provider: "dev"}
	if err := lineCapable("claude", &line); err != nil || line.Codemode != "off" || line.CodemodeReason == "" {
		t.Errorf("batch line on a gateway profile: %v %q %q", err, line.Codemode, line.CodemodeReason)
	}
}

func TestReplayCodemode(t *testing.T) {
	anthropic := route.Route{Provider: "anthropic", Profile: "my-anthropic"}
	for _, tc := range []struct {
		name    string
		f       askFlags
		profile string
		r       askRun
		want    string
	}{
		{"a gateway profile", askFlags{retry: "x"}, "dev", askRun{}, "off"},
		{"not a replay", askFlags{}, "dev", askRun{}, "on"},
		{"the overlay's direct route", askFlags{retry: "x"}, "my-anthropic", askRun{ov: agentconfig.Overlay{Provider: "anthropic", Profile: "my-anthropic"}}, "on"},
		{"the record's route alone", askFlags{retry: "x"}, "my-anthropic", askRun{recCoworker: anthropic}, "on"},
		{"the record's route under --job", askFlags{job: "x"}, "my-anthropic", askRun{recCoworker: anthropic}, "on"},
		{"a typed route drops the record's", askFlags{retry: "x"}, "my-anthropic", askRun{recCoworker: anthropic, flagRoute: true}, "off"},
	} {
		f, r := tc.f, &tc.r
		r.f, r.conf = &f, runConf{name: "claude", codemode: "on", tools: true, profile: tc.profile}
		if err := r.replayCodemode(); err != nil || r.conf.codemode != tc.want {
			t.Errorf("%s: code mode %q (%v), want %s", tc.name, r.conf.codemode, err, tc.want)
		}
	}
}

func TestRunnerFlagValidatesAndCarries(t *testing.T) {
	if err := runnerCheck("bogus"); err == nil {
		t.Fatal("--runner bogus accepted")
	}
	if err := runnerCheck("cli"); err != nil {
		t.Fatalf("--runner cli: %v", err)
	}
	ctx, err := carryOverlay(context.Background(), agentconfig.Overlay{Runner: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if ov, _ := agentconfig.LoadOverlayContext(ctx, "", nil); ov.Runner != route.RunnerCLI {
		t.Fatalf("carried runner = %q, want own", ov.Runner)
	}
}

func TestPiRunnerCLIsCodemode(t *testing.T) {
	if got, _, _ := validateCodemode("on", "codex", route.RunnerCLI, true, false); got != "off" {
		t.Errorf("codex --runner cli code mode = %q, want off", got)
	}
	if got, _, _ := validateCodemode("on", "opencode", "", true, false); got != "on" {
		t.Errorf("opencode --codemode on = %q, want its own row to keep on", got)
	}
	if piRunnerLeads("codex", "", true) || piRunnerLeads("claude", "", false) {
		t.Error("a direct route or an agent with its own code-mode row must not be pi-led")
	}
}

// The vault CODEMODE turns code mode on for an agent with its own row, never for another agent's pi-runner ask.
func TestVaultCodemodeDoesNotLeadPiRunner(t *testing.T) {
	vaulttest.Use(t)
	if err := providers.SetCustomEnv(rtkwrap.CodemodeEnv, "on"); err != nil {
		t.Fatal(err)
	}
	if got, why, err := validateCodemode("", "codex", "", true, false); got != "" || why != "" || err != nil {
		t.Errorf("untyped codex = %q %q %v, want no code mode", got, why, err)
	}
	if got, _, _ := validateCodemode("", agentid.Pi, "", true, false); got != "on" {
		t.Errorf("untyped pi = %q, want the vault's on", got)
	}
}

func TestGoogleToolsFlag(t *testing.T) {
	if err := googleToolsCheck(&runConf{name: "gemini", googleTools: "url,code"}); err != nil {
		t.Fatalf("url,code: %v", err)
	}
	for _, f := range []*runConf{{name: "codex", googleTools: "url"}, {name: "gemini", googleTools: "bogus"}, {name: "gemini", googleTools: "computer_use"}, {name: "gemini", googleTools: "computer"}} {
		if googleToolsCheck(f) == nil {
			t.Errorf("accepted %+v", f)
		}
	}
	r := &askRun{f: &askFlags{}}
	_ = r.applyRecordTo(agent.Record{Agent: "gemini", Request: agent.RunOptions{GoogleTools: []string{"url", "code"}}}, io.Discard)
	if r.conf.googleTools != "url,code" {
		t.Errorf("replayed google tools = %q", r.conf.googleTools)
	}
}

func TestFinalGoogleToolsDropsRecordOnly(t *testing.T) {
	c := &runConf{name: "claude", googleTools: "url"}
	if err := finalGoogleTools(c, ""); err != nil || c.googleTools != "" {
		t.Fatalf("record-only: err=%v tools=%q", err, c.googleTools)
	}
	if finalGoogleTools(&runConf{name: "codex", googleTools: "url"}, "url") == nil {
		t.Fatal("typed list on codex accepted")
	}
	if err := finalGoogleTools(&runConf{name: "gemini", googleTools: "url"}, "url"); err != nil {
		t.Fatalf("gemini: %v", err)
	}
	req := agent.RunOptions{GoogleTools: []string{"url"}}
	if err := lineCapable("codex", &req); err != nil || req.GoogleTools != nil {
		t.Fatalf("batch line: err=%v tools=%v", err, req.GoogleTools)
	}
}

// A cut-off retry moved to claude replays its fence and policy with claude's own CLI and no leading workspace (D5).
func TestRetryReplayPlanCutoff(t *testing.T) {
	ran := agent.RoutePlan{Agent: "codex", Runners: []agent.Runner{{Kind: agent.RunnerPi, Agent: "codex"}},
		Pool: []agent.Workspace{{Profile: "qa"}}, Fence: route.Fence{Open: true},
		Fallback: router.Policy{Kind: router.PolicyAnyInFence, Source: router.PolicyTyped}}
	rec := agent.Record{ID: "d-1", Agent: "codex", Cutoff: agent.CutoffDeadline, RoutePlan: &ran}
	fs, _ := askFlagSet()
	got := replayPlan(fs, rec, true)
	want := []agent.Runner{{Kind: agent.RunnerCLI, Agent: agentid.Claude}}
	if got.Agent != agentid.Claude || !slices.Equal(got.Runners, want) || got.Pool != nil || got.Fallback != ran.Fallback || !got.Fence.Open {
		t.Fatalf("replay = %+v; want claude own CLI, no pool, the recorded fence and policy", got)
	}
	if ran.Agent != "codex" || len(ran.Pool) != 1 {
		t.Fatalf("replayPlan mutated the record's plan: %+v", ran)
	}
}

// A background retry's --job child replays the plan its parent took from the retried run.
func TestRetryJobChildReplaysPlan(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	plan := &agent.RoutePlan{Agent: "codex", Fence: route.Fence{Open: true}}
	rec := agent.NewRecord("codex", agent.RunOptions{Prompt: "say ok"}, time.Now())
	rec.RoutePlan, rec.RetryOf = plan, "d-1"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--job", rec.ID}); err != nil {
		t.Fatal(err)
	}
	r := (&askRun{ctx: t.Context(), args: []string{"--job", rec.ID}}).takeFlags(fs, f)
	if rc, done := r.applyRecord(); done || rc != 0 {
		t.Fatalf("applyRecord = %d, %v", rc, done)
	}
	got, ok := agent.RetriedOf(r.ctx)
	if !ok || got.ID != "d-1" || got.Plan == nil || got.Plan.Agent != "codex" || !got.Plan.Fence.Open {
		t.Fatalf("job child retried = %+v, %v; want d-1 with the record's plan", got, ok)
	}
}

func TestCheckRoutePair(t *testing.T) {
	reg := &providers.Registry{}
	if err := checkRoutePair(reg, "noprofiles", ""); err != nil {
		t.Errorf("a provider with no profiles alone: %v", err)
	}
	if err := checkRoutePair(reg, "", ""); err != nil {
		t.Errorf("no route: %v", err)
	}
	if err := checkTypedRoute(&askFlags{}, &runConf{provider: "databricks:dev"}, ""); err == nil {
		t.Error("colon form accepted")
	}
	if err := checkRoutePair(reg, "", "databricks·dev"); err == nil {
		t.Error("qualified profile without a provider accepted")
	}
	if route.ColonForm(filepath.Join(t.TempDir(), "x")) {
		t.Error("a path is not a colon route")
	}
}

func TestRecordConfinementDefaultIsNone(t *testing.T) {
	if got, err := recordConfinement(route.Route{}, route.Route{Provider: "default"}); err != nil || !got.IsZero() {
		t.Errorf("default record = %+v, %v; want none", got, err)
	}
	if _, err := recordConfinement(route.Route{}, route.Route{Provider: "retired", Profile: "x"}); err == nil {
		t.Error("retired record accepted")
	}
}

// Launch and ask agree on the model: the key alone or an equal flag is one setting; a different flag is refused.
func TestFlagOverlayLaunchAskModelPrecedence(t *testing.T) {
	if _, _, err := agent.ParseArgs([]string{"--overlay", `{"model":"sonnet"}`, "--model", "opus"}, true); err == nil {
		t.Error("launch accepted --model opus beside overlay model sonnet")
	}
	for _, modelArgs := range [][]string{nil, {"--model", "sonnet"}, {"--model=sonnet"}} {
		args := append([]string{"--overlay", `{"model":"sonnet"}`}, modelArgs...)
		launch, rest, err := agent.ParseArgs(args, true)
		if err != nil || len(rest) != 0 {
			t.Fatalf("launch %v: rest %v, %v", args, rest, err)
		}
		fs, f := askFlagSet()
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		ov, err := agentconfig.LoadOverlayContext(t.Context(), f.overlay, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := (&askRun{}).takeFlags(fs, f)
		ov.Fold(r.keys)
		if r.conf.model != launch.Model {
			t.Errorf("%v: ask model %q, launch model %q", args, r.conf.model, launch.Model)
		}
	}
}

func TestFlagOverlayEnumDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		choices []string
	}{
		{"codemode", route.Codemodes}, {"runner", route.Runners},
	} {
		for _, value := range append([]string{"", "invalid"}, tc.choices...) {
			err := enumFlag(tc.name, value, tc.choices)
			if value != "invalid" {
				if err != nil {
					t.Errorf("%s=%q: %v", tc.name, value, err)
				}
				continue
			}
			want := "--" + tc.name + ` "invalid" must be ` + strings.Join(tc.choices, " or ")
			if err == nil || err.Error() != want {
				t.Errorf("%s: %v, want %s", tc.name, err, want)
			}
		}
	}
}
