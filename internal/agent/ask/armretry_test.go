package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/agenttest"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// armRateFixture is armChildEnvFixture with a codex fake answering 429 (limited), 402 (broke) or 401 (denied); returns the dump dir.
func armRateFixture(t *testing.T, limited, broke []string, denied ...string) string {
	t.Helper()
	dump := armChildEnvFixture(t)
	var cond strings.Builder
	for _, w := range limited {
		fmt.Fprintf(&cond, `*"/p/%s/"*) echo '429 Too Many Requests: rate limit exceeded' >&2; exit 1;; `, w)
	}
	for _, w := range broke {
		fmt.Fprintf(&cond, `*"/p/%s/"*) echo '402 Payment Required: monthly quota exceeded' >&2; exit 1;; `, w)
	}
	for _, w := range denied {
		fmt.Fprintf(&cond, `*"/p/%s/"*) echo '401 Unauthorized: invalid token' >&2; exit 1;; `, w)
	}
	// the per-test answers live in a sourced file, so every test links the one codex script (see agenttest.LinkFake)
	if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "arm-codex-answer"),
		[]byte(`case "$all" in `+cond.String()+`*) echo hello;; esac`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agenttest.LinkFake(t, "codex", `case "$1 $2" in login*) echo "Logged in using ChatGPT"; exit 0;; `+
		`--version*|*--help*|debug*) echo 1.0.0; exit 0;; esac`+"\n"+
		`IFS= read -r dump < "$CLAUDE_CONFIG_DIR/arm-dump-path" || exit 1`+"\n"+
		`n=0; for f in "$dump"/*; do [ ! -f "$f" ] || n=$((n+1)); done`+"\n"+ // builtins: no ls|wc|tr spawns per launch
		`all="$* $(env)"; echo "$all" > "$dump/$n-codex"`+"\n"+
		`cat > /dev/null; . "$CLAUDE_CONFIG_DIR/arm-codex-answer"`)
	origRetry := [3]time.Duration{retry.DefaultBaseDelay, retry.DefaultMaxDelay, retry.RateLimitFloor}
	retry.DefaultBaseDelay, retry.DefaultMaxDelay, retry.RateLimitFloor = time.Millisecond, 2*time.Millisecond, time.Millisecond
	retry.ResetCooldowns()
	origFindings := armFindings
	armFindings = noCredential(nil)
	t.Cleanup(func() {
		retry.DefaultBaseDelay, retry.DefaultMaxDelay, retry.RateLimitFloor = origRetry[0], origRetry[1], origRetry[2]
		armFindings = origFindings
		retry.ResetCooldowns()
	})
	t.Setenv(providers.EnvSessionProfile, "")
	t.Setenv(route.OverlayVar, "")
	return dump
}

// armFreshRun readies another ask on a shared arm fixture: new dump dir, no harness state (402/429 marks, records).
func armFreshRun(t *testing.T, session string) string {
	t.Helper()
	if err := os.RemoveAll(paths.StateDir()); err != nil { // test-owned: the fixture's config dir is a t.TempDir
		t.Fatal(err)
	}
	retry.ResetCooldowns()
	dump := t.TempDir()
	if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "arm-dump-path"), []byte(dump+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(providers.EnvSessionProfile, session)
	t.Setenv(route.OverlayVar, "")
	return dump
}

// launchedOn is the workspace of each codex launch in the dump dir, in launch order.
func launchedOn(t *testing.T, dump string) []string {
	t.Helper()
	_, envs := armDumps(t, dump)
	var out []string
	for _, e := range envs {
		all := strings.Join(e, "\n")
		switch {
		case strings.Contains(all, "/p/dev/"):
			out = append(out, "dev")
		case strings.Contains(all, "/p/qa/"):
			out = append(out, "qa")
		default:
			out = append(out, "?")
		}
	}
	return out
}

