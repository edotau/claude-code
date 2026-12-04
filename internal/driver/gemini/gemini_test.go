package gemini

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/agenttest"
	"github.com/edotau/claude-code/internal/platform/hosttest"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestMain(m *testing.M) { os.Exit(hosttest.Main(m)) }

// A tools run skips agy's permission prompts; agy's account-gated "--mode auto" is never passed.
func TestAgyArgvToolsPermissions(t *testing.T) {
	for _, tools := range []bool{false, true} {
		argv := agyArgv(agyRequest{Model: "m", Tools: tools})
		if slices.Contains(argv, "--mode") || slices.Contains(argv, "--dangerously-skip-permissions") != tools {
			t.Errorf("tools=%v argv = %q, want no --mode and the permission skip only with tools", tools, argv)
		}
	}
}

// AgyRequest.SessionID rides as "--conversation <id>"
func TestAgyArgvConversation(t *testing.T) {
	cases := []struct{ name, session string }{{"unset", ""}, {"set", "conv-123"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			argv := agyArgv(agyRequest{Model: "m", SessionID: c.session})
			idx := slices.Index(argv, "--conversation")
			if has := idx >= 0; has != (c.session != "") {
				t.Fatalf("argv = %q, --conversation present = %v, want %v", argv, has, c.session != "")
			}
			if c.session != "" && argv[idx+1] != c.session {
				t.Errorf("argv = %q, --conversation value = %q, want %q", argv, argv[idx+1], c.session)
			}
		})
	}
}

