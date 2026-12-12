package rewrite_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func setupAgentsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	agents := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agents, "claude.md"), []byte("---\nname: claude\nmodel: sonnet\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNormalizeSubagentTypeAndHandleAgent(t *testing.T) {
	cfg := setupAgentsDir(t)
	state := t.TempDir()
	h := rewrite.New(rewrite.Options{ConfigDir: cfg, StateDir: state})
	ctx := context.Background()

	cases := []struct {
		name      string
		sub       string
		mode      string
		wantAct   event.HookAction
		wantSub   string
		wantNotes string
	}{
		{"omitted normalizes to claude", "", "", event.ActionRewrite, "claude", ""},
		{"general-purpose normalizes to claude", "general-purpose", "", event.ActionRewrite, "claude", ""},
		{"fork stays untouched", "fork", "", event.ActionRewrite, "", ""},
		{"explicit codex stays untouched", "codex", "", event.ActionRewrite, "", ""},
		{"auto mode advises instead of rewriting", "general-purpose", "auto", event.ActionContext, "", `subagent_type "claude"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := event.HookInput{
				Event:          event.PreToolUse,
				ToolName:       "Agent",
				PermissionMode: tc.mode,
				ToolInput:      map[string]any{"subagent_type": tc.sub, "description": "inspect proxy", "prompt": "inspect proxy"},
			}
			dec, err := h.Handle(ctx, in)
			if err != nil || dec.Action != tc.wantAct {
				t.Fatalf("Handle() = (%+v, %v), want action %s", dec, err, tc.wantAct)
			}
			gotSub, _ := dec.UpdatedInput["subagent_type"].(string)
			if gotSub != tc.wantSub {
				t.Fatalf("UpdatedInput[subagent_type] = %q, want %q", gotSub, tc.wantSub)
			}
			if tc.wantNotes != "" && !strings.Contains(dec.AdditionalContext, tc.wantNotes) {
				t.Fatalf("AdditionalContext = %q, want substring %q", dec.AdditionalContext, tc.wantNotes)
			}
		})
	}
}

func TestHandleAgentJevRosterAdvisory(t *testing.T) {
	// A Databricks-routed host session sets these; they would re-prefix the label and turn context into rewrite.
	for _, k := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL"} {
		t.Setenv(k, "")
	}
	cfg := setupAgentsDir(t)
	state := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jev.Response{Answers: map[string]jev.Answer{
			"agent_type":       {Choice: "codex", Probabilities: map[string]float64{"codex": 0.88, "claude": 0.08}},
			"needs_specialist": {Noul: 0.92},
		}})
	}))
	defer srv.Close()
	if _, err := proc.WriteJevOptIn(state, true, srv.URL, []string{"agent-routing"}); err != nil {
		t.Fatalf("WriteJevOptIn: %v", err)
	}
	h := rewrite.New(rewrite.Options{ConfigDir: cfg, StateDir: state})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:     event.PreToolUse,
		ToolName:  "Agent",
		ToolInput: map[string]any{"subagent_type": "claude", "description": "claude-sonnet-5-5: review diff", "prompt": "Review internal/gateway diff for race conditions"},
	})
	if err != nil || dec.Action != event.ActionContext {
		t.Fatalf("Handle(advisory) = (%+v, %v), want ActionContext", dec, err)
	}
	if !strings.Contains(dec.AdditionalContext, `agents/codex.md`) {
		t.Fatalf("AdditionalContext = %q, want codex advisory", dec.AdditionalContext)
	}
}

func TestRewriteAgentDescriptionRosterAndCaseInsensitiveLookup(t *testing.T) {
	cfg := setupAgentsDir(t)
	for name, body := range map[string]string{
		"Explore.md": "---\nname: Explore\nmodel: haiku\n---\nbody\n",
		"Plan.md":    "---\nname: Plan\nmodel: inherit\n---\nbody\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg, "agents", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dbxEnv := func(k string) string {
		vals := map[string]string{
			"ANTHROPIC_MODEL":                "databricks-claude-opus-5-5",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "databricks-claude-haiku-5-5",
			"ANTHROPIC_DEFAULT_SONNET_MODEL": "databricks-claude-sonnet-5-5",
			"ANTHROPIC_DEFAULT_OPUS_MODEL":   "databricks-claude-opus-5-5",
		}
		return vals[k]
	}
	cases := []struct{ name, sub, desc, wantServed, wantPrefix string }{
		{"Explore lowercase resolves Explore.md haiku", "explore", "scan repo", "databricks-claude-haiku-5-5", "databricks-claude-haiku-5-5: scan repo"},
		{"Plan inherits host opus", "plan", "draft waves", "databricks-claude-opus-5-5", "databricks-claude-opus-5-5: draft waves"},
		{"claude resolves sonnet", "claude", "fix label", "databricks-claude-sonnet-5-5", "databricks-claude-sonnet-5-5: fix label"},
		{"already prefixed returns unchanged", "Explore", "databricks-claude-haiku-5-5: scan repo", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := event.HookInput{
				Event: event.PreToolUse, ToolName: "Agent",
				ToolInput: map[string]any{"subagent_type": tc.sub, "description": tc.desc},
			}
			got, served, ok := rewrite.RewriteAgentDescription(in, cfg, dbxEnv)
			if tc.wantServed == "" {
				if ok || served != "" {
					t.Fatalf("RewriteAgentDescription = (%q, %q, %t), want no-op", got, served, ok)
				}
				return
			}
			if !ok || served != tc.wantServed || got != tc.wantPrefix {
				t.Fatalf("RewriteAgentDescription = (%q, %q, %t), want (%q, %q, true)", got, served, ok, tc.wantPrefix, tc.wantServed)
			}
		})
	}
}