func askAuto(t *testing.T, profile, fallback string) (int, map[string]any, string) {
	t.Helper()
	ov := `{"provider":"databricks","profile":"` + profile + `","fallback":"` + fallback + `"}`
	code, out, stderr := runCLI(t, "ask", "--agent", "codex", "--overlay", ov, "--format", "json", "go")
	return code, decodeEnvelope(t, out), stderr
}

// A 429 or 401 on the auto pick moves codex to the next workspace and cools the old one; 429 streams, fallback all.
func TestAutoRateLimitMovesToNextWorkspace(t *testing.T) {
	if testing.Short() {
		t.Skip("pre-ship tier: fake vendor spawns")
	}
	for _, tc := range []struct {
		name, note, format, fallback string
		limited, denied              []string
	}{
		{"429", "rate limited, trying qa", "stream-json", route.FallbackAll, []string{"dev"}, nil},
		{"401", "auth rejected, trying qa", "json", route.FallbackNone, nil, []string{"dev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dump := armRateFixture(t, tc.limited, nil, tc.denied...)
			ov := `{"provider":"databricks","profile":"auto","fallback":"` + tc.fallback + `"}`
			code, out, stderr := runCLI(t, "ask", "--agent", "codex", "--overlay", ov, "--format", tc.format, "go")
			env := movedEnvelope(t, tc.format, out, stderr)
			if code != 0 || env.Status != wire.StatusOK || env.Agent != "codex" || !strings.Contains(stderr, tc.note) {
				t.Fatalf("exit %d status %v agent %v, want an ok codex answer noting %q\n%s", code, env.Status, env.Agent, tc.note, stderr)
			}
			if got := launchedOn(t, dump); got[0] != "dev" || got[len(got)-1] != "qa" {
				t.Errorf("launches on %v, want dev first and qa last", got)
			}
			checkMovedReport(t, env)
			checkDevCooling(t, tc.name)
			if tc.fallback == route.FallbackAll {
				checkNoAgentFallback(t, env, dump)
			}
		})
	}
}

// checkNoAgentFallback asserts codex answered on qa with no fallback_from and no other agent launched.
func checkNoAgentFallback(t *testing.T, env wire.Envelope, dump string) {
	t.Helper()
	if env.Fallback != nil {
		t.Errorf("fallback_from %q, want null: codex answering on qa with no fallback", *env.Fallback)
	}
	bins, _ := armDumps(t, dump)
	for _, b := range bins {
		if b != "codex" {
			t.Errorf("launches %v, want only codex before any agent fallback", bins)
		}
	}
}

// checkDevCooling asserts the move held dev out of the next pick.
func checkDevCooling(t *testing.T, move string) {
	t.Helper()
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	if until := router.LoadState().CoolingUntil(router.AccountOf(reg.Providers["dev"])); !until.After(time.Now()) {
		t.Errorf("dev cooling until %v, want a hold after the %s move", until, move)
	}
}

// movedEnvelope is the one json envelope, or the envelope of the stream's ONE result event, an ok one.
func movedEnvelope(t *testing.T, format, out, stderr string) wire.Envelope {
	t.Helper()
	if format == "json" {
		var env wire.Envelope
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
			t.Fatalf("stdout is not one JSON envelope: %v\n%s", err, out)
		}
		return env
	}
	var results []wire.Event
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		var ev wire.Event
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == wire.EventResult {
			results = append(results, ev)
		}
	}
	if len(results) != 1 || results[0].Status != wire.StatusOK || results[0].Envelope == nil {
		t.Fatalf("result events %+v, want one ok result, never a failed attempt's\n%s\n%s", results, out, stderr)
	}
	return *results[0].Envelope
}