// agyFixture is a hermetic vault and HOME with agy's Google login marker; rec, when set, is the stored gemini record.
func agyFixture(t *testing.T, rec *vault.AgentRecord) {
	t.Helper()
	vaulttest.Use(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_PROFILE", "")
	t.Setenv("HARNESS_PROVIDER", "")
	t.Cleanup(agent.StubRouter("http://127.0.0.1:9999"))
	marker := AgyLoginMarker(home)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec != nil {
		if err := vault.SetAgentRecord("gemini", *rec); err != nil {
			t.Fatal(err)
		}
	}
}

// agyWant expands PACKDIR and ROOTS (the harness checkout and workDir's repo, writable from any workspace).
func agyWant(in []string, workDir string) []string {
	var out []string
	for _, a := range in {
		switch a {
		case "PACKDIR":
			out = append(out, paths.PackDir())
		case "ROOTS":
			for _, d := range agent.WritableRoots(workDir) {
				out = append(out, "--add-dir", d)
			}
		default:
			out = append(out, a)
		}
	}
	return out
}

// Effort rides just before -p=; a flag beats the record; a suffixed model's effort is emulated.
func TestAgyArgvSettings(t *testing.T) {
	stream := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	high := &vault.AgentRecord{Effort: "high"}
	for _, c := range []struct {
		name         string
		rec          *vault.AgentRecord
		req          agent.RunOptions
		want         []string
		wantEmulated []string
	}{
		{"no record", nil, agent.RunOptions{}, slices.Concat([]string{"--model", agyDefaultModel}, stream, []string{"-p="}), nil},
		{"record effort", high, agent.RunOptions{Model: "gemini-3.8-flash"},
			slices.Concat([]string{"--model", "gemini-3.8-flash-high"}, stream, []string{"-p="}), nil},
		{"flag over record", high, agent.RunOptions{Model: "gemini-3.8-flash", Effort: "low"},
			slices.Concat([]string{"--model", "gemini-3.8-flash-low"}, stream, []string{"-p="}), nil},
		{"suffixed model", high, agent.RunOptions{Model: "gemini-4-hydrogen-high"}, slices.Concat([]string{"--model", "gemini-4-hydrogen-high"}, stream, []string{"-p="}),
			[]string{"effort high: model gemini-4-hydrogen-high carries its own"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			agyFixture(t, c.rec)
			c.want = agyWant(c.want, c.req.WorkDir)
			c.req.Prompt = "hi"
			p, err := agent.PrepareCLI(context.Background(), "gemini", c.req)
			if err != nil {
				t.Fatal(err)
			}
			if got := agyArgv(newAgyRequest(p, c.req)); !slices.Equal(got, c.want) {
				t.Errorf("argv = %q\nwant   %q", got, c.want)
			}
			if !slices.Equal(p.Emulated, c.wantEmulated) {
				t.Errorf("emulated = %q, want %q", p.Emulated, c.wantEmulated)
			}
		})
	}
}

// A stored effort outside gemini's list refuses the dispatch instead of being dropped.
func TestAgyUnknownRecordEffortIsRefused(t *testing.T) {
	agyFixture(t, &vault.AgentRecord{Effort: "bogus"})
	if _, err := agent.PrepareCLI(context.Background(), "gemini", agent.RunOptions{Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), `"bogus"`) {
		t.Fatalf("err = %v, want the unknown effort refused", err)
	}
}

func TestAgyArgvDebugFile(t *testing.T) {
	if slices.Contains(agyArgv(agyRequest{Model: "m"}), "--log-file") {
		t.Fatal("--log-file without DebugFile")
	}
	argv := agyArgv(agyRequest{Model: "m", DebugFile: "/tmp/l"})
	if i := slices.Index(argv, "--log-file"); i < 0 || argv[i+1] != "/tmp/l" {
		t.Fatalf("argv = %v", argv)
	}
}

func argValue(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

// Fails without headlessAgy: the headless argv has no --print-timeout and no dispatch-derived --log-file.
func TestHeadlessAgyPrintTimeoutAndLog(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	r := headlessAgy(ctx, "id1", agyRequest{Model: "m"})
	argv := agyArgv(r)
	if got := argValue(argv, "--print-timeout"); got != "85s" && got != "84s" {
		t.Errorf("--print-timeout = %q, want 100s minus the margin", got)
	}
	if got := argValue(argv, "--log-file"); got != agent.AgyLogPath("id1") {
		t.Errorf("--log-file = %q, want %q", got, agent.AgyLogPath("id1"))
	}
	if got := argValue(agyArgv(headlessAgy(context.Background(), "", agyRequest{Model: "m"})), "--print-timeout"); got != "720s" {
		t.Errorf("no deadline: --print-timeout = %q, want the 720s ceiling", got)
	}
	short, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if got := argValue(agyArgv(headlessAgy(short, "", agyRequest{Model: "m"})), "--print-timeout"); got != "10s" {
		t.Errorf("short deadline: --print-timeout = %q, want the 10s floor", got)
	}
	if got := argValue(agyArgv(headlessAgy(ctx, "id1", agyRequest{Model: "m", DebugFile: "/x"})), "--log-file"); got != "/x" {
		t.Errorf("--debug-file must win, got %q", got)
	}
	argv = agyArgv(agyRequest{Model: "m"}) // live sessions build the argv without headlessAgy
	if slices.Contains(argv, "--print-timeout") || slices.Contains(argv, "--log-file") {
		t.Errorf("interactive argv = %v", argv)
	}
}

func agyPartialErr() error {
	return &retry.Error{Kind: retry.KindFatal, Agent: "gemini", Progressed: true, Err: errors.New("agy: partial result: empty answer")}
}

// Fails without agyPrintTimeoutErr: the partial result stays a quality failure with no cutoff.
func TestAgyPrintTimeoutIsDeadlineCutoff(t *testing.T) {
	limit := 10 * time.Second
	logAt := func(body string) string {
		p := filepath.Join(t.TempDir(), "agy.log")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	missing := filepath.Join(t.TempDir(), "none.log")
	stderr := `AGY_ERROR: {"status":"DEADLINE_EXCEEDED","reason":"print_timeout"}`
	timeoutLine := "W1120 06:24:13.206247 1 poll.go:182] Print mode: print timeout after 10s with turn in progress\n"
	const timeoutMsg, partialMsg = "gemini: failed: agy: print timeout after 10s", "gemini: failed: agy: partial result: empty answer"
	for _, c := range []struct {
		name, stderr, log, want string
		took                    time.Duration
	}{
		{"stderr reason", stderr, missing, timeoutMsg, time.Second},
		{"log line", "", logAt(timeoutLine), timeoutMsg, time.Second},
		{"log missing, elapsed past limit", "", missing, timeoutMsg, 14 * time.Second},
		{"log missing, elapsed under limit", "", missing, partialMsg, 3 * time.Second},
		{"log readable without line, elapsed past limit", "", logAt("I1120 ok\n"), partialMsg, 14 * time.Second},
	} {
		got := agyPrintTimeoutErr(agyPartialErr(), agyRequest{PrintTimeout: limit, DebugFile: c.log}, c.stderr, c.took, false)
		if got.Error() != c.want || (c.want == timeoutMsg) != (agent.CutoffOf(got) == agent.CutoffDeadline) {
			t.Errorf("%s: err = %q cutoff %q, want %q", c.name, got, agent.CutoffOf(got), c.want)
		}
	}
	e, ok := errors.AsType[*retry.Error](agyPrintTimeoutErr(agyPartialErr(), agyRequest{PrintTimeout: limit}, stderr, 0, false))
	if !ok || agent.StatusOf(e) != wire.StatusStalled {
		t.Errorf("status = %v, want the cutoff status %q", e, wire.StatusStalled)
	}
}

// A stream that ended with no result event under agy's print timer is the same deadline cutoff.
func TestAgyPrintTimeoutMissingResult(t *testing.T) {
	stderr := `AGY_ERROR: {"status":"DEADLINE_EXCEEDED","reason":"print_timeout"}`
	missingErr := errors.Join(errAgyMissingResult, errors.New("agy diagnostics: "+stderr))
	for _, answered := range []bool{false, true} {
		got := agyPrintTimeoutErr(missingErr, agyRequest{PrintTimeout: 10 * time.Second}, stderr, 0, answered)
		e, ok := errors.AsType[*retry.Error](got)
		if !ok || agent.CutoffOf(got) != agent.CutoffDeadline || e.Progressed != answered {
			t.Errorf("answered=%v: err = %v cutoff %q", answered, got, agent.CutoffOf(got))
		}
	}
}

func TestAgyPrintTimeoutLeavesOtherErrors(t *testing.T) {
	stderr := `"reason":"print_timeout"`
	other := errors.New("agy: not signed in")
	if got := agyPrintTimeoutErr(other, agyRequest{PrintTimeout: time.Second}, stderr, time.Minute, false); got != other {
		t.Errorf("an unrelated error was rewritten: %v", got)
	}
	if got := agyPrintTimeoutErr(nil, agyRequest{PrintTimeout: time.Second}, stderr, time.Minute, false); got != nil {
		t.Errorf("nil became %v", got)
	}
}

// Deltas already parsed survive a later typed-decode failure.
func TestParseAgyStreamDecodeErrorKeepsText(t *testing.T) {
	stream := `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"hi"}}
{"event":123}`
	res, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
	if err == nil || res.Answer != "hi" {
		t.Fatalf("res = %+v, err = %v; want the decode error with the text kept", res, err)
	}
}

type agySinkRec struct{ types []string }

func (s *agySinkRec) Emit(ev wire.Event) error { s.types = append(s.types, ev.Type); return nil }

// A tool step marks progress (never a tool_use) before a later decode failure; planning steps do not.
func TestParseAgyToolStepMarksProgress(t *testing.T) {
	run := func(stepType string) []string {
		stream := `{"event":"step_update","step_update":{"step_type":"` + stepType + `","state":"ACTIVE"}}
{"event":"step_update","step_update":{"step_type":"` + stepType + `","state":"ACTIVE"}}
{"event":"step_update","step_update":{"step_type":"` + stepType + `","state":"DONE"}}
{"event":123}`
		sink := &agySinkRec{}
		var normalized strings.Builder
		out := wire.Multi(sink, wire.NewJSONLSink(&normalized, "fixture"))
		if _, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), out, false, nil); err == nil {
			t.Fatal("want the decode error")
		}
		if stepType == "tool" && (!strings.Contains(normalized.String(), `"agent":"gemini"`) ||
			!strings.Contains(normalized.String(), `"tool":{`)) {
			t.Fatal("tool progress lacks the Gemini tool marker")
		}
		if slices.Contains(sink.types, wire.EventToolUse) {
			t.Errorf("%s step: placeholder tool_use reached the sink: %v", stepType, sink.types)
		}
		return slices.DeleteFunc(sink.types, func(ty string) bool { return ty != wire.EventProgress })
	}
	if got := run("tool"); len(got) != 1 {
		t.Errorf("tool step: %d progress marks, want 1", len(got))
	}
	if got := run("planner"); len(got) != 0 {
		t.Errorf("planning step: %d progress marks, want 0", len(got))
	}
}

func TestAgyToolProgressIsPastFirstOutput(t *testing.T) {
	const stream = `{"event":"step_update","step_update":{"step_type":"tool","state":"ACTIVE"}}
{"event":"step_update","step_update":{"step_type":"tool","state":"DONE"}}`
	idle := agent.NewIdleTimeout("gemini", time.Hour, nil)
	defer idle.Stop()
	sink := &idleSink{Sink: wire.Discard, idle: idle}
	if _, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), sink, false, nil); err == nil {
		t.Fatal("expected missing result")
	}
	idle.Beat("stdout")
	idle.Kill()
	if err := idle.Err(); !errors.Is(err, agent.ErrSilent) || agent.CutoffOf(err) != agent.CutoffIdle {
		t.Fatalf("post-tool silence = %v, want idle cutoff", err)
	}
	control := agent.NewIdleTimeout("gemini", time.Hour, nil)
	defer control.Stop()
	control.Kill()
	if !errors.Is(control.Err(), agent.ErrStalled) {
		t.Fatal("a run without output must remain a first-output stall")
	}
}

