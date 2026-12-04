package exec

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/redact"
)

const (
	envSecret   = "opaque-dispatch-fixture-776655" // reaches the dispatch through the launch environment
	extraSecret = "opaque-scrubber-fixture-443322" // registered on the supervisor's scrubber
	dispatchID  = ids.DispatchID("20260102T030405.000-redact")
)

func TestWirePathPerWire(t *testing.T) {
	h := NewHTTP(route.AgentClaude, "http://127.0.0.1:18765/")
	cases := []struct {
		wire  route.Wire
		model route.ModelID
		want  string
	}{
		{route.WireAnthropic, "claude-sonnet-4-6", "/v1/messages"},
		{route.WireOpenAI, "gpt-5", "/v1/chat/completions"},
		{route.WireResponses, "gpt-5", "/v1/responses"},
		{route.WireGemini, "gemini-2.5-pro", "/v1beta/models/gemini-2.5-pro:streamGenerateContent"},
		{route.WireGemini, "tuned/gemini-2.5-pro", "/v1beta/models/tuned%2Fgemini-2.5-pro:streamGenerateContent"},
	}
	for _, tc := range cases {
		t.Run(string(tc.wire)+"/"+string(tc.model), func(t *testing.T) {
			spec := subagents.LaunchSpec{
				Trace: subagents.Trace{Dispatch: dispatchID},
				Route: route.Resolved{Wire: tc.wire, Model: tc.model, Profile: "work"},
			}
			path, ok := wirePath(spec)
			if !ok || path != tc.want {
				t.Fatalf("wirePath = %q, %v; want %q", path, ok, tc.want)
			}
			want := "http://127.0.0.1:18765/p/work/d/" + string(dispatchID) + tc.want
			if got := h.url(spec, path); got != want {
				t.Fatalf("url = %q, want %q", got, want)
			}
		})
	}
	if path, ok := wirePath(subagents.LaunchSpec{Route: route.Resolved{Wire: route.WireInvocations}}); ok || path != "" {
		t.Fatalf("an unserved wire must report false, got %q", path)
	}
}

// fakeSession streams a fixed script; its events stay open until the script ends or Cancel is called.
type fakeSession struct {
	events     chan subagents.StreamMsg
	comp       subagents.Completion
	closeOnce  sync.Once
	cancelled  bool
	holdStream bool
}

func (s *fakeSession) Events() <-chan subagents.StreamMsg { return s.events }
func (s *fakeSession) Steer(context.Context, string) error { return nil }
func (s *fakeSession) Close() error                        { return nil }
func (s *fakeSession) Wait(context.Context) (subagents.Completion, error) {
	return s.comp, nil
}
func (s *fakeSession) Cancel(context.Context, status.CancelPhase) error {
	s.cancelled = true
	s.closeOnce.Do(func() { close(s.events) })
	return nil
}

type fakeDriver struct{ session *fakeSession }

func (d fakeDriver) Agent() route.AgentID                    { return route.AgentClaude }
func (d fakeDriver) Runners() []route.Runner                 { return []route.Runner{route.RunnerCLI} }
func (d fakeDriver) Abilities() []subagents.AbilityRow       { return nil }
func (d fakeDriver) Version(context.Context) (string, error) { return "fake", nil }
func (d fakeDriver) Start(context.Context, subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if !d.session.holdStream {
		d.session.closeOnce.Do(func() { close(d.session.events) })
	}
	return d.session, nil
}

func (d fakeDriver) Lookup(route.AgentID, route.Runner) (subagents.Driver, bool) { return d, true }

func newFake(comp subagents.Completion, script ...subagents.StreamMsg) *fakeSession {
	s := &fakeSession{events: make(chan subagents.StreamMsg, len(script)+1), comp: comp}
	for _, m := range script {
		s.events <- m
	}
	return s
}

var hop = route.Resolved{Agent: route.AgentClaude, Runner: route.RunnerCLI, Provider: route.ProviderAnthropic, Model: "claude-sonnet-4-6"}