// checkMovedReport asserts the envelope lists the hops dev then qa and names the move in ran_on.
func checkMovedReport(t *testing.T, env wire.Envelope) {
	t.Helper()
	var hops []string
	for _, h := range env.Hops {
		hops = append(hops, h.Profile)
	}
	if got := strings.Join(hops, ","); !strings.HasPrefix(got, "dev") || !strings.HasSuffix(got, "qa") {
		t.Errorf("hops %q, want every workspace tried in order: dev then qa", got)
	}
	if !strings.Contains(env.RanOn, "tried dev → qa") {
		t.Errorf("ran_on %q, want it to name dev → qa", env.RanOn)
	}
}

// Every workspace limited: --fallback none still fails, naming each workspace tried and keeping the rate_limit kind.
func TestAutoRateLimitEveryWorkspaceFails(t *testing.T) {
	if testing.Short() {
		t.Skip("pre-ship tier: fake vendor spawns")
	}
	dump := armRateFixture(t, []string{"dev", "qa"}, nil)
	code, env, stderr := askAuto(t, "auto", "none")
	msg, _ := env["error"].(map[string]any)["message"].(string)
	kind, _ := env["error"].(map[string]any)["kind"].(string)
	if code == 0 || kind != "rate_limit" || !strings.Contains(msg, "tried dev, qa") {
		t.Fatalf("exit %d kind %q message %q, want a rate_limit failure naming dev, qa\n%s", code, kind, msg, stderr)
	}
	if got := strings.Join(launchedOn(t, dump), ","); !strings.Contains(got, "dev") || !strings.Contains(got, "qa") {
		t.Errorf("launches %q, want both workspaces asked", got)
	}
}

// A typed --profile that answers 401 never moves: the auth failure is the result.
func TestExplicitProfileAuthRejectionStays(t *testing.T) {
	dump := armRateFixture(t, nil, nil, "dev")
	code, env, _ := askAuto(t, "dev", "none")
	if code == 0 || env["error"] == nil {
		t.Fatalf("exit %d, want the auth rejection to fail the ask", code)
	}
	if e, _ := env["error"].(map[string]any); e["kind"] != "auth" {
		t.Errorf("error %v, want kind auth", env["error"])
	}
	for _, w := range launchedOn(t, dump) {
		if w != "dev" {
			t.Errorf("launches %v, want only dev", launchedOn(t, dump))
		}
	}
}

// A failure that is not a rate limit stays on its workspace: only the fallback policy applies.
func TestAutoNonRateLimitFailureDoesNotMove(t *testing.T) {
	dump := armRateFixture(t, nil, []string{"dev"})
	if code, _, _ := askAuto(t, "auto", "none"); code == 0 {
		t.Fatal("a 402 on the picked workspace answered, want the failure")
	}
	for _, w := range launchedOn(t, dump) {
		if w != "dev" {
			t.Errorf("launches %v, want only dev: a 402 is not a rate limit", launchedOn(t, dump))
		}
	}
}

// A --job child on an auto pick retries like a foreground ask; --session, --live and --host never move.
func TestArmRunServesJobAndKeepsExclusions(t *testing.T) {
	run := func(mut func(*askRun)) *armRetry {
		r := &askRun{f: &askFlags{}, auto: "dev", jobRec: &agent.Record{Request: agent.RunOptions{AutoArm: true}}}
		mut(r)
		return r.armRun()
	}
	if a := run(func(*askRun) {}); a == nil || !a.job {
		t.Fatalf("armRun = %+v, want a job retry", a)
	}
	for name, mut := range map[string]func(*askRun){
		"session": func(r *askRun) { r.f.session = "s" }, "live": func(r *askRun) { r.f.live = true },
		"host": func(r *askRun) { r.conf.host = "h" }, "not auto": func(r *askRun) { r.auto = "" },
	} {
		if a := run(mut); a != nil {
			t.Errorf("%s: armRun = %+v, want nil", name, a)
		}
	}
}