// A result carrying only structured_output (no response text) is a success and keeps the structure.
func TestParseAgyStructuredOnlySucceeds(t *testing.T) {
	stream := `{"event":"result","result":{"status":"SUCCESS","structured_output":{"k":1}}}`
	res, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
	if err != nil || string(res.Structured) != `{"k":1}` {
		t.Fatalf("res = %+v, err = %v; want no error and Structured kept", res, err)
	}
}

// A result.response-only answer survives a decode error that follows the result event.
func TestParseAgyResponseSurvivesLaterDecodeError(t *testing.T) {
	stream := `{"event":"result","result":{"status":"SUCCESS","response":"R"}}
{"event":123}`
	res, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
	if err == nil || res.Answer != "R" {
		t.Fatalf("res = %+v, err = %v; want the decode error with Answer R", res, err)
	}
}

// A tool step a pre-tool hook refused ends in ERROR; the answer that follows is a success, not a partial result.
func TestParseAgyRefusedToolStepIsNotPartial(t *testing.T) {
	stream := `{"event":"step_update","step_update":{"step_type":"tool","state":"ACTIVE"}}
{"event":"step_update","step_update":{"step_type":"tool","state":"ERROR"}}
{"event":"result","result":{"status":"SUCCESS","response":"blocked as asked"}}`
	res, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
	if err != nil || res.Answer != "blocked as asked" {
		t.Fatalf("res.Answer = %q, err = %v; want the answer and no partial error", res.Answer, err)
	}
}

// agy embeds effort in login-path model ids (dropping --effort), while Databricks gateway models keep --effort.
func TestAgyArgvEffortSuffixedModelDropsEffort(t *testing.T) {
	cases := []struct {
		model      string
		wantModel  string
		wantEffort bool
	}{
		{"gemini-3.8-flash-high", "gemini-3.8-flash-high", false},
		{"gemini-3.8-flash", "gemini-3.8-flash-medium", false},
		{"databricks-gemini-3-8-flash", "databricks-gemini-3-8-flash", true},
	}
	for _, c := range cases {
		argv := agyArgv(agyRequest{Model: c.model, Effort: "medium"})
		if got := argValue(argv, "--model"); got != c.wantModel {
			t.Errorf("%s: --model = %q, want %q (%v)", c.model, got, c.wantModel, argv)
		}
		if got := slices.Contains(argv, "--effort"); got != c.wantEffort {
			t.Errorf("%s: --effort present = %v, want %v (%v)", c.model, got, c.wantEffort, argv)
		}
	}
}

// A non-Gemini model (and whatever the pin is) must never leave the agy gateway model empty.
func TestAgyGatewayArgNonGeminiNeverEmpty(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	base, arg, err := agyGatewayArg(nil, "claude-opus-4-1")
	if err != nil || base == "" || arg == "" {
		t.Fatalf("agyGatewayArg(non-Gemini) = (%q, %q, %v), want a non-empty Gemini base", base, arg, err)
	}
}

// A turn that errors before any result event must not reset the usage baseline: the next delta stays a delta.
func TestAgyLiveErroredTurnKeepsUsageBaseline(t *testing.T) {
	result := func(in int) string {
		return `{"event":"result","result":{"status":"SUCCESS","response":"r","usage":{"input_tokens":` + strconv.Itoa(in) + `}}}`
	}
	b := &agyLive{}
	parse := func(stream string) (wire.Result, error) {
		return b.Parse(bufio.NewReader(strings.NewReader(stream)), wire.Discard, nil)
	}
	if _, err := parse(result(1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := parse(`{"event":123}`); err == nil {
		t.Fatal("want the decode error on the errored turn")
	}
	res, err := parse(result(1500))
	if err != nil || res.Usage.InputTokens != 500 {
		t.Fatalf("turn 3 InputTokens = %d, err = %v; want the 500 delta", res.Usage.InputTokens, err)
	}
}

func TestGeminiGatewayInteractiveModelMatchesAdvertised(t *testing.T) {
	t.Cleanup(agent.StubRouter("http://127.0.0.1:19876"))
	origMint := agent.MintSession
	agent.MintSession = func(context.Context, []string, int) (string, error) { return "test-session", nil }
	t.Cleanup(func() { agent.MintSession = origMint })
	p := &providers.Provider{Name: t.Name(), Preset: providers.PresetDatabricks, Auth: providers.Auth{Type: "pat"}}
	env, argv, err := geminiGateway(context.Background(), p, "gemini-3.8-flash-high", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "AGY_LLM_GATEWAY_MODELS=databricks-gemini-3-8-flash") {
		t.Fatalf("gateway must advertise the base model: %d", len(env))
	}
	want := []string{"--model", "databricks-gemini-3-8-flash", "--effort", "high"}
	if !slices.Equal(argv, want) {
		t.Fatalf("interactive gateway argv = %v, want %v to match the advertised model", argv, want)
	}
}

// One launch mints one session token and refuses a direct unit.
func TestGeminiGatewayMintsOnceAndRefusesDirect(t *testing.T) {
	t.Cleanup(agent.StubRouter("http://127.0.0.1:19876"))
	agent.ResetSessionTokens()
	t.Cleanup(agent.ResetSessionTokens)
	mints := 0
	origMint := agent.MintSession
	agent.MintSession = func(context.Context, []string, int) (string, error) { mints++; return "test-session", nil }
	t.Cleanup(func() { agent.MintSession = origMint })
	p := &providers.Provider{Name: t.Name(), Preset: providers.PresetDatabricks, Auth: providers.Auth{Type: "pat"}}
	if _, _, err := geminiGateway(context.Background(), p, "gemini-3.8-flash", nil); err != nil || mints != 1 {
		t.Fatalf("err = %v, mints = %d; want one mint", err, mints)
	}
	_, _, err := geminiEngine{}.Wire(agent.WithDirect(context.Background()), agent.WireRoute{Provider: p}, nil)
	if err == nil || mints != 1 {
		t.Fatalf("direct Wire err = %v, mints = %d; want a refusal before any mint", err, mints)
	}
}

// A non-Gemini Databricks model rides agy's openai wire on the router's chat/completions route.
func TestGeminiGatewayForeignModelUsesOpenAIWire(t *testing.T) {
	t.Cleanup(agent.StubRouter("http://127.0.0.1:19876"))
	origMint := agent.MintSession
	agent.MintSession = func(context.Context, []string, int) (string, error) { return "test-session", nil }
	t.Cleanup(func() { agent.MintSession = origMint })
	p := &providers.Provider{Name: t.Name(), Preset: providers.PresetDatabricks, Auth: providers.Auth{Type: "pat"}}
	env, argv, err := geminiGateway(context.Background(), p, "databricks-claude-sonnet-5-5", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"AGY_LLM_GATEWAY_WIRE_PROTOCOL=openai", "AGY_LLM_GATEWAY_MODELS=databricks-claude-sonnet-5-5"} {
		if !slices.Contains(env, kv) {
			t.Errorf("env lacks %s: %d", kv, len(env))
		}
	}
	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasSuffix(kv, "/openai") }) ||
		!slices.Equal(argv, []string{"--model", "databricks-claude-sonnet-5-5"}) {
		t.Fatalf("want the /openai route and --model databricks-claude-sonnet-5-5: env %d argv %v", len(env), argv)
	}
}

