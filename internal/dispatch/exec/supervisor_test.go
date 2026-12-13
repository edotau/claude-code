package exec

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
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

func (s *fakeSession) Close() error { return nil }

func (s *fakeSession) Wait(context.Context) (subagents.Completion, error) {
	return s.comp, nil
}

func (s *fakeSession) Cancel(context.Context, status.CancelPhase) error {
	s.cancelled = true
	s.closeOnce.Do(func() { close(s.events) })
	return nil
}

type fakeDriver struct{ session *fakeSession }

func (d fakeDriver) Agent() route.AgentID { return route.AgentClaude }

func (d fakeDriver) Runners() []route.Runner { return []route.Runner{route.RunnerCLI} }

func (d fakeDriver) Abilities() []subagents.AbilityRow { return nil }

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
	assertMaskedResult(t, res, sup)
	if len(sunk) != 3 || sunk[0].Text != "token is [REDACTED] ok" || string(sunk[0].Raw) != `{"text":"[REDACTED]"}` ||
		sunk[1].Text != "echo [REDACTED]" || sunk[2].Kind != subagents.StreamError ||
		!strings.Contains(sunk[2].Text, "upstream echoed [REDACTED]") || strings.Contains(sunk[2].Text, extraSecret) {
		t.Errorf("sink events not masked cleanly: %+v", sunk)
	}
	if names := res.Record.Launch; names == nil || strings.Join(names.EnvNames, ",") != "FIXTURE_OPAQUE,HOME" {
		t.Errorf("launch receipt = %+v, want env names only", names)
	}
}

func assertMaskedResult(t *testing.T, res Result, sup *Supervisor) {
	t.Helper()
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

// A failed standalone dispatch runs once more and its usage counts both tries; a step-owned or canceled one does not.
func TestRunRetriesAOneHopDispatchOnce(t *testing.T) {
	failed := subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrTransient, Error: "upstream closed"}
	used := meter.Usage{InputTokens: 10, OutputTokens: 2}
	run := func(trace subagents.Trace, comp subagents.Completion, retries int) Result {
		t.Helper()
		sup := New(t.TempDir(), fakeDriver{session: newFake(comp, subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &used})}, nil).WithRetries(retries)
		sup.pause = 0 // the wait itself is checked live; here only the number of tries matters
		return runFake(t, context.Background(), sup, subagents.LaunchSpec{Trace: trace})
	}
	standalone := subagents.Trace{Dispatch: dispatchID}
	res := run(standalone, failed, 1)
	if len(res.Tries) != 2 || res.Hop != 2 || res.Record.Status != status.DispatchFailed {
		t.Fatalf("retry on: tries=%d hop=%d status=%s", len(res.Tries), res.Hop, res.Record.Status)
	}
	if res.Record.Usage.InputTokens != res.Tries[0].Usage.InputTokens+res.Tries[1].Usage.InputTokens {
		t.Fatalf("record usage %+v is not the sum of the tries %+v", res.Record.Usage, res.Tries)
	}
	for name, got := range map[string]Result{
		"retry off":         run(standalone, failed, 0),
		"owned by a step":   run(subagents.Trace{Dispatch: dispatchID, Step: "review#1"}, failed, 1),
		"a request error":   run(standalone, subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrUsage, Error: "bad flag"}, 1),
		"a quota hold":      run(standalone, subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrQuota, Error: "quota"}, 1),
		"a finished answer": run(standalone, subagents.Completion{Status: status.DispatchOK, Answer: "done"}, 1),
	} {
		if len(got.Tries) != 1 {
			t.Errorf("%s: %d tries, want 1", name, len(got.Tries))
		}
	}
}

func TestRunLiveFlushTimerAndImmediateFirstUsageSave(t *testing.T) {
	dir := t.TempDir()
	sess := &fakeSession{
		events:     make(chan subagents.StreamMsg, 4),
		comp:       subagents.Completion{Status: status.DispatchOK, Answer: "ok"},
		holdStream: true,
	}
	sup := New(dir, fakeDriver{session: sess}, nil)
	spec := subagents.LaunchSpec{Trace: subagents.Trace{Dispatch: dispatchID}}
	done := make(chan Result, 1)
	go func() {
		res, _ := sup.Run(context.Background(), spec, []route.Resolved{hop})
		done <- res
	}()

	used := meter.Usage{InputTokens: 17, OutputTokens: 5}
	sess.events <- subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamText, Text: "hello live"}
	sess.events <- subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamUsage, Usage: &used}

	deadline := time.Now().Add(time.Second)
	flushed, usageSaved := false, false
	for time.Now().Before(deadline) && (!flushed || !usageSaved) {
		if raw, err := os.ReadFile(sup.EventsPath(dispatchID)); err == nil && strings.Contains(string(raw), "hello live") {
			flushed = true
		}
		if raw, err := os.ReadFile(sup.RecordPath(dispatchID)); err == nil && strings.Contains(string(raw), `"input_tokens": 17`) {
			usageSaved = true
		}
		if !flushed || !usageSaved {
			time.Sleep(25 * time.Millisecond)
		}
	}
	sess.closeOnce.Do(func() { close(sess.events) })
	<-done
	if !flushed {
		t.Fatal("buffered StreamText was not flushed to events.jsonl during silence")
	}
	if !usageSaved {
		t.Fatal("first nonzero usage update was not saved to running record")
	}
}

func TestRunPrepareFailureLogsEventAndHopReason(t *testing.T) {
	dir := t.TempDir()
	sup := New(dir, fakeDriver{session: &fakeSession{}}, nil).WithPrepare(func(context.Context, subagents.LaunchSpec) (subagents.LaunchSpec, error) {
		return subagents.LaunchSpec{}, errors.New("vault root key unavailable\nsecond line")
	})
	res, err := sup.Run(context.Background(), subagents.LaunchSpec{Trace: subagents.Trace{Dispatch: dispatchID}}, []route.Resolved{hop})
	if err != nil {
		t.Fatalf("Run I/O error: %v", err)
	}
	if res.Record.Status != status.DispatchFailed || res.Record.Plan == nil || len(res.Record.Plan.Hops) != 1 {
		t.Fatalf("Record = %+v, want failed with 1 hop", res.Record)
	}
	reason := res.Record.Plan.Hops[0].Reason
	if !strings.Contains(reason, string(status.ErrAuth)) || !strings.Contains(reason, "vault root key unavailable") {
		t.Fatalf("Plan.Hops[0].Reason = %q, want auth kind and first error line", reason)
	}
	raw, err := os.ReadFile(sup.EventsPath(dispatchID))
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if !strings.Contains(string(raw), `"kind":"error"`) || !strings.Contains(string(raw), "vault root key unavailable") {
		t.Fatalf("events.jsonl = %s, want error event with prepare failure", string(raw))
	}
}