// A 402 uses the requested fallback chain once, without replaying the lead or moving workspaces.
func TestAutoProbeFailureAppliesFallbackPolicyOnSameWorkspace(t *testing.T) {
	dump := armRateFixture(t, nil, []string{"dev"})
	askAuto(t, "auto", "all")
	bins, _ := armDumps(t, dump)
	codex := 0
	for _, b := range bins {
		if b == "codex" {
			codex++
		}
	}
	if codex != 2 {
		t.Errorf("launches %v, want the two codex dispatches in the requested fallback chain", bins)
	}
	for _, w := range launchedOn(t, dump) {
		if w == "qa" {
			t.Errorf("launches %v: a 402 moved to qa", launchedOn(t, dump))
		}
	}
}

// A --job run that moves workspaces keeps ONE record; one whose answer cannot be written records an error and exits so.
func TestJobRetryKeepsOneRecord(t *testing.T) {
	armRateFixture(t, []string{"dev"}, nil)
	for _, tc := range []struct {
		name  string
		out   interface{ Write([]byte) (int, error) }
		check func(*testing.T, agent.Record, int)
	}{
		{"KeepsOneRecord", &strings.Builder{}, checkOneOkRecord},
		{"JobRetryAnswerWriteFailureExitsWithRecord", &failFirstWrite{}, checkWriteFailureRecord},
	} {
		t.Run(tc.name, func(t *testing.T) {
			armFreshRun(t, "") // the first row's 429 cools dev and leaves its record
			cl := NewClient()
			a := &armRetry{agentName: "codex", format: helptext.Text, out: tc.out, job: true, tried: []string{"dev"}}
			req := agent.RunOptions{Agent: "codex", Prompt: "go", Fallback: route.FallbackNone, AutoArm: true}
			p, err := a.prepare(t.Context(), cl, req, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Record.Save(); err != nil {
				t.Fatal(err)
			}
			code := a.run(t.Context(), cl, p, req)
			rec, err := agent.LoadRecord(p.Record.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, rec, code)
		})
	}
}

// checkOneOkRecord: the published id ends ok with every attempt as a hop, and it is the only record.
func checkOneOkRecord(t *testing.T, rec agent.Record, code int) {
	t.Helper()
	if code != 0 {
		t.Fatalf("run exit %d, want 0", code)
	}
	env := rec.ResultEnvelope(&strings.Builder{})
	var hops []string
	for _, h := range env.Hops {
		hops = append(hops, h.Profile)
	}
	if rec.Status != "ok" || env.Status != wire.StatusOK || strings.Join(hops, ",") != "dev,qa" {
		t.Errorf("published record %s status %q, result %q, hops %v; want ok, ok, dev,qa", rec.ID, rec.Status, env.Status, hops)
	}
	if n := len(agent.RecentRecords(agent.AllRecords)); n != 1 {
		t.Errorf("%d dispatch records, want the one published id", n)
	}
}

// failFirstWrite fails its first write, as a closed job pipe would, then accepts the rest.
type failFirstWrite struct{ failed bool }

func (w *failFirstWrite) Write(b []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("pipe closed")
	}
	return len(b), nil
}

// checkWriteFailureRecord: a job whose answer cannot be written is recorded as an error, so it exits non-zero too.
func checkWriteFailureRecord(t *testing.T, rec agent.Record, code int) {
	t.Helper()
	if rec.Status != "error" || code == 0 {
		t.Errorf("record status %q, exit %d; want error and a non-zero exit", rec.Status, code)
	}
}