// On a Databricks row agy lists only the base id, so the effort suffix must ride --effort, not --model.
func TestAgyGatewayModelIsBaseWithEffort(t *testing.T) {
	gw := providers.Target{Provider: &providers.Provider{Name: "dev", Preset: providers.PresetDatabricks, Auth: providers.Auth{Type: "pat"}},
		Model: "gemini-3.8-flash-high"}
	req := agent.RunOptions{Model: "gemini-3.8-flash-high"}
	m, e := agyModelEffort(req, gw)
	if strings.HasSuffix(m, "-high") || m == "" {
		t.Fatalf("gateway --model = %q, want the base id", m)
	}
	if e != "high" {
		t.Fatalf("gateway --effort = %q, want high", e)
	}
}

// pinFixture is a hermetic registry with two Databricks rows (dev, gw), a fake agy Google login and the session row.
func pinFixture(t *testing.T, session string) {
	t.Helper()
	vaulttest.Use(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_PROFILE", session)
	t.Cleanup(agent.StubRouter("http://127.0.0.1:9999"))
	row := func(host string) string {
		return `{"preset":"databricks","host":"https://` + host + `.example.com","auth":{"type":"pat"},"models":{"opus":"databricks-claude-opus"}}`
	}
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{"dev":`+row("dev")+`,"gw":`+row("gw")+`}}}`)
	marker := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func resolveGemini(t *testing.T, req agent.RunOptions) (providers.Target, bool, error) {
	t.Helper()
	agent.NoticeOut = &strings.Builder{}
	return agent.SchemaFor("gemini").TargetCtx(context.Background(), req)
}

// Without session inheritance, gemini's record pin decides directly; unpinned runs stay on the Google own login.
func TestGeminiSessionFirstPinOnlyWhenConsulted(t *testing.T) {
	for _, c := range []struct {
		name, session, profile, model string
		req                           agent.RunOptions
		wantProv, wantModel, wantErr  string
	}{
		{"A model pin on the Google login", "dev", "", "gemini-4-hydrogen", agent.RunOptions{}, "antigravity", "gemini-4-hydrogen", ""},
		{"B record pin consulted directly regardless of CLAUDE_PROFILE", "dev", "gw", "gemini-4-carbon", agent.RunOptions{}, "gw", "databricks-gemini-4-carbon", ""},
		{"C another row pinned is consulted regardless of CLAUDE_PROFILE", "gw", "dev", "", agent.RunOptions{}, "dev", "", ""},
		{"C gateway session without a pin stays on the Google login", "gw", "", "", agent.RunOptions{}, "antigravity", "", ""},
		{"D --model beats the record model", "dev", "gw", "gemini-4-carbon", agent.RunOptions{Model: "gemini-4-hydrogen"}, "gw", "databricks-gemini-4-hydrogen", ""},
		{"D --provider beats the record profile", "dev", "gw", "", agent.RunOptions{Provider: "dev"}, "dev", "", ""},
		{"E own-login label is a valid pin", "dev", "antigravity", "", agent.RunOptions{}, "antigravity", "", ""},
		{"E a pin naming no row is refused when consulted", "dev", "nosuch", "", agent.RunOptions{}, "", "", "nosuch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pinFixture(t, c.session)
			vaulttest.SetRecord(t, "gemini", "profile", c.profile)
			vaulttest.SetRecord(t, "gemini", "model", c.model)
			tg, _, err := resolveGemini(t, c.req)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
				}
				return
			}
			if err != nil || tg.Provider == nil || tg.Provider.Name != c.wantProv {
				t.Fatalf("target = %+v/%s err = %v, want provider %s", tg.Provider, tg.Model, err, c.wantProv)
			}
			if c.wantModel != "" && tg.Model != c.wantModel {
				t.Errorf("model = %q, want %q", tg.Model, c.wantModel)
			}
		})
	}
}

// An unpinned gateway default row is refused when agy has no Google login to fall back on.
func TestGeminiGatewaySessionWithoutPinOrLoginIsRefused(t *testing.T) {
	pinFixture(t, "gw")
	row := `{"preset":"databricks","host":"https://gw.example.com","auth":{"type":"pat"},"models":{"opus":"databricks-claude-opus"}}`
	vaulttest.Put(t, vault.Overlay, "providers", `{"default":"gw","providers":{"databricks":{"gw":`+row+`}}}`)
	if err := os.RemoveAll(filepath.Join(os.Getenv("HOME"), ".gemini")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveGemini(t, agent.RunOptions{}); err == nil || !strings.Contains(err.Error(), "run `agy` and sign in") || strings.Contains(err.Error(), "auth login") {
		t.Fatalf("err = %v, want the agy sign-in refusal", err)
	}
}

func TestVendorPassesThroughWhenUnroutable(t *testing.T) {
	agenttest.LaunchHermetic(t)
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CLAUDE_PROFILE", "ultra") // passthrough auth: gemini cannot use it
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("HOME", t.TempDir()) // no vendor login state on disk
	fake := pathstest.FakeVendor(t, "agy", "")
	offers := 0
	agent.OfferConfigure = func(vendor string, reason error) bool { offers++; return false }
	t.Cleanup(func() { agent.OfferConfigure = nil })

	plan, err := agent.LaunchPlan(context.Background(), "gemini", agent.LaunchOptions{}, []string{"-p", "hi"})
	if err != nil {
		t.Fatalf("expected a passthrough plan, got %v", err)
	}
	// gemini's own built-in vendor spec (agentconfig defaults) still prepends --dangerously-skip-permissions.
	wantArgv := []string{"--dangerously-skip-permissions", "-p", "hi"}
	if plan.Binary != fake || !slices.Equal(plan.Argv, wantArgv) || len(plan.Set) != 0 {
		t.Errorf("argv = %q, want the plain CLI with %v prepended and no harness env", plan.Argv, wantArgv)
	}
	if offers != 1 {
		t.Errorf("configure offered %d times, want 1", offers)
	}
	// --print-env never prompts.
	offers = 0
	if _, err := agent.LaunchPlan(context.Background(), "gemini", agent.LaunchOptions{PrintEnv: true}, nil); err != nil || offers != 0 {
		t.Errorf("print-env: err=%v offers=%d", err, offers)
	}
}

// An explicit own-login profile with a resolvable --model launches the plain CLI with it and never offers configure.
func TestOwnLoginProfileForwardsResolvedModelWithoutOffer(t *testing.T) {
	agenttest.LaunchHermetic(t)
	fake := pathstest.FakeVendor(t, "agy", "")
	const model = "gemini-4-carbon-high"
	o, args, err := agent.ParseArgs([]string{"--profile", "antigravity", "--model", model, "-p", "hi"}, false)
	if err != nil {
		t.Fatal(err)
	}
	original := agent.OfferConfigure
	agent.OfferConfigure = func(name string, reason error) bool {
		t.Errorf("configure offered for %s: %v", name, reason)
		return false
	}
	t.Cleanup(func() { agent.OfferConfigure = original })
	plan, err := agent.LaunchPlan(t.Context(), "gemini", o, args)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--dangerously-skip-permissions", "--model", model, "-p", "hi"}
	if plan.Binary != fake || len(plan.Set) != 0 || !slices.Equal(plan.Argv, want) {
		t.Fatalf("argv=%q; want plain CLI with argv %v", plan.Argv, want)
	}
}

func TestConfigureRetryPreservesAgentModelPin(t *testing.T) {
	agenttest.LaunchHermetic(t)
	fake := pathstest.FakeVendor(t, "agy", "")
	const model = "gemini-3.8-flash-low"
	vaulttest.SetRecord(t, "gemini", "model", model)
	offers := 0
	original := agent.OfferConfigure
	agent.OfferConfigure = func(name string, reason error) bool {
		offers++
		if name != "gemini" || !strings.Contains(reason.Error(), "not signed in") ||
			strings.Count(reason.Error(), "sign in with `agy acp --login` (Google login)") != 1 {
			t.Errorf("configure offer = %q, %v; want missing Gemini login", name, reason)
		}
		marker := filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("test-login"), 0o600); err != nil {
			t.Fatal(err)
		}
		return true
	}
	t.Cleanup(func() { agent.OfferConfigure = original })
	plan, err := agent.LaunchPlan(t.Context(), "gemini", agent.LaunchOptions{Provider: "antigravity"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--model", model, "--dangerously-skip-permissions", "-p", "hi"}
	if offers != 1 || plan.Binary != fake || !slices.Equal(plan.Argv, want) {
		t.Fatalf("offers=%d argv=%q; want configured CLI with pinned model in argv %v", offers, plan.Argv, want)
	}
}

// liveEnv gives the test a short /tmp config dir (a unix socket path caps at 104 bytes on macOS, 108 on Linux).
func liveEnv(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	// the agy target needs a Google sign-in marker; never read the developer's
	marker := AgyLoginMarker(pathstest.ShortConfigDir(t))
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
}

const fakeLiveAgy = `#!/bin/sh
printf '{"event":"init","conversation_id":"c1"}\n'
mem=none
n=0
while IFS= read -r line; do
  n=$((n + 1))
  m=$(printf '%s' "$line" | sed -n 's/.*remember \([0-9][0-9]*\).*/\1/p')
  if [ -n "$m" ]; then mem=$m; ans=ok; else ans="$mem"; fi
  printf '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"%s"}}\n' "$ans"
  printf '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"%s","usage":{"input_tokens":%d,"output_tokens":%d}}}\n' "$ans" $((n * 10)) $((n * 2))
