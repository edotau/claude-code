package spawn_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/spawn"
)

func TestSpawnDispatchContextAndRecall(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := spawn.New(spawn.Options{
		Logger: logger,
		Recall: func(context.Context, event.HookInput) (string, error) {
			return "decision: keep hooks advisory", nil
		},
	})
	if h.Name() != "spawn" || len(h.Events()) != 3 {
		t.Fatalf("handler metadata = (%q, %d events), want (spawn, 3)", h.Name(), len(h.Events()))
	}
	ctx := context.Background()

	dec, err := h.Handle(ctx, event.HookInput{Event: event.SubagentStart, SessionID: "s1"})
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "decision: keep hooks advisory") {
		t.Fatalf("SubagentStart recall = %+v, %v; want context with recall text", dec, err)
	}
	// Oversized recall is truncated with an ellipsis; recall errors degrade to an advisory note.
	long := spawn.New(spawn.Options{Logger: logger, Recall: func(context.Context, event.HookInput) (string, error) {
		return strings.Repeat("a", 1500), nil
	}})
	dec, err = long.Handle(ctx, event.HookInput{Event: event.SubagentStart})
	if err != nil || dec.Action != event.ActionContext || !strings.HasSuffix(dec.AdditionalContext, "…") {
		t.Fatalf("truncated recall = %+v, %v; want trailing ellipsis", dec, err)
	}
	failing := spawn.New(spawn.Options{Logger: logger, Recall: func(context.Context, event.HookInput) (string, error) {
		return "", errors.New("store offline")
	}})
	dec, err = failing.Handle(ctx, event.HookInput{Event: event.SubagentStart})
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "unavailable") {
		t.Fatalf("failed recall = %+v, %v; want advisory fallback", dec, err)
	}
	if dec, err := h.Handle(ctx, event.HookInput{Event: event.PreToolUse}); err != nil || dec.Action != event.ActionAllow {
		t.Fatalf("unhandled event = %+v, %v; want allow", dec, err)
	}
}

// payload decodes a hook payload the way .hookd does, so the typed fields are filled from real bytes.
func payload(t *testing.T, ev event.HookEvent, raw string) event.HookInput {
	t.Helper()
	var in event.HookInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	in.Event = ev
	return in
}

func TestSpawnHandbackFooterValidation(t *testing.T) {
	h := spawn.New(spawn.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()

	valid := []event.HookInput{
		payload(t, event.Stop, `{"last_assistant_message":"Completed task.\nUNFIXED: none"}`),
		payload(t, event.SubagentStop, `{"lastAssistantMessage":"Completed task.\nUNFIXED: follow-up item"}`),
	}
	for _, in := range valid {
		dec, err := h.Handle(ctx, in)
		if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
			t.Fatalf("valid handback(%s) = %+v, %v; want silent allow", in.Event, dec, err)
		}
	}
	invalid := []string{
		`{}`,
		`{"last_assistant_message":"Done without footer."}`,
		`{"last_assistant_message":"Done.\nUNFIXED:   "}`,
		`{"last_assistant_message":"UNFIXED: none\nTrailing line."}`,
		`{"last_assistant_message":"UNFIXED: a\nUNFIXED: b"}`,
	}
	for _, raw := range invalid {
		dec, err := h.Handle(ctx, payload(t, event.SubagentStop, raw))
		if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "UNFIXED:") {
			t.Fatalf("invalid handback(%s) = %+v, %v; want advisory mentioning UNFIXED:", raw, dec, err)
		}
	}
}

// TestSpawnHandbackSchema checks the last JSON object of a hand-back against the Handback type.
func TestSpawnHandbackSchema(t *testing.T) {
	h := spawn.New(spawn.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	object := `{"status":"DONE","summary":"s","files":["a.go"],"verify":["go vet -> 0"],"unfixed":[],` +
		`"changes":[{"file":"a.go","line":3,"what":"w"}],"subtree_index":[{"path":"internal/x","summary":"s"}]}`
	cases := []struct{ name, message, want string }{
		{"prose only", "All good.\nUNFIXED: none", ""},
		{"full object", "Done.\n" + object + "\nUNFIXED: none", ""},
		{"brace in prose is not an object", "{not json\nUNFIXED: none", ""},
		{"pretty-printed object", "{\n  \"status\": \"DONE\",\n  \"summary\": \"s\",\n  \"unfixed\": [],\n" +
			"  \"changes\": [\n    {\n      \"file\": \"a.go\",\n      \"what\": \"w\"\n    }\n  ]\n}\nUNFIXED: none", ""},
		{"quoted object then prose", `{"example":1}` + "\nExplanation of the example.\nUNFIXED: none", ""},
		{"fenced object", "```json\n" + object + "\n```\nUNFIXED: none", ""},
		{"quoted object before the hand-back", `{"note":"example"}` + "\n" + object + "\nUNFIXED: none", ""},
		{"unknown status", `{"status":"FINISHED","summary":"s","unfixed":[]}` + "\nUNFIXED: none", "FINISHED"},
		{"unknown field", `{"status":"DONE","summary":"s","unfixed":[],"files_changed":[]}` + "\nUNFIXED: none", "files_changed"},
	}
	for _, tc := range cases {
		raw, _ := json.Marshal(map[string]string{"last_assistant_message": tc.message})
		dec, err := h.Handle(context.Background(), payload(t, event.SubagentStop, string(raw)))
		if err != nil || !strings.Contains(dec.AdditionalContext, tc.want) || (tc.want == "") != (dec.AdditionalContext == "") {
			t.Errorf("%s: advisory = %q (%v), want it to mention %q", tc.name, dec.AdditionalContext, err, tc.want)
		}
	}
	// A session's own Stop is not a hand-back: the same bad object stays silent there.
	raw, _ := json.Marshal(map[string]string{"last_assistant_message": `{"status":"FINISHED"}` + "\nUNFIXED: none"})
	if dec, _ := h.Handle(context.Background(), payload(t, event.Stop, string(raw))); dec.AdditionalContext != "" {
		t.Errorf("Stop got a schema advisory: %q", dec.AdditionalContext)
	}
}