// Two attempts on different workspaces both reach Prepare before either finishes, each on its own run values.
func TestArmAttemptsOnDifferentWorkspacesRunTogether(t *testing.T) {
	retryUnitFixture(t) // Prepare is stubbed: no vendor launches, so the dev/qa registry alone
	entered, release := make(chan string, 2), make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open) // a failed run must not leave an attempt parked
	old := armPrepare
	armPrepare = func(_ *agent.Client, _ context.Context, req agent.RunOptions, _ *agent.Record) (*agent.Prepared, error) {
		entered <- req.Values[providers.EnvSessionProfile]
		<-release
		return nil, errors.New("stub: not prepared")
	}
	t.Cleanup(func() { armPrepare = old })
	var wg sync.WaitGroup
	for _, arm := range []string{"dev", "qa"} {
		wg.Go(func() {
			_, _ = (&armRetry{tried: []string{arm}}).prepare(t.Context(), NewClient(), agent.RunOptions{}, nil)
		})
	}
	var got []string
	for range 2 {
		select {
		case arm := <-entered:
			got = append(got, arm)
		case <-time.After(5 * time.Second): // reached only when an attempt is held back by the other
			t.Fatalf("attempts entered %v, want both workspaces in Prepare before either finishes", got)
		}
	}
	open()
	wg.Wait()
	if slices.Sort(got); !slices.Equal(got, []string{"dev", "qa"}) {
		t.Errorf("attempts ran on %v, want dev and qa each on its own", got)
	}
}

// retryStub keeps retry regressions off vendor binaries and the network.
type retryStub struct {
	name string
	run  func(agent.RunOptions, wire.Sink) (wire.Result, error)
}

func (s retryStub) Name() string     { return s.name }
func (s retryStub) Caps() agent.Caps { return agent.Caps{} }
func (s retryStub) Available() error { return nil }
func (s retryStub) Run(_ context.Context, req agent.RunOptions, sink wire.Sink) (wire.Result, error) {
	return s.run(req, sink)
}

func retryUnitFixture(t *testing.T) {
	t.Helper()
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"none"}},`+
		`"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"none"}}}}}`)
	t.Setenv(route.OverlayVar, "")
	t.Setenv(providers.EnvSessionProfile, "")
	oldFind, oldLive, oldCool := armFindings, armLive, armCooling
	armFindings = noCredential(nil)
	armLive = func([]*providers.Provider) map[string]int { return nil }
	armCooling = func(*providers.Provider, time.Time) bool { return false }
	t.Cleanup(func() { armFindings, armLive, armCooling = oldFind, oldLive, oldCool })
}

func retryUnit(t *testing.T, run func(*testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		retryUnitFixture(t)
		run(t)
	})
}

// Workspace-retry units over one retryUnitFixture; each step starts from noCredential and no harness state.
func TestArmRetryKeepsTypedModel(t *testing.T) {
	retryUnitFixture(t)
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"ArmProbePreservesRequestedFallbackAfterProgress", checkProbeKeepsFallback},
		{"ArmProbeYieldsOnlyRetryableWorkspaceFailures", checkProbeYields},
		{"KeepsTypedModel", func(t *testing.T) { synctest.Test(t, checkRetryKeepsTypedModel) }},
		{"CheckArmClampsFallbackForTypedModel", func(t *testing.T) { synctest.Test(t, checkArmClampsFallback) }},
	} {
		t.Run(step.name, func(t *testing.T) {
			armFreshRun(t, "") // a typed move cools dev, which a later checkArm would read
			armFindings = noCredential(nil)
			step.run(t)
		})
	}
}

// checkProbeKeepsFallback: a progressed probe keeps the requested chain and reconciles through its successor.
func checkProbeKeepsFallback(t *testing.T) {
	if !armsLeft("lead-stub", "", false, []string{"dev"}) {
		t.Fatal("fixture has no spare workspace")
	}
	a := &armRetry{agentName: "lead-stub", tried: []string{"dev"}}
	req := a.probe(agent.RunOptions{Prompt: "task", Fallback: "all", Tools: true})
	lead := &armFallbackStub{name: "lead-stub", err: &retry.Error{
		Kind: retry.KindRateLimit, Progressed: true, Err: errors.New("429")}}
	next := &armFallbackStub{name: "fallback-stub"}
	chain := agent.Chain{Want: lead.name, Dispatches: []agent.Dispatch{{Agent: lead}}}
	if req.Fallback == "all" {
		chain.Dispatches = append(chain.Dispatches, agent.Dispatch{Agent: next})
	}
	p := &agent.Prepared{Opts: req, Chain: chain}
	res, err := new(agent.Client).Exec(t.Context(), p, wire.Discard, agent.RunRecordedOpts{Hold: true})
	if err != nil || len(lead.seen) != 1 || len(next.seen) != 1 {
		t.Fatalf("answer=%q error=%v lead calls=%d fallback calls=%d policy=%q",
			res.Answer, err, len(lead.seen), len(next.seen), req.Fallback)
	}
	if !strings.Contains(next.seen[0].Prompt, "reconcile") || !strings.Contains(next.seen[0].Prompt, "partial") {
		t.Fatalf("fallback prompt lacks reconciliation: %q", next.seen[0].Prompt)
	}
	if _, again := a.next(t.Context(), res, err, req); again {
		t.Fatal("successful reconciliation replayed the task on another workspace")
	}
}