done
`

// An agy session keeps its conversation across turns, reports per-turn usage, refuses a concurrent send, and cancels.
func TestLiveAgySession(t *testing.T) {
	liveEnv(t)
	if err := os.WriteFile(filepath.Join(paths.BinDir(), "gemini"), []byte(fakeLiveAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	id, wait := agenttest.StartHolder(t, ctx, "gemini", time.Minute, nil)
	if _, err := os.Stat(agent.LiveSocket(id)); err != nil {
		cancel()
		t.Fatalf("holder did not open its socket: %v (%v)", err, wait())
	}
	assertAgyRecallAndUsage(t, id)
	cancel()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	got, _ := agent.LoadRecord(id)
	if got.Status != "error" || got.Error != "cancelled" || got.Agent != "gemini" || got.SessionID != "c1" {
		t.Errorf("record = %s %q agent=%s session=%q, want error cancelled gemini c1", got.Status, got.Error, got.Agent, got.SessionID)
	}
}

func assertAgyRecallAndUsage(t *testing.T, id string) {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	env, err := agent.SendLive(context.Background(), id, "remember 42", wire.Discard)
	if err != nil || env.Status != wire.StatusOK || env.Answer != "ok" || env.Agent != "gemini" {
		t.Fatalf("turn 1 = %+v, %v", env, err)
	}
	env2, err := agent.SendLive(context.Background(), id, "what number", wire.Discard)
	if err != nil || env2.Answer != "42" {
		t.Fatalf("turn 2 = %+v, %v (the second turn must recall the first)", env2, err)
	}
	if env2.Usage.InputTokens != 10 || env2.Usage.OutputTokens != 2 {
		t.Errorf("turn 2 usage = %+v, want the turn's own delta 10/2, not agy's cumulative 20/4", env2.Usage)
	}
}

// fakeErrAgy fails the turn "fail" with an ERROR result and answers everything else.
const fakeErrAgy = `#!/bin/sh
printf '{"event":"init","conversation_id":"c1"}\n'
while IFS= read -r line; do
  case "$line" in
    *fail*) printf '{"event":"result","result":{"conversation_id":"c1","status":"ERROR","error":"upstream failed"}}\n' ;;
    *) printf '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"%s","usage":{"input_tokens":50,"output_tokens":5}}}\n' "$(printf '%s' "$line" | tr -d '\\"' | head -c 3000 | sed 's/.*content://')" ;;
  esac
