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

func TestRenderGeminiForceAsk(t *testing.T) {
	cases := []struct {
		name     string
		perm     event.PermissionDecision
		wantDec  string
		wantNone bool
	}{
		{
			name:    "normal ask emits ask",
			perm:    event.PermissionDecision{Verdict: event.VerdictAsk, Reason: "default-gate: guard"},
			wantDec: "ask",
		},
		{
			name:    "strict ForceAsk emits force_ask",
			perm:    event.PermissionDecision{Verdict: event.VerdictAsk, ForceAsk: true, Reason: "strict-gate: guard"},
			wantDec: "force_ask",
		},
		{
			name:     "allow stays silent",
			perm:     event.PermissionDecision{Verdict: event.VerdictAllow},
			wantNone: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := RenderFor("gemini", Result{Event: event.PreToolUse, Permission: tc.perm})
			if err != nil {
				t.Fatalf("RenderFor: %v", err)
			}
			if tc.wantNone {
				if len(raw) != 0 {
					t.Fatalf("expected silent reply, got %s", raw)
				}
				return
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if doc["decision"] != tc.wantDec {
				t.Fatalf("decision = %v, want %q", doc["decision"], tc.wantDec)
			}
		})
	}
}

type staticScanner struct{ d event.PermissionDecision }

func (s staticScanner) Name() string { return "scan" }

func (s staticScanner) Scan(_ context.Context, _ event.HookInput) (event.PermissionDecision, error) {
	return s.d, nil
}

func TestRunnerAllowsOffGateWithoutWarning(t *testing.T) {
	sc := staticScanner{d: event.PermissionDecision{Schema: event.PermissionSchema, Gate: string(event.ScanGateOff)}}
	res := NewRunner(Options{Scanner: sc}).Run(context.Background(), event.HookInput{Event: event.PreToolUse})
	if len(res.Warnings) != 0 || len(res.Runs) != 1 || res.Runs[0].Error != "" {
		t.Fatalf("off gate emitted error/warning: %+v", res)
	}
	for _, agent := range []string{"", "claude", "gemini", "codex", "copilot"} {
		if got := decisionFor(agent, res); got != "" {
			t.Fatalf("decisionFor(%q) = %q, want empty under off gate", agent, got)
		}
	}
}

func TestRenderForCodexCopilotOpencode(t *testing.T) {
	fallthroughAllow := Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAllow}}
	for _, agent := range []string{"codex", "copilot", "opencode"} {
		if got := decisionFor(agent, fallthroughAllow); got != "" {
			t.Fatalf("fallthrough allow for %s = %q, want empty", agent, got)
		}
	}
	explicitRule := Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAllow, Rule: "Bash(go:*)"}}
	if decisionFor("codex", explicitRule) != "allow" || decisionFor("copilot", explicitRule) != "allow" {
		t.Fatal("explicit allow rule should emit allow for codex and copilot")
	}
	ask := Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAsk, Reason: "guard"}}
	if decisionFor("copilot", ask) != "ask" || decisionFor("opencode", ask) != "ask" || decisionFor("codex", ask) != "deny" {
		t.Fatalf("ask decisions = copilot:%q opencode:%q codex:%q",
			decisionFor("copilot", ask), decisionFor("opencode", ask), decisionFor("codex", ask))
	}
	strict := Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAsk, ForceAsk: true, Reason: "guard"}}
	if decisionFor("opencode", strict) != "force_ask" {
		t.Fatalf("opencode strict decision = %q, want force_ask", decisionFor("opencode", strict))
	}
	headlessAsk := Result{
		Event:          event.PreToolUse,
		PermissionMode: "bypassPermissions",
		Permission:     event.PermissionDecision{Verdict: event.VerdictAsk, Reason: "guard"},
	}
	if decisionFor("opencode", headlessAsk) != "deny" {
		t.Fatalf("opencode bypassPermissions ask = %q, want deny", decisionFor("opencode", headlessAsk))
	}
	rewrite := Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAllow}, UpdatedInput: map[string]any{"command": "rtk ls"}}
	raw, err := RenderFor("codex", rewrite)
	if err != nil || !reflect.DeepEqual(decodeJSONMap(t, raw)["hookSpecificOutput"].(map[string]any)["permissionDecision"], "allow") {
		t.Fatalf("codex rewrite reply = %s, err=%v", raw, err)
	}
}

func TestRenderForCopilotWireShape(t *testing.T) {
	if raw, err := RenderFor("copilot", Result{Event: event.PreToolUse, Permission: event.PermissionDecision{Verdict: event.VerdictAllow}}); err != nil || len(raw) != 0 {
		t.Fatalf("copilot fallthrough allow = (%s, %v), want silent", raw, err)
	}
	raw, err := RenderFor("copilot", Result{
		Event:             event.PreToolUse,
		Permission:        event.PermissionDecision{Verdict: event.VerdictAsk, Reason: "guard"},
		AdditionalContext: "hint",
	})
	if err != nil {
		t.Fatalf("RenderFor(copilot): %v", err)
	}
	got := decodeJSONMap(t, raw)
	want := map[string]any{"permissionDecision": "ask", "permissionDecisionReason": "guard", "additionalContext": "hint"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("copilot wire = %#v, want %#v", got, want)
	}
}

func decodeJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}