type armFallbackStub struct {
	name string
	err  error
	seen []agent.RunOptions
}

func (s *armFallbackStub) Name() string     { return s.name }
func (s *armFallbackStub) Caps() agent.Caps { return agent.Caps{} }
func (s *armFallbackStub) Available() error { return nil }
func (s *armFallbackStub) Run(_ context.Context, req agent.RunOptions, _ wire.Sink) (wire.Result, error) {
	s.seen = append(s.seen, req)
	return wire.Result{Answer: "partial"}, s.err
}

// checkProbeYields: only a pre-progress 429 or auth failure with a workspace left yields to the workspace retry.
func checkProbeYields(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       retry.Kind
		progressed bool
		answer     string
		tried      []string
		want       bool
	}{
		{"pre-progress 429", retry.KindRateLimit, false, "", []string{"dev"}, true},
		{"tool progress", retry.KindRateLimit, true, "", []string{"dev"}, false},
		{"text progress", retry.KindRateLimit, false, "partial", []string{"dev"}, false},
		{"pre-progress auth", retry.KindAuth, false, "", []string{"dev"}, true},
		{"auth after tools", retry.KindAuth, true, "", []string{"dev"}, false},
		{"quota", retry.KindQuota, false, "", []string{"dev"}, false},
		{"last workspace", retry.KindRateLimit, false, "", []string{"dev", "qa"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &armRetry{agentName: "codex", tried: tc.tried}
			req := a.probe(agent.RunOptions{Fallback: "all"})
			err := &retry.Error{Kind: tc.kind, Progressed: tc.progressed, Err: errors.New("stub")}
			if got := req.YieldFallback(wire.Result{Answer: tc.answer}, err); got != tc.want {
				t.Fatalf("yield=%v, want %v", got, tc.want)
			}
		})
	}
}

// checkRetryKeepsTypedModel: a 429 on a typed model's workspace never moves to one lacking it; a serving one takes it.
func checkRetryKeepsTypedModel(t *testing.T) {
	armFindings = servesOnly("dev")
	typed := &armRetry{agentName: "codex", model: "kimi-k3-1-pro", strict: true, tried: []string{"dev"}}
	if armsLeft(typed.agentName, typed.model, typed.strict, typed.tried) {
		t.Error("armsLeft = true: qa does not serve the typed model")
	}
	if typed.move(0) || len(typed.tried) != 1 {
		t.Errorf("move landed on %v: the retry swapped the typed model's workspace", typed.tried)
	}
	armFindings = servesOnly("dev", "qa")
	typed = &armRetry{agentName: "codex", model: "kimi-k3-1-pro", strict: true, tried: []string{"dev"}}
	if !typed.move(0) || typed.current() != "qa" {
		t.Errorf("tried = %v, want a move to qa, which serves the model", typed.tried)
	}
}