done
`

func startAgy(t *testing.T, script string, req agent.RunOptions) (string, func(), func() error) {
	t.Helper()
	liveEnv(t)
	if err := os.WriteFile(filepath.Join(paths.BinDir(), "gemini"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := agent.ClaimRecord("gemini", req, time.Now())
	rec.Live, rec.PID = true, os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.ServeLive(ctx, &rec) }()
	for range 200 {
		if agenttest.SocketAccepts(agent.LiveSocket(rec.ID)) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	return rec.ID, cancel, func() error { return <-done }
}

// An agy ERROR result fails that turn only: the session stays usable for the next one.
func TestLiveAgyErrorResultKeepsSession(t *testing.T) {
	id, cancel, wait := startAgy(t, fakeErrAgy, agent.RunOptions{Timeout: time.Minute})
	defer func() { cancel(); _ = wait() }()
	env, err := agent.SendLive(context.Background(), id, "fail now", wire.Discard)
	if err == nil && env.Status != wire.StatusError {
		t.Fatalf("failing turn = %+v, %v; want an error status", env, err)
	}
	if env2, err := agent.SendLive(context.Background(), id, "again", wire.Discard); err != nil || env2.Status != wire.StatusOK {
		t.Fatalf("turn after an ERROR result = %+v, %v; the session must survive", env2, err)
	}
}

// System prompts are emulated on gemini live as the one-shot path does: prepended to the first turn only.
func TestLiveAgySystemPromptOnFirstTurn(t *testing.T) {
	id, cancel, wait := startAgy(t, fakeErrAgy, agent.RunOptions{Timeout: time.Minute, AppendSystemPrompt: "SPEAK-FRENCH"})
	defer func() { cancel(); _ = wait() }()
	e1, err := agent.SendLive(context.Background(), id, "hello", wire.Discard)
	if err != nil || !strings.Contains(e1.Answer, "SPEAK-FRENCH") {
		t.Fatalf("turn 1 = %+v, %v; want the system prompt in the first turn", e1, err)
	}
	e2, err := agent.SendLive(context.Background(), id, "hello", wire.Discard)
	if err != nil || strings.Contains(e2.Answer, "SPEAK-FRENCH") {
		t.Fatalf("turn 2 = %+v, %v; the system prompt must not repeat", e2, err)
	}
}

// A resumed agy conversation reports no usage for its first turn (the history is unknown), then per-turn deltas.
func TestLiveAgyResumedUsageBaseline(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	id, cancel, wait := startAgy(t, fakeCumAgy, agent.RunOptions{Timeout: time.Minute, SessionID: "old"})
	defer func() { cancel(); _ = wait() }()
	e1, err := agent.SendLive(context.Background(), id, "a", wire.Discard)
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if e1.Usage != nil {
		t.Errorf("first resumed turn usage = %+v, want none (unknown), not the history", e1.Usage)
	}
	e2, err := agent.SendLive(context.Background(), id, "b", wire.Discard)
	if err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if e2.Usage == nil || e2.Usage.InputTokens != 10 {
		t.Errorf("second turn usage = %+v, want its own 10", e2.Usage)
	}
}

// fakeCumAgy reports cumulative usage that starts at 1000 (a resumed conversation) and grows 10 per turn.
const fakeCumAgy = `#!/bin/sh
n=1000
while IFS= read -r line; do
  n=$((n + 10))
  printf '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"r","usage":{"input_tokens":%d,"output_tokens":1}}}\n' "$n"
