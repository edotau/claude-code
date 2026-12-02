package ask

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/waves"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Two batches started in the same millisecond still get distinct batch ids.
func TestNewIDDistinctAtOneInstant(t *testing.T) {
	old := batchNow
	batchNow = func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { batchNow = old })
	a, b := newID(), newID()
	if a == b || !strings.HasPrefix(a, "batch-20261029T120000.000") {
		t.Errorf("ids %q and %q: want distinct ids that keep the batch-<stamp> prefix", a, b)
	}
}

// plan_task is validated per line: a bad one fails only its task, with the line number; a heading with a space passes.
func TestParseTaskPlanTask(t *testing.T) {
	in := `{"id":"a","prompt":"p","plan_task":"Phase 1.1"}` + "\n" + `{"id":"b","prompt":"p","plan_task":"bad/id"}` + "\n"
	lines, err := readTaskLines(strings.NewReader(in))
	if err != nil || len(lines) != 2 {
		t.Fatalf("readTaskLines = %d lines, %v", len(lines), err)
	}
	seen := map[string]bool{}
	good, err := parseTask(lines[0], "codex", agent.RunOptions{}, false, t.TempDir(), seen)
	if err != nil || good.Plan != "Phase 1.1" {
		t.Fatalf("Phase 1.1: plan %q, err %v", good.Plan, err)
	}
	bad, err := parseTask(lines[1], "codex", agent.RunOptions{}, false, t.TempDir(), seen)
	if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "plan_task") {
		t.Fatalf("bad/id error = %v, want line 2 plan_task error", err)
	}
	if bad.ID != "b" || bad.Plan != "" {
		t.Errorf("rejected task = id %q plan %q, want id kept and no plan", bad.ID, bad.Plan)
	}
}

// A line with trailing junk after its object is that line's error; Decoder.More alone accepts a stray '}'.
func TestReadTaskLinesRejectsTrailingJunk(t *testing.T) {
	in := "{\"prompt\":\"x\"}}\n{\"prompt\":\"a\"} {\"prompt\":\"b\"}\n{\"prompt\":\"ok\"}\n"
	got, err := readTaskLines(strings.NewReader(in))
	if err != nil || len(got) != 3 {
		t.Fatalf("got %d lines, err %v", len(got), err)
	}
	if got[0].Err == nil || got[1].Err == nil || got[2].Err != nil {
		t.Errorf("errs = %v / %v / %v, want error, error, nil", got[0].Err, got[1].Err, got[2].Err)
	}
}

func TestBatchLineOverlayRoute(t *testing.T) {
	base := agent.RunOptions{Provider: "ultra", Lead: "ultra"}
	lines, err := readTaskLines(strings.NewReader(
		`{"prompt":"x","overlay":{"provider":"databricks","profile":"dev"}}` + "\n" +
			`{"prompt":"x","profile":"qa","overlay":{"provider":"databricks","profile":"dev"}}` + "\n" +
			`{"prompt":"x","overlay":{"profile":"dev"}}` + "\n"))
	if err != nil || len(lines) != 3 {
		t.Fatalf("readTaskLines = %d, %v", len(lines), err)
	}
	req, _, err := lineRequest(lines[0], "codex", base)
	if err != nil || req.Route != (route.Route{Provider: "databricks", Profile: "dev"}) || req.Provider != "dev" || req.Lead != "" {
		t.Errorf("request %+v, error %v", req, err)
	}
	for i, want := range []string{"--profile qa conflicts with overlay profile dev", "provider: required"} {
		_, _, err := lineRequest(lines[i+1], "codex", base)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("line %d: error %v, want %q", i+2, err, want)
		}
	}
}

// Replaying a failed batch dispatch retains its session and task and leaves siblings alone.
func TestBatchDispatchReplay(t *testing.T) {
	failed := failBatchDispatch(t)
	code, out, stderr := runCLI(t, "ask", "--retry", failed.ID, "--format", "json")
	if code != 0 {
		t.Fatalf("replay: %d, %s, %s", code, out, stderr)
	}
	replayed := agent.RecentRecords(10)
	if len(replayed) != 3 {
		t.Fatalf("replay ran siblings: records = %d", len(replayed))
	}
	assertReplayedDispatch(t, failed, replayed[0])
}

// failBatchDispatch runs a two-dispatch batch and saves its newest dispatch as a failure.
func failBatchDispatch(t *testing.T) agent.Record {
	t.Helper()
	cliEnv(t)
	cliFakes(t)
	file := batchFile(t, cliTask(t, "a", "first"), cliTask(t, "b", "second"))
	code, out, stderr := runCLI(t, "ask", "--batch", file, "--agent", "claude", "--fallback", "none")
	if code != 0 {
		t.Fatalf("batch: %d, %s, %s", code, out, stderr)
	}
	recs := agent.RecentRecords(10)
	if len(recs) != 2 {
		t.Fatalf("batch records = %d", len(recs))
	}
	failed := recs[0]
	failed.Status, failed.Error = "error", "dispatch failed"
	if failed.SessionID == "" {
		t.Fatal("batch dispatch did not retain its returned session")
	}
	if err := failed.Save(); err != nil {
		t.Fatal(err)
	}
	return failed
}

