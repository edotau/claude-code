package proxybuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/proxy/msg"
)

type stubSearcher func(ctx context.Context, query string, limit int) ([]Hit, error)

func (f stubSearcher) Search(ctx context.Context, query string, limit int) ([]Hit, error) {
	return f(ctx, query, limit)
}

func TestRewriteCallsAndContinue(t *testing.T) {
	var nilInt *Interceptor
	if NewInterceptor(nil) != nil {
		t.Fatal("NewInterceptor(nil) should return nil")
	}
	baseReq := msg.Request{
		Tools:    []msg.ToolDef{{Name: "calc"}, {Name: SearchToolName}},
		Messages: []msg.Message{{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}}},
	}
	if _, ok := nilInt.Rewrite(baseReq); ok {
		t.Fatal("nil Interceptor.Rewrite should report false")
	}
	ic := NewInterceptor(stubSearcher(func(context.Context, string, int) ([]Hit, error) { return nil, nil }))
	if _, ok := ic.Rewrite(msg.Request{Tools: []msg.ToolDef{{Name: "calc"}}}); ok {
		t.Fatal("Rewrite should report false without web_search")
	}
	rewritten, ok := ic.Rewrite(baseReq)
	if !ok || len(rewritten.Tools) != 2 || len(rewritten.Tools[1].InputSchema) == 0 || len(baseReq.Tools[1].InputSchema) != 0 {
		t.Fatalf("Rewrite did not immutably replace search tool: %+v", rewritten.Tools)
	}
	resp := msg.Response{Parts: []msg.ContentPart{
		{Kind: msg.PartText, Text: "look"},
		{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: SearchToolName},
		{Kind: msg.PartToolCall, ToolCallID: "c2", ToolName: "calc"},
		{Kind: msg.PartToolCall, ToolCallID: "c3", ToolName: SearchToolName},
	}}
	calls := Calls(resp)
	if len(calls) != 2 || calls[0].ToolCallID != "c1" || calls[1].ToolCallID != "c3" {
		t.Fatalf("Calls returned unexpected parts: %+v", calls)
	}
	next := Continue(baseReq, resp, []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "c1"}})
	if len(baseReq.Messages) != 1 || len(next.Messages) != 3 || next.Messages[1].Role != msg.RoleAssistant || next.Messages[2].Role != msg.RoleTool {
		t.Fatalf("Continue did not append assistant+tool immutably: orig=%d next=%d", len(baseReq.Messages), len(next.Messages))
	}
}

func TestRunSearchAndBudget(t *testing.T) {
	var hits []Hit
	var searchErr error
	called := 0
	ic := NewInterceptor(stubSearcher(func(_ context.Context, _ string, _ int) ([]Hit, error) {
		called++
		return hits, searchErr
	}))
	call := func(raw string) msg.ContentPart {
		return msg.ContentPart{Kind: msg.PartToolCall, ToolCallID: "id1", ToolName: SearchToolName, Arguments: json.RawMessage(raw)}
	}
	budget := &Budget{MaxUses: 1}
	// Invalid and overlong queries fail without charging Uses or invoking the backend.
	if part, r := ic.Run(context.Background(), call(`{"query":"   "}`), budget); !part.IsError || r.Outcome != OutcomeError || r.Code != CodeInvalidInput || budget.Uses != 0 {
		t.Fatalf("blank query: part=%+v round=%+v uses=%d", part, r, budget.Uses)
	}
	longQ := `{"query":"` + strings.Repeat("a", MaxQueryLength+1) + `"}`
	if part, r := ic.Run(context.Background(), call(longQ), budget); !part.IsError || r.Code != CodeQueryTooLong || called != 0 {
		t.Fatalf("overlong query: part=%+v round=%+v called=%d", part, r, called)
	}
	// Backend errors map to error codes and never charge Uses.
	searchErr = ErrRateLimited
	if _, r := ic.Run(context.Background(), call(`{"query":"go"}`), budget); r.Outcome != OutcomeError || r.Code != CodeTooManyRequests || budget.Uses != 0 {
		t.Fatalf("rate limit: round=%+v uses=%d", r, budget.Uses)
	}
	searchErr = errors.New("boom")
	if _, r := ic.Run(context.Background(), call(`{"query":"go"}`), budget); r.Outcome != OutcomeError || r.Code != CodeUnavailable || budget.Uses != 0 {
		t.Fatalf("unavailable: round=%+v uses=%d", r, budget.Uses)
	}
	// Successful search caps hits to MaxResults and charges Uses; next call hits MaxUses.
	searchErr = nil
	hits = make([]Hit, MaxResults+2)
	part, r := ic.Run(context.Background(), call(`{"query":" go "}`), budget)
	if part.IsError || r.Outcome != OutcomeOK || r.Hits != MaxResults || budget.Uses != 1 {
		t.Fatalf("ok search: part=%+v round=%+v uses=%d", part, r, budget.Uses)
	}
	if part, r := ic.Run(context.Background(), call(`{"query":"again"}`), budget); !part.IsError || r.Outcome != OutcomeLimit || r.Code != CodeMaxUses {
		t.Fatalf("budget limit: part=%+v round=%+v", part, r)
	}
}