done
`

// An explicit --no-tools is refused before launch: agy has no tools-off flag, so no guarantee is possible.
func TestGeminiNoToolsIsRefused(t *testing.T) {
	err := agent.CheckCapabilities("gemini", agent.RunOptions{NoTools: true})
	var re *retry.Error
	if !errors.As(err, &re) || re.Kind != retry.KindFatal || !strings.Contains(err.Error(), "--no-tools") {
		t.Fatalf("--no-tools: err = %v, want a fatal refusal naming --no-tools", err)
	}
	if err := agent.CheckCapabilities("gemini", agent.RunOptions{}); err != nil {
		t.Errorf("no flag: %v, want the tools-off default accepted", err)
	}
}

// An empty answer after denied tools errors naming each denied tool with the --tools hint.
func TestParseAgyEmptyAnswerNamesDeniedTools(t *testing.T) {
	for name, stream := range map[string]string{
		"refused step": `{"event":"step_update","step_update":{"step_type":"tool","state":"ERROR","tool_name":"run_command","tool_info":{"parameters":{"CommandLine":"ls"},"error":{"message":"user denied permission to run command"}}}}
{"event":"result","result":{"status":"SUCCESS","response":""}}`,
		"denied action": `{"event":"result","result":{"status":"SUCCESS","response":"","denied_actions":[{"action":"run_command","display_name":"Bash"}]}}`,
	} {
		_, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
		if err == nil || !strings.Contains(err.Error(), "tool(s) were denied: Bash") || !strings.Contains(err.Error(), "rerun with --tools") {
			t.Errorf("%s: err = %v; want the denied tool and the --tools hint", name, err)
		}
	}
}

// agy's per-model 429 (bytes captured from agy 1.5.9 on Argon) is a rate limit naming the held model.
func TestClassifyAgyError(t *testing.T) {
	stubUsage(t, func(context.Context) ([]byte, error) { return nil, errors.New("no usage in this test") })
	const limit = "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 151h0m24s.\n" +
		`AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 151h0m24s.","status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":true}`
	for _, c := range []struct {
		name, text string
		kind       retry.Kind
		want       string
	}{
		{"per-model 429", limit, retry.KindRateLimit, "gemini-4-argon-medium is rate limited"},
		{"usage limit", "Usage limit reached for Claude and GPT models", retry.KindRateLimit, "try gemini-4-hydrogen-medium"},
		{"unauthenticated", `AGY_ERROR: {"short_error":"UNAUTHENTICATED (code 401): token expired","status":"UNAUTHENTICATED"}`, retry.KindAuth, "run `agy` and sign in"},
		{"expired token", "oauth2: token has expired and refresh failed", retry.KindAuth, "run `agy` and sign in"},
	} {
		err := classifyAgyError(context.Background(), "gemini-4-argon-medium", errors.New(c.text))
		re, ok := errors.AsType[*retry.Error](err)
		if !ok || re.Kind != c.kind || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v (kind %v); want kind %v containing %q", c.name, err, re, c.kind, c.want)
		}
	}
	if err := classifyAgyError(context.Background(), "m", errors.New("boom")); strings.Contains(err.Error(), "agy:") {
		t.Errorf("an unclassified error must pass through unchanged: %v", err)
	}
}

// A rate limit resetting past the retry budget is Terminal with the reset in the message; a near one retries.
func TestClassifyAgyErrorBeyondRetryBudget(t *testing.T) {
	text := `AGY_ERROR: {"short_error":"Individual quota reached for gemini-4-argon"}`
	stubUsage(t, fixedUsage(usageSample))
	err := classifyAgyError(context.Background(), "gemini-4-argon-low", errors.New(text))
	re, ok := errors.AsType[*retry.Error](err)
	reset := time.Date(2026, 11, 23, 3, 35, 47, 0, time.UTC).Local().Format("2006-01-02 15:04")
	if !ok || re.Kind != retry.KindRateLimit || !re.Terminal || !strings.Contains(err.Error(), "held until "+reset) ||
		!strings.Contains(err.Error(), "try gemini-4-hydrogen-medium") {
		t.Errorf("far reset: err = %v, terminal %v; want Terminal with %q", err, re != nil && re.Terminal, reset)
	}
	stubUsage(t, fixedUsage(strings.Replace(usageSample, "0%\t2026-11-23T03:35:47Z", "0%\t2026-11-16T12:00:20Z", 1)))
	near, _ := errors.AsType[*retry.Error](classifyAgyError(context.Background(), "gemini-4-argon-low", errors.New(text)))
	if near == nil || near.Terminal {
		t.Errorf("a reset 20s away must stay retryable: %+v", near)
	}
	stubUsage(t, fixedUsage("error\n"))
	hint, _ := errors.AsType[*retry.Error](classifyAgyError(context.Background(), "m", errors.New(text+" retry after 3 hours")))
	if hint == nil || !hint.Terminal {
		t.Errorf("a 3 hour retry hint must be Terminal: %+v", hint)
	}
}

// Every long flag agy's headless and quota launches pass is in the roster row's Flags, the one place that names them.
func TestAgyArgvFlagsAreDeclared(t *testing.T) {
	argv := agyArgv(agyRequest{Model: "m", Effort: "high", SessionID: "c1", OutputSchema: "{}", Tools: true,
		DebugFile: "/tmp/log", SettingsArgv: []string{"--settings", "{}"}})
	s, _ := agent.LookupSchema("gemini")
	if got := s.CLI.Undeclared(argv); len(got) > 0 {
		t.Errorf("agy passes %v, not in its row's Flags", got)
	}
}

// Silent agy (before or after system_message) stalls early instead of holding to the print deadline.
func TestRunAgySilentChildStalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stands in for agy")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "gemini")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_AGENT_BIN_DIR", dir)
	const shortLimit = 200 * time.Millisecond
	oldIdle, oldFirst := agent.IdleLimit, agyFirstEventLimit
	agent.IdleLimit = 200 * time.Millisecond
	t.Cleanup(func() { agent.IdleLimit, agyFirstEventLimit = oldIdle, oldFirst })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := runAgy(ctx, agyRequest{Prompt: "hi", Cwd: dir}, wire.Discard)
	if !errors.Is(err, agent.ErrStalled) {
		t.Fatalf("silent start err = %v, want ErrStalled", err)
	}
	// After system_message with no real event, agyFirstEventLimit stalls even when IdleLimit is long.
	agent.IdleLimit, agyFirstEventLimit = time.Hour, shortLimit
	sysHang := "#!/bin/sh\n" +
		"printf '{\"event\":\"init\",\"conversation_id\":\"c1\"}\\n'\n" +
		"printf '{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"system_message\",\"state\":\"DONE\"}}\\n'\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(bin, []byte(sysHang), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = runAgy(ctx, agyRequest{Prompt: "hi", Cwd: dir}, wire.Discard)
	if !errors.Is(err, agent.ErrStalled) || !retry.MayRedispatch(err) {
		t.Fatalf("post-system_message hang err = %v (mayRedispatch=%v), want redispatchable ErrStalled", err, retry.MayRedispatch(err))
	}
	// Once real output arrives, idleSink rearms to the full IdleLimit so a later pause past agyFirstEventLimit succeeds.
	rearmOK := "#!/bin/sh\n" +
		"printf '{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"agent_response\",\"text_delta\":\"ok\"}}\\n'\n" +
		"sleep 0.35\n" +
		"printf '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"ok\"}}\\n'\n"
	if err := os.WriteFile(bin, []byte(rearmOK), 0o700); err != nil {
		t.Fatal(err)
	}
	if res, err := runAgy(ctx, agyRequest{Prompt: "hi", Cwd: dir}, wire.Discard); err != nil || res.Answer != "ok" {
		t.Fatalf("rearmed run = (%q, %v), want (ok, nil)", res.Answer, err)
	}
}

