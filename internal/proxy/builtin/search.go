// Package proxybuiltin runs the tools the proxy executes itself; backends are injected so proxy never imports tools.
package proxybuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/proxy/msg"
)

// Bounds carried at today's values (D11): rounds per call, results per search, query length.
const (
	MaxRounds      = 10
	MaxResults     = 5
	MaxQueryLength = 500
	// SearchToolName is the wire name the client declares and the model calls.
	SearchToolName = "web_search"
)

// Outcome is how one round ended.
type Outcome string

// Round outcomes.
const (
	OutcomeOK    Outcome = "ok"
	OutcomeError Outcome = "error" // the backend failed; the round is not charged against max uses
	OutcomeLimit Outcome = "limit" // max uses reached
)

// Error codes the model receives in a failed tool result.
const (
	CodeTooManyRequests = "too_many_requests"
	CodeInvalidInput    = "invalid_tool_input"
	CodeMaxUses         = "max_uses_exceeded"
	CodeQueryTooLong    = "query_too_long"
	CodeUnavailable     = "unavailable"
)

// ErrRateLimited lets a backend report a 429 so the model is told too_many_requests.
var ErrRateLimited = errors.New("proxybuiltin: search backend rate limited")

// Hit is one search result.
type Hit struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

// Searcher is the injected backend; the CLI wires the tools layer's web search into it.
type Searcher interface {
	Search(ctx context.Context, query string, limit int) ([]Hit, error)
}

// Round is one server-side tool round; it is content-free (no query, no hits text).
type Round struct {
	N       int     `json:"n"`
	Tool    string  `json:"tool"`
	CallID  string  `json:"call_id"`
	Outcome Outcome `json:"outcome"`
	Code    string  `json:"code,omitempty"`
	Hits    int     `json:"hits"`
	MS      int64   `json:"ms"`
}

// Budget counts the rounds and charged uses of one call; MaxUses 0 means only MaxRounds applies.
type Budget struct {
	MaxUses int
	Rounds  int
	Uses    int
}

// Interceptor rewrites the client's search tool into a function the proxy answers.
type Interceptor struct {
	search Searcher
	now    func() time.Time
}

// NewInterceptor returns nil when no backend is configured, so callers can skip interception entirely.
func NewInterceptor(s Searcher) *Interceptor {
	if s == nil {
		return nil
	}
	return &Interceptor{search: s, now: time.Now}
}

var searchSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)

// Rewrite replaces the declared search tool with a plain function tool; false means the request has none.
func (i *Interceptor) Rewrite(req msg.Request) (msg.Request, bool) {
	if i == nil {
		return req, false
	}
	found := false
	tools := make([]msg.ToolDef, 0, len(req.Tools))
	for _, t := range req.Tools {
		if t.Name == SearchToolName {
			found = true
			t = msg.ToolDef{Name: SearchToolName, Description: "Search the web; returns titles, URLs and snippets.",
				InputSchema: searchSchema}
		}
		tools = append(tools, t)
	}
	req.Tools = tools
	return req, found
}

// Calls returns the search tool calls in a response, in order.
func Calls(resp msg.Response) []msg.ContentPart {
	var out []msg.ContentPart
	for _, p := range resp.Parts {
		if p.Kind == msg.PartToolCall && p.ToolName == SearchToolName {
			out = append(out, p)
		}
	}
	return out
}

// Run answers one tool call with a tool_result part; failures become an error result, never a Go error.
func (i *Interceptor) Run(ctx context.Context, call msg.ContentPart, b *Budget) (msg.ContentPart, Round) {
	start := i.now()
	b.Rounds++
	round := Round{N: b.Rounds, Tool: SearchToolName, CallID: call.ToolCallID, Outcome: OutcomeOK}
	finish := func(part msg.ContentPart) (msg.ContentPart, Round) {
		round.MS = i.now().Sub(start).Milliseconds()
		return part, round
	}
	if b.Rounds > MaxRounds || (b.MaxUses > 0 && b.Uses >= b.MaxUses) {
		round.Outcome, round.Code = OutcomeLimit, CodeMaxUses
		return finish(errorResult(call, CodeMaxUses))
	}
	query, code := queryOf(call.Arguments)
	if code != "" {
		round.Outcome, round.Code = OutcomeError, code
		return finish(errorResult(call, code))
	}
	hits, err := i.search.Search(ctx, query, MaxResults)
	if err != nil {
		round.Outcome, round.Code = OutcomeError, CodeUnavailable
		if errors.Is(err, ErrRateLimited) {
			round.Code = CodeTooManyRequests
		}
		return finish(errorResult(call, round.Code))
	}
	b.Uses++
	if len(hits) > MaxResults {
		hits = hits[:MaxResults]
	}
	round.Hits = len(hits)
	return finish(hitsResult(call, hits))
}

func queryOf(args json.RawMessage) (string, string) {
	var in struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(args, &in) != nil || strings.TrimSpace(in.Query) == "" {
		return "", CodeInvalidInput
	}
	if utf8.RuneCountInString(in.Query) > MaxQueryLength {
		return "", CodeQueryTooLong
	}
	return strings.TrimSpace(in.Query), ""
}

func hitsResult(call msg.ContentPart, hits []Hit) msg.ContentPart {
	if hits == nil {
		hits = []Hit{}
	}
	data, err := json.Marshal(hits)
	if err != nil {
		return errorResult(call, CodeUnavailable)
	}
	return msg.ContentPart{Kind: msg.PartToolResult, ToolCallID: call.ToolCallID, ToolName: call.ToolName,
		Text: string(data)}
}

func errorResult(call msg.ContentPart, code string) msg.ContentPart {
	data, _ := json.Marshal(map[string]string{"error_code": code})
	return msg.ContentPart{Kind: msg.PartToolResult, ToolCallID: call.ToolCallID, ToolName: call.ToolName,
		Text: string(data), IsError: true}
}

// Continue appends the model's turn and the proxy's tool results, forming the next round's request.
func Continue(req msg.Request, resp msg.Response, results []msg.ContentPart) msg.Request {
	msgs := make([]msg.Message, 0, len(req.Messages)+2)
	msgs = append(msgs, req.Messages...)
	msgs = append(msgs, msg.Message{Role: msg.RoleAssistant, Parts: resp.Parts})
	msgs = append(msgs, msg.Message{Role: msg.RoleTool, Parts: results})
	req.Messages = msgs
	return req
}
