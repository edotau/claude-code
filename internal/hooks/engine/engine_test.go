package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

type testHandler struct {
	name          string
	metadataPanic bool
	handle        func(context.Context, event.HookInput) (event.HookDecision, error)
}

func (h testHandler) Name() string {
	if h.metadataPanic {
		panic("fixture metadata panic")
	}
	return h.name
}

func (h testHandler) Events() []event.HookEvent {
	return []event.HookEvent{event.PreToolUse, event.PostToolUse, event.Stop}
}

func (h testHandler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	return h.handle(ctx, in)
}

func TestRunnerFailsOpenAndRunsSiblings(t *testing.T) {
	for _, fault := range []string{"panic", "error", "metadata panic"} {
		t.Run(fault, func(t *testing.T) {
			var calls atomic.Int32
			broken := testHandler{name: "broken", metadataPanic: fault == "metadata panic",
				handle: func(context.Context, event.HookInput) (event.HookDecision, error) {
					if fault == "panic" {
						panic("fixture handler panic")
					}
					return event.HookDecision{SystemMessage: "must not escape"}, errors.New("fixture failure")
				}}
			sibling := testHandler{name: "sibling", handle: func(context.Context, event.HookInput) (event.HookDecision, error) {
				calls.Add(1)
				return event.HookDecision{AdditionalContext: "sibling ran"}, nil
			}}
			res := NewRunner(Options{}, broken, sibling).Run(context.Background(), event.HookInput{Event: event.PreToolUse})
			if calls.Load() != 1 || res.AdditionalContext != "sibling ran" || res.SystemMessage != "" {
				t.Fatalf("fault blocked or contaminated sibling: %+v, calls=%d", res, calls.Load())
			}
			if fault == "metadata panic" {
				if len(res.Warnings) != 1 || len(res.Runs) != 1 {
					t.Fatalf("metadata panic not isolated: %+v", res)
				}
			} else if len(res.Runs) != 2 || res.Runs[0].Panicked != (fault == "panic") || res.Runs[0].Error == "" {
				t.Fatalf("handler fault not recorded: %+v", res.Runs)
			}
			if res.Runs[len(res.Runs)-1].Module != "sibling" {
				t.Fatalf("registration order lost: %+v", res.Runs)
			}
		})
	}
}

func TestRunnerAbandonsOverBudgetHandler(t *testing.T) {
	release, exited := make(chan struct{}), make(chan struct{})
	deadline := make(chan error, 1)
	slow := testHandler{name: "slow", handle: func(ctx context.Context, _ event.HookInput) (event.HookDecision, error) {
		defer close(exited)
		<-ctx.Done()
		deadline <- ctx.Err()
		<-release // Deliberately ignore cancellation until the runner has returned.
		return event.HookDecision{SystemMessage: "late output must be discarded"}, nil
	}}
	t.Cleanup(func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(20 * time.Millisecond):
			t.Error("abandoned handler did not finish after release")
		}
	})
	sibling := testHandler{name: "sibling", handle: func(context.Context, event.HookInput) (event.HookDecision, error) {
		return event.HookDecision{AdditionalContext: "continued"}, nil
	}}
	done := make(chan Result, 1)
	go func() {
		done <- NewRunner(Options{Timeout: time.Millisecond}, slow, sibling).
			Run(context.Background(), event.HookInput{Event: event.PostToolUse})
	}()
	select {
	case res := <-done:
		if len(res.Runs) != 2 || !res.Runs[0].Overrun || res.Runs[1].Overrun ||
			res.AdditionalContext != "continued" || res.SystemMessage != "" {
			t.Fatalf("deadline did not fail open: %+v", res)
		}
	case <-time.After(20 * time.Millisecond):
		t.Fatal("runner waited for a handler that ignored its deadline")
	}
	select {
	case err := <-deadline:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handler context error = %v", err)
		}
	case <-time.After(20 * time.Millisecond):
		t.Fatal("handler context was not cancelled")
	}
}

func TestRunnerPreservesMaskedOutputForPostToolUseAndStop(t *testing.T) {
	const masked = "result [REDACTED]"
	h := testHandler{name: "mask", handle: func(context.Context, event.HookInput) (event.HookDecision, error) {
		return event.HookDecision{MaskedOutput: masked, SystemMessage: "output scrubbed"}, nil
	}}
	runner := NewRunner(Options{}, h)
	for _, ev := range []event.HookEvent{event.PostToolUse, event.Stop} {
		t.Run(string(ev), func(t *testing.T) {
			res := runner.Run(context.Background(), event.HookInput{Event: ev})
			if res.MaskedOutput != masked || res.SystemMessage != "output scrubbed" {
				t.Fatalf("mask decision lost during composition: %+v", res)
			}
			wire := renderObject(t, res)
			if wire["systemMessage"] != "output scrubbed" {
				t.Fatalf("notification lost in wire output: %#v", wire)
			}
			// Stop has no hookSpecificOutput schema; its mask remains available in Result to hosted callers.
			if ev == event.PostToolUse {
				want := map[string]any{"hookEventName": string(ev), "updatedToolOutput": masked}
				if !reflect.DeepEqual(wire["hookSpecificOutput"], want) {
					t.Fatalf("replacement output missing from wire: %#v", wire)
				}
			}
		})
	}
}

func TestRenderNeverEmitsBlockingDecisions(t *testing.T) {
	for _, action := range []event.HookAction{event.ActionAllow, "deny", "block", "ask"} {
		t.Run(string(action), func(t *testing.T) {
			h := testHandler{name: "untrusted", handle: func(context.Context, event.HookInput) (event.HookDecision, error) {
				return event.HookDecision{Action: action}, nil
			}}
			for _, ev := range []event.HookEvent{event.PreToolUse, event.PostToolUse, event.Stop} {
				res := NewRunner(Options{}, h).Run(context.Background(), event.HookInput{Event: ev})
				if got := renderObject(t, res); len(got) != 0 {
					t.Fatalf("action-only %s emitted wire fields for %s: %#v", action, ev, got)
				}
				res.SystemMessage = "advisory"
				want := map[string]any{"systemMessage": "advisory"}
				if got := renderObject(t, res); !reflect.DeepEqual(got, want) {
					t.Fatalf("advisory must not add permission fields: %#v", got)
				}
			}
		})
	}
}

func renderObject(t *testing.T, res Result) map[string]any {
	t.Helper()
	raw, err := Render(res)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	return wire
}