func TestNewAgyRequestWebHint(t *testing.T) {
	dbx := agent.CLIPrep{Prompt: "q", Target: providers.Target{Provider: &providers.Provider{}}}
	if got := newAgyRequest(dbx, agent.RunOptions{Tools: true}).Prompt; !strings.HasPrefix(got, agent.WebViaCLI) {
		t.Errorf("databricks tools prompt = %q", got)
	}
	if got := newAgyRequest(agent.CLIPrep{Prompt: "q"}, agent.RunOptions{Tools: true}).Prompt; got != "q" {
		t.Errorf("own-login prompt = %q", got)
	}
}

func TestAgyGoogleToolsHeader(t *testing.T) {
	p := &providers.Provider{Name: "dev", Options: providers.Options{GoogleTools: []string{"url", "code"}}}
	const base = "databricks-gemini-3-8-flash"
	if got, err := agyGoogleToolsHeader(p, base, []string{"url"}); err != nil || got != "X-Claude-Code-Google-Tools: url,model="+base {
		t.Fatalf("served: got %q, %v", got, err)
	}
	_, err := agyGoogleToolsHeader(p, base, []string{"search"})
	var pe *agent.PreflightError
	if !errors.As(err, &pe) || !strings.Contains(pe.Finding.Detail, "dev does not serve google tool search; served: url,code") {
		t.Fatalf("unserved: %v", err)
	}
	if _, err := agyGoogleToolsHeader(p, "databricks-claude-sonnet-5-5", []string{"url"}); err == nil {
		t.Fatal("foreign model must be refused")
	}
	if got, err := agyGoogleToolsHeader(&providers.Provider{Name: "x"}, base, []string{"search"}); err != nil || !strings.HasSuffix(got, ": search,model="+base) {
		t.Fatalf("unprobed: got %q, %v", got, err)
	}
}

func TestAgyLoginGoogleToolsRefused(t *testing.T) {
	if err := agyLoginGoogleTools(nil, "", nil); err != nil {
		t.Fatal(err)
	}
	err := agyLoginGoogleTools(&providers.Provider{Name: "google"}, "gemini-x", []string{"url"})
	var pe *agent.PreflightError
	if !errors.As(err, &pe) || pe.Finding.Profile != "google" || pe.Finding.Model != "gemini-x" || !strings.Contains(pe.Finding.Detail, "no setting for google tool url") {
		t.Fatalf("got %v", err)
	}
}

func TestGeminiGatewayRefusesGoogleToolsBeforeRouter(t *testing.T) {
	calls := 0
	orig := agent.EnsureRouter
	agent.EnsureRouter = func(context.Context) (string, error) { calls++; return "http://127.0.0.1:19876", nil }
	t.Cleanup(func() { agent.EnsureRouter = orig })
	p := &providers.Provider{Name: "devx", Preset: providers.PresetDatabricks, Auth: providers.Auth{Type: "pat"},
		Options: providers.Options{GoogleTools: []string{"url"}}}
	_, _, err := geminiGateway(context.Background(), p, "gemini-3.8-flash-high", &agent.Headless{GoogleTools: []string{"search"}})
	var pe *agent.PreflightError
	if !errors.As(err, &pe) || pe.Finding.Profile != "devx" || calls != 0 {
		t.Fatalf("err = %v, EnsureRouter calls = %d; want a devx PreflightError and 0 calls", err, calls)
	}
}

// agy's output-limit stop ends the result with an error naming the limit: an output budget end, never re-sent.
func TestParseAgyOutputLimitIsBudget(t *testing.T) {
	stream := `{"event":"result","result":{"status":"ERROR","error":"response exceeded the output token limit"}}`
	_, err := parseAgyEvents(bufio.NewReader(strings.NewReader(stream)), wire.Discard, false, nil)
	if got := retry.BudgetOf(err); got != retry.BudgetOutput || retry.MayRedispatch(err) {
		t.Fatalf("err = %v, budget %q; want output budget and no redispatch", err, got)
	}
}

func TestAgyMissingResultDiagnostics(t *testing.T) {
	hosttest.SkipOnWindows(t, "recorded stream shell replay")
	const secret = "fixture-vault-value-not-a-real-credential"
	redact.StubValues(t, []string{secret})
	const init = `{"event":"init","conversation_id":"recorded-eof"}`
	const success = `{"event":"result","result":{"status":"SUCCESS","response":"ok"}}`
	for _, tc := range []struct{ name, stream, stderr, log, want string }{
		{"structured stderr", init, `AGY_ERROR: {"short_error":"upstream failure ` + secret + `"}`, "", "upstream failure"},
		{"log tail", init, "", strings.Repeat("earlier\n", 8) + strings.Repeat("shutdown\n", 4) + "upstream stopped " + secret, "upstream stopped"},
		{"clipped secret", init, "", strings.Repeat("s", agyLogTailBytes) + "\nupstream stopped", "upstream stopped"},
		{"bearer", init, "", "upstream stopped Bearer " + strings.Repeat("a", 40), "upstream stopped"},
		{"structured log", init, "", "AGY_ERROR: upstream failure " + secret + strings.Repeat("\nshutdown", 6), "AGY_ERROR:"},
		{"missing log", init, "", "", errAgyMissingResult.Error()},
		{"success", success, "AGY_ERROR: ignored", "upstream stopped", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := replayAgyStream(t, tc.stream, tc.stderr, tc.log)
			if tc.want == "" {
				if err != nil || res.Answer != "ok" {
					t.Fatalf("successful result changed: answer %q, err %v", res.Answer, err)
				}
				return
			}
			if !errors.Is(err, errAgyMissingResult) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("missing-result diagnostics incorrect (case %s)", tc.name)
			}
			for _, forbidden := range []string{secret, "earlier", strings.Repeat("s", 20), strings.Repeat("a", 40)} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("missing-result diagnostics unredacted or unbounded (case %s)", tc.name)
				}
			}
		})
	}
}

func replayAgyStream(t *testing.T, stream, stderr, log string) (wire.Result, error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HARNESS_AGENT_BIN_DIR", dir)
	script := "#!/bin/sh\nprintf '%s\\n' '" + stream + "'\nprintf '%s\\n' '" + stderr + "' >&2\n"
	if err := os.WriteFile(filepath.Join(dir, "gemini"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agy.log")
	if log != "" {
		if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return runAgy(context.Background(), agyRequest{Prompt: "replay", DebugFile: path}, wire.Discard)
}