// checkArmClampsFallback: an env fallback default never rides a typed model onto the picked workspace; an alias does.
func checkArmClampsFallback(t *testing.T) {
	armFindings = servesOnly("dev", "qa")
	t.Setenv(router.EnvFallback, route.FallbackAll)
	for model, want := range map[string]string{"kimi-k3-1-pro": route.FallbackNone, "opus": route.FallbackAll} {
		fs, f := askFlagSet()
		if err := fs.Parse([]string{"--provider", "databricks", "--model", model}); err != nil {
			t.Fatal(err)
		}
		mode, _ := router.FallbackSetting(t.Context(), "")
		r := (&askRun{ctx: t.Context(), ag: "codex"}).takeFlags(fs, f)
		r.conf.fallback = router.ParseFallback(mode)
		if code, failed := r.checkArm(); failed {
			t.Fatalf("%s: checkArm exit %d", model, code)
		}
		if r.conf.fallback != want {
			t.Errorf("%s: fallback = %q, want %q", model, r.conf.fallback, want)
		}
	}
}

// An auto pick keeps the runner on the picked workspace, not a sibling or another provider.
func TestAutoPickedDatabricksPiFirst(t *testing.T) {
	armChildEnvFixture(t)
	agenttest.LinkFake(t, "pi", "exit 0")
	oldFind := armFindings
	armFindings = noCredential(nil)
	t.Cleanup(func() { armFindings = oldFind })
	for _, tc := range []struct {
		name, mode, ownModel string
		args                 []string
		wantPi               bool
	}{
		{"default", "", "databricks-claude-sonnet-5-5", nil, true},
		{"internal typed model clamp", "all", "databricks-claude-sonnet-5-5", []string{"--model", "claude-sonnet-5-5"}, true},
		{"typed none", "", "databricks-claude-sonnet-5-5", []string{"--fallback", "none"}, true},
		{"env none", "none", "databricks-claude-sonnet-5-5", nil, true},
		{"typed profile", "", "databricks-claude-sonnet-5-5", []string{"--profile", "dev"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(router.EnvFallback, tc.mode)
			routeFlags := []string{"--overlay", `{"provider":"databricks","profile":"auto"}`}
			if slices.Contains(tc.args, "--profile") {
				routeFlags = []string{"--provider", "databricks"}
			}
			args := append(append(routeFlags, "--dry-run", "--format", "json"), tc.args...)
			code, out, stderr := runCLI(t, append([]string{"ask"}, append(args, "reply ok")...)...)
			var doc dryDoc
			if err := json.Unmarshal([]byte(out), &doc); code != 0 || err != nil {
				t.Fatalf("exit %d, decode %v: %s\n%s", code, err, out, stderr)
			}
			want := []string{"claude (databricks·dev, " + tc.ownModel + ")"}
			if tc.wantPi {
				want = append([]string{"claude (databricks·dev, databricks-claude-sonnet-5-5)"}, want...)
			}
			if !slices.Equal(doc.Hops, want) {
				t.Fatalf("hops = %v, want %v", doc.Hops, want)
			}
		})
	}
	t.Run("AutoPickedDatabricksRetryPiFirst", func(t *testing.T) {
		armFreshRun(t, "qa") // the rows' dry runs may stamp picks: start the retry from fresh state
		armFindings = oldFind
		checkRetryPiFirst(t)
	})
}

// checkRetryPiFirst: a retry retains Pi-first provenance when it replays the picked workspace, not a new route.
func checkRetryPiFirst(t *testing.T) {
	t.Helper()
	t.Setenv(router.EnvFallback, "")
	rec := agent.NewRecord("claude", agent.RunOptions{Model: "claude-sonnet-5-5", Fallback: route.FallbackNone,
		FallbackDefaulted: true, AutoArm: true, Prompt: "reply ok"}, time.Now())
	rec.Route = route.Route{Provider: "databricks", Profile: "dev"}
	rec.FallbackPolicy = route.FallbackNone
	rec.Status = "ok"
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := runCLI(t, "ask", "--retry", rec.ID, "--dry-run", "--format", "json")
	var doc dryDoc
	if err := json.Unmarshal([]byte(out), &doc); code != 0 || err != nil {
		t.Fatalf("exit %d, decode %v: %s\n%s", code, err, out, stderr)
	}
	want := []string{"claude (databricks·dev, databricks-claude-sonnet-5-5)", "claude (databricks·dev, databricks-claude-sonnet-5-5)"}
	if !slices.Equal(doc.Hops, want) {
		t.Fatalf("hops = %v, want %v", doc.Hops, want)
	}
}