// assertReplayedDispatch checks a replay kept the failed dispatch's task, session and answering route.
func assertReplayedDispatch(t *testing.T, failed, replayed agent.Record) {
	t.Helper()
	got := replayed.Request
	if failed.RanRoute.IsZero() || replayed.RanRoute != failed.RanRoute {
		t.Fatalf("replay ran on %+v, want the recorded %+v", replayed.RanRoute, failed.RanRoute)
	}
	if got.SessionID != failed.SessionID || got.Prompt != failed.Request.Prompt ||
		got.Provider != cmp.Or(failed.Request.Provider, failed.RanRoute.Profile) || got.Lead != failed.Request.Lead {
		t.Fatalf("replay lost task/session/route: %+v", got)
	}
}

// A line overlay's model is typed, so a fallback never swaps it; auto and no model stay untyped.
func TestBatchLineOverlayModelIsTyped(t *testing.T) {
	for overlay, want := range map[string]bool{`{"model":"sonnet"}`: true, `{"model":"auto"}`: false, `{"effort":"high"}`: false} {
		lines, err := readTaskLines(strings.NewReader(`{"prompt":"x","overlay":` + overlay + "}\n"))
		if err != nil {
			t.Fatal(err)
		}
		req, _, err := lineRequest(lines[0], "codex", agent.RunOptions{})
		if err != nil || req.ModelTyped != want {
			t.Errorf("overlay %s: ModelTyped %v (%v), want %v", overlay, req.ModelTyped, err, want)
		}
		if overlay == `{"model":"auto"}` { // an auto line overlay replaces a typed base model
			req, _, err = lineRequest(lines[0], "codex", agent.RunOptions{Model: "sonnet", ModelTyped: true})
			if err != nil || req.ModelTyped {
				t.Errorf("auto over a typed base: ModelTyped %v (%v), want false", req.ModelTyped, err)
			}
		}
	}
}

