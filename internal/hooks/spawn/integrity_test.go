package spawn_test

import (
	"context"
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

func TestSpawnHandbackFooterValidation(t *testing.T) {
	h := spawn.New(spawn.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()

	valid := []event.HookInput{
		{Event: event.Stop, Raw: []byte(`{"last_assistant_message":"Completed task.\nUNFIXED: none"}`)},
		{Event: event.SubagentStop, Raw: []byte(`{"lastAssistantMessage":"Completed task.\nUNFIXED: follow-up item"}`)},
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
		dec, err := h.Handle(ctx, event.HookInput{Event: event.SubagentStop, Raw: []byte(raw)})
		if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "UNFIXED:") {
			t.Fatalf("invalid handback(%s) = %+v, %v; want advisory mentioning UNFIXED:", raw, dec, err)
		}
	}
}