// A dev request that answered on qa retries on qa, recorded --profile and lead included; a typed --profile wins.
func TestRetryFollowsAnsweringRoute(t *testing.T) {
	armFixture(t, true) // one fixture: dry runs launch no vendor
	for i, tc := range []struct {
		name string
		opts agent.RunOptions
		args []string
		want string
	}{
		{"profile and lead", agent.RunOptions{Provider: "dev", Lead: "dev"}, nil, "databricks·qa"},
		{"profile with its route", agent.RunOptions{Provider: "dev", Route: route.Route{Provider: "databricks", Profile: "dev"}}, nil, "databricks·qa"},
		{"typed profile", agent.RunOptions{Provider: "dev", Lead: "dev"}, []string{"--profile", "dev"}, "databricks·dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(route.OverlayVar, "")
			t.Setenv(providers.EnvSessionProfile, "qa")
			o := tc.opts
			o.Model, o.Fallback, o.Prompt = "claude-sonnet-5-5", route.FallbackNone, "reply ok"
			rec := agent.NewRecord("claude", o, time.Now().Add(time.Duration(i)*time.Millisecond)) // distinct record ids
			rec.RanRoute = route.Route{Provider: "databricks", Profile: "qa"}
			rec.FallbackPolicy, rec.Status = route.FallbackNone, "error"
			if err := rec.Save(); err != nil {
				t.Fatal(err)
			}
			argv := append([]string{"ask", "--retry", rec.ID, "--dry-run", "--format", "json"}, tc.args...)
			code, out, stderr := runCLI(t, argv...)
			var doc dryDoc
			if err := json.Unmarshal([]byte(out), &doc); code != 0 || err != nil {
				t.Fatalf("exit %d, decode %v: %s\n%s", code, err, out, stderr)
			}
			if len(doc.Hops) != 1 || !strings.Contains(doc.Hops[0], tc.want) {
				t.Fatalf("hops = %v, want one hop on %s", doc.Hops, tc.want)
			}
		})
	}
}

func TestArmRetryValuesKeepsOverlayPolicy(t *testing.T) {
	cliEnv(t)
	ctx := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: `{"provider":"databricks","profile":"dev","fallback":"all","runner":"cli"}`})
	depth := 2
	claim := &agent.Record{Overlay: &agent.StoredOverlay{Model: "claude-sonnet-5-5", MaxDepth: &depth}}
	values, err := armRetryValues(ctx, nil, "qa", claim)
	if err != nil {
		t.Fatal(err)
	}
	var ov agentconfig.Overlay
	if err := json.Unmarshal([]byte(values[route.OverlayVar]), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Profile != "qa" || ov.Fallback != "all" || ov.Runner != "cli" {
		t.Fatalf("workspace retry erased routing provenance: %+v", ov)
	}
	if ov.Model != "claude-sonnet-5-5" || ov.MaxDepth == nil || *ov.MaxDepth != 2 {
		t.Fatalf("workspace retry dropped the stored model or limit: %+v", ov)
	}
}

// A claimed record whose stored overlay was refused stops the workspace retry, naming the field.
func TestArmRetryValuesRefusesStoredOverlay(t *testing.T) {
	cliEnv(t)
	claim := &agent.Record{Overlay: &agent.StoredOverlay{Refused: "overlay model: not a registry name or typed limit"}}
	if _, err := armRetryValues(t.Context(), nil, "qa", claim); err == nil || !strings.Contains(err.Error(), "model") {
		t.Fatalf("err = %v, want a refusal naming model", err)
	}
}
