package exec

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type scriptDriver struct {
	answers []string
	prompts []string
	session string
}

func (d *scriptDriver) Agent() route.AgentID                    { return route.AgentClaude }
func (d *scriptDriver) Runners() []route.Runner                 { return []route.Runner{route.RunnerCLI} }
func (d *scriptDriver) Abilities() []subagents.AbilityRow       { return nil }
func (d *scriptDriver) Version(context.Context) (string, error) { return "test", nil }

func (d *scriptDriver) Start(_ context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	i := len(d.prompts)
	d.prompts = append(d.prompts, spec.Prompt)
	ans := ""
	if i < len(d.answers) {
		ans = d.answers[i]
	}
	ch := make(chan subagents.StreamMsg, 2)
	if d.session != "" {
		ch <- subagents.StreamMsg{Kind: subagents.StreamStatus, SessionID: d.session}
	}
	ch <- subagents.StreamMsg{Kind: subagents.StreamText, Text: ans}
	close(ch)
	return &scriptHandle{events: ch, answer: ans}, nil
}

type scriptHandle struct {
	events chan subagents.StreamMsg
	answer string
}

func (h *scriptHandle) Events() <-chan subagents.StreamMsg { return h.events }
func (h *scriptHandle) Steer(context.Context, string) error {
	return nil
}
func (h *scriptHandle) Cancel(context.Context, status.CancelPhase) error { return nil }
func (h *scriptHandle) Close() error                                     { return nil }
func (h *scriptHandle) Wait(context.Context) (subagents.Completion, error) {
	return subagents.Completion{Status: status.DispatchOK, Answer: h.answer}, nil
}

type singleDrivers struct{ d subagents.Driver }

func (s singleDrivers) Lookup(route.AgentID, route.Runner) (subagents.Driver, bool) { return s.d, true }

func TestSupervisorSchemaRepairAndSessionIndex(t *testing.T) {
	schema := []byte(`{"type":"object","required":["status","summary","unfixed"],"properties":{"status":{"type":"string"},"summary":{"type":"string"},"unfixed":{"type":"array","items":{"type":"string"}}}}`)
	dir := t.TempDir()
	drv := &scriptDriver{
		session: "sess-abc-123",
		answers: []string{
			"not valid json at all",
			`{"status":"DONE","summary":"repaired","unfixed":[]}`,
		},
	}
	sup := New(dir, singleDrivers{d: drv}, nil)
	hop := route.Resolved{Agent: route.AgentClaude, Runner: route.RunnerCLI}
	spec := subagents.LaunchSpec{
		Trace:        subagents.Trace{Dispatch: ids.DispatchID("20261207T120000.000-claude")},
		Prompt:       "do the thing",
		OutputSchema: schema,
	}
	res, err := sup.Run(context.Background(), spec, []route.Resolved{hop})
	if err != nil {
		t.Fatalf("Run io err: %v", err)
	}
	if res.Completion.Status != status.DispatchOK {
		t.Fatalf("status = %s, want ok (err=%q)", res.Completion.Status, res.Completion.Error)
	}
	if len(drv.prompts) != 2 || !strings.Contains(drv.prompts[1], "does not match the required schema") ||
		!strings.Contains(drv.prompts[1], "not valid json at all") || strings.Contains(drv.prompts[1], "do the thing") {
		t.Fatalf("expected 1 repair retry, got %d prompts", len(drv.prompts))
	}
	if res.Completion.Handback == nil || res.Completion.Handback.Summary != "repaired" {
		t.Fatalf("unexpected handback: %+v", res.Completion.Handback)
	}
	if !json.Valid(res.Completion.Structured) {
		t.Fatalf("expected valid Structured JSON, got %q", res.Completion.Structured)
	}
	rawIdx, err := os.ReadFile(filepath.Join(dir, SessionIndexName))
	if err != nil {
		t.Fatalf("read session index: %v", err)
	}
	if !strings.Contains(string(rawIdx), `"session":"sess-abc-123"`) || !strings.Contains(string(rawIdx), string(spec.Trace.Dispatch)) {
		t.Fatalf("session index missing link: %s", rawIdx)
	}
}

func TestSupervisorSchemaFailsAfterOneRepair(t *testing.T) {
	schema := []byte(`{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`)
	dir := t.TempDir()
	drv := &scriptDriver{answers: []string{"bad 1", "still bad 2", `{"answer":"never reached"}`}}
	sup := New(dir, singleDrivers{d: drv}, nil)
	hop := route.Resolved{Agent: route.AgentClaude, Runner: route.RunnerCLI}
	spec := subagents.LaunchSpec{
		Trace:        subagents.Trace{Dispatch: ids.DispatchID("20261207T120001.000-claude")},
		Prompt:       "do it",
		OutputSchema: schema,
	}
	res, err := sup.Run(context.Background(), spec, []route.Resolved{hop})
	if err != nil {
		t.Fatalf("Run io err: %v", err)
	}
	if res.Completion.Status != status.DispatchFailed || res.Completion.ErrorKind != status.ErrSchema {
		t.Fatalf("got status=%s kind=%s, want failed/schema", res.Completion.Status, res.Completion.ErrorKind)
	}
	if len(drv.prompts) != 2 {
		t.Fatalf("expected exactly 2 attempts (initial + 1 repair), got %d", len(drv.prompts))
	}
}