// runFake runs one dispatch to completion; the start-token error is expected on systems without process start tokens.
func runFake(t *testing.T, ctx context.Context, sup *Supervisor, spec subagents.LaunchSpec) Result {
	t.Helper()
	done := make(chan Result, 1)
	go func() {
		res, err := sup.Run(ctx, spec, []route.Resolved{hop})
		if err != nil && !strings.Contains(err.Error(), "start token") {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()
	select {
	case res := <-done:
		return res
	case <-time.After(3 * time.Second): // a guard against a deadlock, not a wait for work
		t.Fatal("Run did not return: dispatch deadlocked")
		return Result{}
	}
}

func TestRunRedactsEventsAndCompletion(t *testing.T) {
	dir := t.TempDir()
	var sunk []event.StreamEnvelope
	sup := New(dir, nil, func(e event.StreamEnvelope) { sunk = append(sunk, e) }).WithScrubber(redact.NewScrubber(extraSecret))
	sess := newFake(
		subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrFatal, Error: "upstream echoed " + extraSecret},
		subagents.StreamMsg{Kind: subagents.StreamText, Text: "token is " + envSecret + " ok", Raw: []byte(`{"text":"` + envSecret + `"}`)},
		subagents.StreamMsg{Kind: subagents.StreamToolUse, ToolName: "Bash", Text: `echo ` + extraSecret},
	)
	sup.drivers = fakeDriver{session: sess}
	spec := subagents.LaunchSpec{
		Trace: subagents.Trace{Dispatch: dispatchID},
		Env:   []string{"FIXTURE_OPAQUE=" + envSecret, "HOME=/home/fixture"},
	}

	res := runFake(t, context.Background(), sup, spec)

	if res.Record.Status != status.DispatchFailed || res.Completion.Status != status.DispatchFailed {
		t.Fatalf("status = %s/%s, want failed", res.Record.Status, res.Completion.Status)
	}
	for name, s := range map[string]string{
		"record error": res.Record.Error, "record partial": res.Record.PartialOutput,
		"completion error": res.Completion.Error, "completion partial": res.Completion.PartialOutput,
	} {
		if strings.Contains(s, envSecret) || strings.Contains(s, extraSecret) || !strings.Contains(s, "[REDACTED]") {
			t.Errorf("%s = %q, want secrets masked", name, s)
		}
	}
	for _, path := range []string{sup.EventsPath(dispatchID), sup.RecordPath(dispatchID)} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), envSecret) || strings.Contains(string(data), extraSecret) {
			t.Errorf("%s leaks a secret:\n%s", path, data)
		}
	}
	if len(sunk) != 2 {
		t.Fatalf("sink got %d events, want 2", len(sunk))
	}
	if got := sunk[0].Text; got != "token is [REDACTED] ok" {
		t.Errorf("sink text = %q", got)
	}
	if got := string(sunk[0].Raw); got != `{"text":"[REDACTED]"}` {
		t.Errorf("sink raw = %s, want the masked raw still valid JSON", got)
	}
	if got := sunk[1].Text; got != "echo [REDACTED]" {
		t.Errorf("sink tool text = %q", got)
	}
	if names := res.Record.Launch; names == nil || strings.Join(names.EnvNames, ",") != "FIXTURE_OPAQUE,HOME" {
		t.Errorf("launch receipt = %+v, want env names only", names)
	}
}

// A caller cancel ends a stream that would otherwise stay open forever: Run cancels the session and returns.
func TestRunCancelDoesNotDeadlock(t *testing.T) {
	sess := newFake(subagents.Completion{Status: status.DispatchCanceled, ErrorKind: status.ErrCanceled})
	sess.holdStream = true
	sup := New(t.TempDir(), fakeDriver{session: sess}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res := runFake(t, ctx, sup, subagents.LaunchSpec{Trace: subagents.Trace{Dispatch: dispatchID}})

	if !sess.cancelled {
		t.Fatal("session was never canceled")
	}
	if res.Record.Status != status.DispatchCanceled || res.Record.FailKind != status.FailCanceled || len(res.Tries) != 1 {
		t.Fatalf("record = %s/%s tries=%d, want one canceled hop", res.Record.Status, res.Record.FailKind, len(res.Tries))
	}
}
