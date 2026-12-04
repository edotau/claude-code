package mask

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/redact"
)

func TestLocalMaskPreservesNativeScalarTypes(t *testing.T) {
	const secret = "opaque-hook-fixture-445566"
	input := map[string]any{
		"text": "before " + secret + " after", "int": 7, "float": 1.25, "bool": true, "null": nil,
		"nested": []any{secret, 0, float64(0), false, nil, map[string]any{"text": secret}},
	}
	want := map[string]any{
		"text": "before [REDACTED] after", "int": 7, "float": 1.25, "bool": true, "null": nil,
		"nested": []any{"[REDACTED]", 0, float64(0), false, nil, map[string]any{"text": "[REDACTED]"}},
	}
	h := &handler{scrubber: redact.NewScrubber(secret), timeout: time.Millisecond}
	m := h.newMasker(context.Background())
	defer m.cancel()
	got, count := m.maskStructured(input)
	if count != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("local mask changed native scalar types or missed strings: %#v (hits=%d)", got, count)
	}
	if input["text"] != "before "+secret+" after" || input["nested"].([]any)[0] != secret {
		t.Fatal("masking mutated the caller's response")
	}
	decision, err := h.Handle(context.Background(), event.HookInput{Event: event.PostToolUse, ToolResponse: input})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal([]byte(decision.MaskedOutput), &wire); err != nil {
		t.Fatal(err)
	}
	// JSON decoding changes int to float64, never to a string.
	want["int"] = float64(7)
	want["nested"].([]any)[1] = float64(0)
	if !reflect.DeepEqual(wire, want) || decision.Action != event.ActionNotify {
		t.Fatalf("public output lost JSON types: %#v, action=%s", wire, decision.Action)
	}
}

func TestHandleKeepsLocalMaskWhenSocketUnavailable(t *testing.T) {
	const secret = "opaque-hook-fixture-445566"
	state := t.TempDir()
	unreachable := filepath.Join(state, "not-a-socket")
	if err := os.WriteFile(unreachable, []byte("ordinary file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, socket := range []string{filepath.Join(state, "mask.sock"), unreachable} {
		t.Run(filepath.Base(socket), func(t *testing.T) {
			h := New(Options{StateDir: state, SockPath: socket, Timeout: 5 * time.Millisecond, Values: []string{secret}})
			for _, input := range []event.HookInput{
				{Event: event.PostToolUse, ToolResponse: "before " + secret + " after"},
				{Event: event.Stop, Raw: []byte(`{"last_assistant_message":"before ` + secret + ` after"}`)},
			} {
				decision, err := h.Handle(context.Background(), input)
				if err != nil {
					t.Fatalf("%s must fail open: %v", input.Event, err)
				}
				if decision.MaskedOutput != "before [REDACTED] after" || decision.Action != event.ActionNotify {
					t.Fatalf("%s lost local fallback: %+v", input.Event, decision)
				}
				if strings.Contains(decision.SystemMessage, secret) || decision.SystemMessage == "" {
					t.Fatal("notification must be nonempty and contain no registered secret")
				}
			}
		})
	}
}