func TestBatchLineOverlayKeepsRunner(t *testing.T) {
	base := agent.RunOptions{Values: proc.Values{route.OverlayVar: `{"provider":"databricks","profile":"dev","budgetUSD":2}`, "X": "1"}}
	lines, err := readTaskLines(strings.NewReader(`{"prompt":"x","overlay":{"runner":"cli"}}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := lineRequest(lines[0], "codex", base)
	if err != nil {
		t.Fatal(err)
	}
	ov, err := agentconfig.LoadOverlayContext(proc.WithValues(context.Background(), req.Values), "", nil)
	if err != nil || ov.Runner != route.RunnerCLI || ov.Provider != "databricks" || ov.BudgetUSD == nil || req.Values["X"] != "1" {
		t.Errorf("overlay %+v, values %v, error %v", ov, req.Values, err)
	}
	if strings.Contains(base.Values[route.OverlayVar], "runner") {
		t.Errorf("the batch base values were mutated: %v", base.Values)
	}
}

func TestBatchLineKeepsFallbackPolicy(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: ""})
	base := agent.RunOptions{FallbackDefaulted: true, Values: proc.Values{route.OverlayVar: `{"maxChildren":2}`}}
	for _, policy := range []string{"none", "agents"} {
		line := decodeTaskLine([]byte(`{"prompt":"x","overlay":{"fallback":"`+policy+`"}}`), 1)
		task, err := buildTask(ctx, line, batchOpts{Agent: "claude", Fallback: "all"}, base, t.TempDir(),
			map[string]bool{}, func() *agent.Client { return &agent.Client{} })
		if err != nil {
			t.Fatal(err)
		}
		ov, err := agentconfig.LoadOverlayContext(proc.WithValues(ctx, task.Req.Values), "", nil)
		if err != nil || task.Req.Fallback != policy || task.Req.FallbackDefaulted || ov.Fallback != policy || ov.MaxChildren == nil {
			t.Fatalf("%s: request fallback %q defaulted %v, overlay %+v, err %v", policy,
				task.Req.Fallback, task.Req.FallbackDefaulted, ov, err)
		}
	}
	if base.Values[route.OverlayVar] != `{"maxChildren":2}` {
		t.Fatalf("base changed: %v", base.Values)
	}
}

func TestBatchOverlayRunKeys(t *testing.T) {
	line := decodeTaskLine([]byte(`{"prompt":"x","overlay":{"agent":"codex","tools":false,"timeout":"30s","noPersist":true,"tier":"deep"}}`), 1)
	task, err := parseTask(line, "claude", agent.RunOptions{Tools: true}, false, t.TempDir(), map[string]bool{})
	if err != nil || task.Agent != "codex" || task.Req.Tools || !task.Req.NoPersist ||
		task.Req.Timeout != 30*time.Second || !task.Req.TimeoutTyped || !strings.Contains(task.Req.Prompt, "Tier: deep") {
		t.Fatalf("task %+v, err %v", task, err)
	}
}

func TestBatchOverlayRouteSkipsPool(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: ""})
	line := decodeTaskLine([]byte(`{"prompt":"x","overlay":{"provider":"databricks","profile":"qa"}}`), 1)
	task, err := buildTask(ctx, line, batchOpts{Agent: "codex", Fallback: "none", Auto: "dev"}, agent.RunOptions{},
		t.TempDir(), map[string]bool{}, func() *agent.Client { return &agent.Client{} })
	if err != nil || task.arm != nil || task.Req.AutoArm || task.Req.Route.Profile != "qa" || task.Req.Provider != "qa" {
		t.Fatalf("task %+v, err %v, want qa without an auto arm", task, err)
	}
}

func TestBatchFallbackControlsModelPin(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: ""})
	line := decodeTaskLine([]byte(`{"prompt":"x","model":"claude-sonnet-5-5","overlay":{"fallback":"none"}}`), 1)
	task, err := buildTask(ctx, line, batchOpts{Agent: "claude", Fallback: "all", Swap: true, Auto: "dev"}, agent.RunOptions{},
		t.TempDir(), map[string]bool{}, func() *agent.Client { return &agent.Client{} })
	if err != nil || task.arm == nil || !task.arm.strict || task.Req.Fallback != "none" {
		t.Fatalf("arm %+v, fallback %q, err %v, want the line's strict model and fallback none", task.arm, task.Req.Fallback, err)
	}
}

// An explicit (overlay or batch) schema wins; else own files give the writing handback, none the read one.
func TestReturnSchemaPrecedence(t *testing.T) {
	const explicit = `{"type":"object"}`
	for _, tc := range []struct {
		name     string
		task     Task
		explicit string
		want     string
	}{
		{"explicit over writing task", Task{Own: []string{"a.go"}}, explicit, explicit},
		{"explicit over no task", Task{}, explicit, explicit},
		{"writing task", Task{Own: []string{"a.go"}}, "", wire.HandbackSchema(true)},
		{"read-only task", Task{Report: "r.md"}, "", wire.HandbackSchema(false)},
		{"no task", Task{}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.task.ReturnSchema(tc.explicit); got != tc.want {
				t.Errorf("ReturnSchema(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

func TestBatchLineOverlayResolvesAutoProfile(t *testing.T) {
	vaulttest.Use(t)
	prev := router.OwnLoginState
	t.Cleanup(func() { router.OwnLoginState = prev })
	router.OwnLoginState = func(string) providers.AuthState { return providers.AuthState{Present: true} }
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"google":{`+
		`"antigravity":null,"gemini-api":null,`+
		`"g-key":{"protocol":"gemini","base_url":"https://generativelanguage.googleapis.com","auth":{"type":"key","env":"MISSING_G_KEY"}},`+
		`"g-login":{"protocol":"gemini","base_url":"https://generativelanguage.googleapis.com","auth":{"type":"cli","login":"gemini"}}}}}`)
	line := decodeTaskLine([]byte(`{"id":"p1","agent":"gemini","prompt":"scout","overlay":{"provider":"google","profile":"auto"}}`), 1)
	req, name, err := lineRequest(line, "gemini", agent.RunOptions{})
	if err != nil || name != "gemini" || req.Route.Profile != "g-login" || req.Provider != "g-login" {
		t.Fatalf("lineRequest = %q %+v err %v, want gemini on g-login", name, req.Route, err)
	}
	if !strings.Contains(req.Values[route.OverlayVar], `"profile":"g-login"`) {
		t.Fatalf("overlay doc = %q, want resolved profile g-login", req.Values[route.OverlayVar])
	}
}

func TestPartitionRowRouteRotatesProviderProfiles(t *testing.T) {
	workers := []waves.Worker{
		{Agent: "gemini", Provider: "google", Profiles: []string{"g1"}},
		{Agent: "copilot", Provider: "databricks", Profiles: []string{"ws1", "ws2", "ws3"}},
		{Agent: "codex", Provider: "databricks", Profiles: []string{"ws1", "ws2", "ws3"}},
		{Agent: "opencode", Provider: "databricks", Profiles: []string{"ws1", "ws2", "ws3"}},
	}
	counts := map[string]int{}
	var got []string
	for i := range 4 {
		got = append(got, partitionRowRoute(i, "", workers, counts).profile)
	}
	want := []string{"google·g1", "databricks·ws1", "databricks·ws2", "databricks·ws3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("profiles = %v, want %v", got, want)
	}
}

func TestBatchOutputIncludesLiteralID(t *testing.T) {
	var buf strings.Builder
	env := wire.NewEnvelope(wire.Result{Answer: "ok"}, nil, "codex")
	env.TaskID = "task-42"
	if err := json.NewEncoder(&buf).Encode(batchOutput{ID: env.TaskID, Envelope: maskEnvelope(env)}); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["id"] != "task-42" || decoded["task_id"] != "task-42" {
		t.Fatalf("decoded = %v, want id=task-42 and task_id=task-42", decoded)
	}
}
