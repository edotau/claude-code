package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/tokenledger"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestAnthropicSearchWire(t *testing.T) {
	body := `{"model":"x","stream":true,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":2}],` +
		`"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web_search","input":{}},` +
		`{"type":"web_search_tool_result","tool_use_id":"s1","content":[{"title":"T","url":"https://e.com","encrypted_content":"S"}]}]}]}`
	out, stream, err := anthropicSearchBody([]byte(body), "databricks-claude-sonnet-5-5")
	if err != nil || !stream {
		t.Fatalf("body: stream=%v err=%v", stream, err)
	}
	s := string(out)
	for _, bad := range []string{`"stream"`, "web_search_20250305", "server_tool_use", "web_search_tool_result"} {
		if strings.Contains(s, bad) {
			t.Errorf("body still has %s: %s", bad, s)
		}
	}
	if !strings.Contains(s, "input_schema") || !strings.Contains(s, "https://e.com") {
		t.Errorf("tool or flattened results missing: %s", s)
	}
}

func TestAnthropicAsChat(t *testing.T) {
	chat, content, err := anthropicAsChat([]byte(`{"content":[{"type":"tool_use","id":"tu1","name":"web_search","input":{"query":"q"}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`))
	if err != nil || !strings.Contains(string(content), "tu1") {
		t.Fatalf("chat: %v %s", err, content)
	}
	reply, err := translate.ParseReply(chat)
	if err != nil || len(reply.Calls) != 1 || reply.Calls[0].SearchQuery() != "q" {
		t.Fatalf("reply: %+v %v", reply, err)
	}
}

func TestAnthropicAdvisorWire(t *testing.T) {
	body := `{"model":"x","tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-fable-5-2","max_uses":2}],` +
		`"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"advisor","input":{}},` +
		`{"type":"advisor_tool_result","tool_use_id":"s1","content":{"type":"advisor_result","text":"plan A"}},` +
		`{"type":"advisor_tool_result","tool_use_id":"s2","content":{"type":"advisor_redacted_result","encrypted_content":"x"}},` +
		`{"type":"advisor_tool_result","tool_use_id":"s3","content":{"type":"advisor_tool_result_error","error_code":"unavailable"}}]}]}`
	out, _, err := anthropicSearchBody([]byte(body), "databricks-claude-sonnet-5-5")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, bad := range []string{"advisor_20260301", "server_tool_use", "advisor_tool_result", "unavailable"} {
		if strings.Contains(s, bad) {
			t.Errorf("body still has %s: %s", bad, s)
		}
	}
	for _, want := range []string{`"input_schema"`, `Advisor:\nplan A`, "earlier advice, not readable here"} {
		if !strings.Contains(s, want) {
			t.Errorf("body lacks %s: %s", want, s)
		}
	}
}

func TestSplitSearchesBridgesOnlyOfferedTools(t *testing.T) {
	calls := []translate.Call{{Name: "advisor"}, {Name: "web_search"}, {Name: "Bash"}}
	searches, advice, others := splitSearches(searchJob{adv: &translate.Advisor{}}, calls)
	if len(searches) != 0 || len(advice) != 1 || len(others) != 2 {
		t.Errorf("split: %d searches, %d advice, %d others", len(searches), len(advice), len(others))
	}
}

func TestAnthropicSearchJobJointRouting(t *testing.T) {
	p := &providers.Provider{Name: "d", Preset: providers.PresetDatabricks, Routes: map[string]string{providers.ProtocolOpenAI: "/o"}}
	tgt := providers.Target{Provider: p, Model: "m"}
	both := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"},{"type":"advisor_20260301","name":"advisor"}]}`)
	search := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	clash := []byte(`{"tools":[{"type":"advisor_20260301","name":"advisor"},{"name":"advisor","input_schema":{}}]}`)
	r := &Router{}
	if job, ok := r.anthropicSearchJob(tgt, both, "/a", "m", false); !ok || job.ws == nil || job.adv == nil {
		t.Errorf("joint request not bridged: %+v %v", job, ok)
	}
	if _, ok := r.anthropicSearchJob(tgt, search, "/a", "m", false); ok {
		t.Error("search-only request left the chat diversion")
	}
	if _, ok := r.anthropicSearchJob(tgt, clash, "/a", "m", false); ok {
		t.Error("advisor bridged beside a client tool of the same name")
	}
}

func TestSearchStepNativePassthrough(t *testing.T) {
	wire := &anthropicWire{stop: "pause_turn",
		reply: json.RawMessage(`[{"type":"thinking","thinking":"t","signature":"s"},{"type":"tool_use","id":"u","name":"Bash","input":{"n":9007199254740993}}]`)}
	ans := &translate.Answer{}
	job := searchJob{wire: wire, ws: &translate.WebSearch{}}
	reply := &translate.Reply{Text: "lossy", Calls: []translate.Call{{ID: "u", Name: "Bash"}}, Finish: "tool_calls"}
	if _, err := (&Router{}).searchStep(nil, job, ans, reply, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	out, err := ans.JSON()
	if err != nil || ans.Stop != "pause_turn" || !strings.Contains(string(out), `"thinking"`) ||
		!strings.Contains(string(out), "9007199254740993") || strings.Contains(string(out), "lossy") {
		t.Errorf("native reply not relayed: stop=%q %s %v", ans.Stop, out, err)
	}
}

func TestSearchStepNativeAfterBridgedRound(t *testing.T) {
	wire := &anthropicWire{stop: "pause_turn", stopSeq: "END", reply: json.RawMessage(`[{"type":"text","text":"later"}]`)}
	ans := &translate.Answer{}
	ans.AddAdvice("plan", "", "")
	job := searchJob{wire: wire, adv: &translate.Advisor{}}
	if _, err := (&Router{}).searchStep(nil, job, ans, &translate.Reply{Text: "lossy", Finish: "stop"}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	out, err := ans.JSON()
	if err != nil || ans.Stop != "pause_turn" || ans.StopSequence != "END" || len(ans.Content) < 2 ||
		!strings.Contains(string(out), `"advisor_tool_result"`) || !strings.Contains(string(out), "later") {
		t.Errorf("native tail after advice lost: stop=%q %s %v", ans.Stop, out, err)
	}
}

type oneRoundWire struct{}

func (oneRoundWire) round(*statusWriter, *http.Request, []byte) (*translate.Reply, bool, error) {
	return &translate.Reply{Calls: []translate.Call{{ID: "c1", Name: "web_search", Args: `{"query":""}`}}, Finish: "tool_calls"}, false, nil
}

func (oneRoundWire) next(body []byte, _ *translate.Reply, _ []translate.ToolResult) ([]byte, error) {
	return body, nil
}

func TestSearchLoopSpendCapStopIsAnnounced(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"default":"up1","routing":{"spendCap":{"dayUSD":0.5}},"providers":{"anthropic":{"up1":`+
		anthropicProvider("http://devhost", "UP1_KEY", `{"opus":"m1"}`)+`}}}`)
	tokenledger.Append(tokenledger.Entry{Ts: time.Now(), Provider: "up1", Model: "m1", CostUSD: 0.75})
	r := newRouter(secret)
	r.log = io.Discard
	p := &providers.Provider{Name: "up1", Auth: providers.Auth{Type: "key"}}
	rec := httptest.NewRecorder()
	in := httptest.NewRequest(http.MethodPost, "/", nil)
	job := searchJob{wire: oneRoundWire{}, ws: &translate.WebSearch{}, t: providers.Target{Provider: p, Model: "m1"}}
	if done, err := r.searchLoop(&statusWriter{ResponseWriter: rec}, in, []byte(`{}`), job); !done || err != nil {
		t.Fatalf("loop: %v %v", done, err)
	}
	if b := rec.Body.String(); !strings.Contains(b, "dayUSD") || !strings.Contains(b, `"end_turn"`) {
		t.Errorf("cap stop is silent: %s", b)
	}
}

func TestFlattenSearchHistoryKeepsMessagesValid(t *testing.T) {
	raw := `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"9007199254740993","content":"x"}]},` +
		`{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}}]},` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","content":[{"type":"server_tool_use","id":"t","name":"tool_search","input":{}}]}]`
	out, err := flattenSearchHistory(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "[]") || !strings.Contains(s, "9007199254740993") || !strings.Contains(s, "tool_search") {
		t.Errorf("history not preserved: %s", s)
	}
	if strings.Contains(s, "web_search") || !strings.Contains(s, "omitted") {
		t.Errorf("emptied turn between same-role turns not held by a placeholder: %s", s)
	}
}

func TestLoopRoundsJointBudget(t *testing.T) {
	ws, adv := &translate.WebSearch{MaxUses: 2}, &translate.Advisor{MaxUses: 3}
	want := searchLimit(ws) + advisorLimit(adv) + 3
	if got := loopRounds(searchJob{ws: ws, adv: adv}); got != want {
		t.Errorf("joint rounds = %d, want %d", got, want)
	}
	if got := loopRounds(searchJob{ws: ws}); got != searchLimit(ws)+2 {
		t.Errorf("search-only rounds = %d", got)
	}
}

func TestRunSearchesFlagsErrors(t *testing.T) {
	calls := []translate.Call{{ID: "1", Name: "web_search", Args: `{"query":""}`}}
	out := (&Router{log: io.Discard}).runSearches(httptest.NewRequest(http.MethodPost, "/", nil), &translate.WebSearch{}, 1,
		&translate.Answer{}, calls)
	if len(out) != 1 || !out[0].IsError {
		t.Errorf("bad-input result not flagged: %+v", out)
	}
}

func TestSearchStepMixedKeepsNativeBlocksAndRunsBridged(t *testing.T) {
	wire := &anthropicWire{stop: "tool_use", reply: json.RawMessage(`[{"type":"thinking","thinking":"t","signature":"sig1"},` +
		`{"type":"tool_use","id":"a1","name":"advisor","input":{}},{"type":"tool_use","id":"w1","name":"web_search","input":{"query":""}},` +
		`{"type":"tool_use","id":"c1","name":"Read","input":{}}]`)}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no real registry: the consultation fails offline
	r := newRouter(secret)
	r.log = io.Discard
	ans := &translate.Answer{}
	job := searchJob{wire: wire, ws: &translate.WebSearch{}, adv: &translate.Advisor{}}
	reply := &translate.Reply{Finish: "tool_calls", Calls: []translate.Call{{ID: "a1", Name: "advisor", Args: "{}"},
		{ID: "w1", Name: "web_search", Args: `{"query":""}`}, {ID: "c1", Name: "Read", Args: "{}"}}}
	if _, err := r.searchStep(httptest.NewRequest(http.MethodPost, "/", nil), job, ans, reply, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, b := range ans.Content {
		types = append(types, b["type"].(string))
	}
	want := "thinking,server_tool_use,advisor_tool_result,server_tool_use,web_search_tool_result,tool_use"
	if got := strings.Join(types, ","); got != want || ans.Content[0]["signature"] != "sig1" || ans.Stop != "tool_use" {
		t.Errorf("mixed reply blocks %s stop %q, want %s with the signature kept", got, ans.Stop, want)
	}
}

type spentWire struct{ rounds int }

func (s *spentWire) round(*statusWriter, *http.Request, []byte) (*translate.Reply, bool, error) {
	s.rounds++
	if s.rounds == 2 {
		return nil, false, &fallbackError{error: errors.New("503 Service Unavailable"), status: 503}
	}
	return &translate.Reply{Calls: []translate.Call{{ID: "c1", Name: "web_search", Args: `{"query":""}`}}, Finish: "tool_calls"}, false, nil
}

func (*spentWire) next(body []byte, _ *translate.Reply, _ []translate.ToolResult) ([]byte, error) {
	return body, nil
}

func TestFailSpentGuard(t *testing.T) {
	r := newRouter(secret)
	r.log = io.Discard
	p := providers.Target{Provider: &providers.Provider{Name: "up1"}, Model: "m1"}
	fail := &fallbackError{error: errors.New("503 Service Unavailable"), status: 503}
	for _, tc := range []struct {
		name  string
		ans   translate.Answer
		spent bool
	}{
		{"nothing run", translate.Answer{}, false},
		{"search ran", translate.Answer{Searches: 1}, true},
		{"billed advisor attempt", translate.Answer{Advices: 1}, true},
	} {
		rec := httptest.NewRecorder()
		done, err := r.failSpent(&statusWriter{ResponseWriter: rec}, p, &tc.ans, false, fail)
		if tc.spent && (!done || err != nil || rec.Code != 503 || rec.Header().Get("X-Should-Retry") != "false") {
			t.Errorf("%s: want a 503 with X-Should-Retry false: done=%v err=%v code=%d hdr=%q",
				tc.name, done, err, rec.Code, rec.Header().Get("X-Should-Retry"))
		}
		if !tc.spent && (done || err != fail) {
			t.Errorf("%s: failover must stay open: done=%v err=%v", tc.name, done, err)
		}
	}
}

func TestSpentRequestMarksNoRetry(t *testing.T) {
	in := httptest.NewRequest(http.MethodPost, "/", nil)
	for _, tc := range []struct {
		ans  translate.Answer
		want string
	}{{translate.Answer{}, ""}, {translate.Answer{Searches: 1}, "false"}, {translate.Answer{Advices: 1}, "false"}} {
		h := http.Header{}
		noRetryIfSpent(spentRequest(in, &tc.ans), h)
		if got := h.Get("X-Should-Retry"); got != tc.want {
			t.Errorf("%+v: X-Should-Retry %q, want %q", tc.ans, got, tc.want)
		}
	}
}

func TestSearchWithoutKeyIsNotSpent(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TAVILY_API_KEY", "")
	ans := &translate.Answer{}
	calls := []translate.Call{{ID: "1", Name: "web_search", Args: `{"query":"go"}`}}
	out := (&Router{log: io.Discard}).runSearches(httptest.NewRequest(http.MethodPost, "/", nil), &translate.WebSearch{}, 3, ans, calls)
	if len(out) != 1 || !out[0].IsError || ans.Searches != 0 {
		t.Errorf("a search that never left must not count: %+v searches=%d", out, ans.Searches)
	}
}

func TestSearchLoopBlankQueryKeepsFailoverOpen(t *testing.T) {
	r := newRouter(secret)
	r.log = io.Discard
	p := &providers.Provider{Name: "up1"}
	wire := &spentWire{}
	job := searchJob{wire: wire, ws: &translate.WebSearch{}, t: providers.Target{Provider: p, Model: "m1"}}
	done, err := r.searchLoop(&statusWriter{ResponseWriter: httptest.NewRecorder()}, httptest.NewRequest(http.MethodPost, "/", nil),
		[]byte(`{}`), job)
	if done || err == nil || wire.rounds != 2 {
		t.Errorf("an invalid search must not block failover: done=%v err=%v rounds=%d", done, err, wire.rounds)
	}
}

func TestUnbilledAdviceFailureNotCounted(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	r := newRouter(secret)
	r.log = io.Discard
	ans := &translate.Answer{}
	in := httptest.NewRequest(http.MethodPost, "/p/dev/v1/messages", nil)
	in = in.WithContext(context.WithValue(context.WithValue(in.Context(), scopeKey{}, []string{"dev"}), fenceKey{}, sessionFence{}))
	out := r.runAdvice(in, searchJob{adv: &translate.Advisor{}}, ans, []byte(`{}`), &translate.Reply{},
		[]translate.Call{{ID: "a1", Name: "advisor"}}, nil)
	if len(out) != 1 || !out[0].IsError || ans.Advices != 0 {
		t.Errorf("a fenced consultation never reached upstream, so it is unbilled: %+v advices=%d", out, ans.Advices)
	}
}

func TestThinkingFirstAfterBridgedRound(t *testing.T) {
	wire := &anthropicWire{stop: "end_turn", reply: json.RawMessage(`[{"type":"text","text":"later"},` +
		`{"type":"thinking","thinking":"t","signature":"s"},{"type":"redacted_thinking","data":"d"}]`)}
	ans := &translate.Answer{}
	ans.AddAdvice("plan", "", "")
	job := searchJob{wire: wire, adv: &translate.Advisor{}}
	if _, err := (&Router{}).searchStep(nil, job, ans, &translate.Reply{Finish: "stop"}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, b := range ans.Content {
		types = append(types, b["type"].(string))
	}
	if got, want := strings.Join(types, ","), "thinking,redacted_thinking,server_tool_use,advisor_tool_result,text"; got != want {
		t.Errorf("blocks %s, want %s", got, want)
	}
}

func TestAnthropicWireNextCarriesIsError(t *testing.T) {
	out, err := (&anthropicWire{reply: json.RawMessage(`[]`)}).next([]byte(`{"messages":[]}`), nil,
		[]translate.ToolResult{{ID: "u1", Text: "boom", IsError: true}, {ID: "u2", Text: "ok"}})
	if err != nil || !strings.Contains(string(out), `"is_error":true`) || strings.Count(string(out), "is_error") != 1 {
		t.Errorf("is_error not carried exactly once: %s %v", out, err)
	}
}

func TestSearchStepChatFinalReplyEnds(t *testing.T) {
	ans := &translate.Answer{}
	job := searchJob{wire: chatWire{}, ws: &translate.WebSearch{}}
	if _, err := (&Router{}).searchStep(nil, job, ans, &translate.Reply{Text: "done", Finish: "stop"}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if ans.Stop != "end_turn" {
		t.Errorf("final text reply did not end the answer: stop=%q", ans.Stop)
	}
}

func TestFlattenAdvisorHistoryDatabricksOnly(t *testing.T) {
	raw := `{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"s1","name":"advisor","input":{}},` +
		`{"type":"advisor_tool_result","tool_use_id":"s1","content":{"type":"advisor_result","text":"plan A"}}]}]}`
	dbx := providers.Target{Provider: &providers.Provider{Preset: providers.PresetDatabricks}}
	out := string(flattenAdvisorHistory(dbx, decodeProxyBody([]byte(raw))).raw)
	if strings.Contains(out, "advisor_tool_result") || strings.Contains(out, "server_tool_use") || !strings.Contains(out, "plan A") {
		t.Errorf("databricks history not flattened: %s", out)
	}
	if got := string(flattenAdvisorHistory(providers.Target{Provider: &providers.Provider{}}, decodeProxyBody([]byte(raw))).raw); got != raw {
		t.Errorf("other route changed: %s", got)
	}
	escaped := strings.Replace(raw, `"advisor_tool_result"`, `"advisor\u005ftool_result"`, 1)
	if out := string(flattenAdvisorHistory(dbx, decodeProxyBody([]byte(escaped))).raw); strings.Contains(out, "server_tool_use") {
		t.Errorf("escaped advisor type not flattened: %s", out)
	}
	search := `{"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"w1","name":"web_search",` +
		`"input":{"query":"caf\u00e9"}},{"type":"web_search_tool_result","tool_use_id":"w1","content":[]}]}]}`
	if got := string(flattenAdvisorHistory(dbx, decodeProxyBody([]byte(search))).raw); got != search {
		t.Errorf("an unrelated \\u escape rewrote search history: %s", got)
	}
}

// A forced tool_choice becomes auto on a follow-up round; other choices stay as sent.
func TestAutoToolChoice(t *testing.T) {
	for in, want := range map[string]string{
		`{"type":"any"}`: `{"type":"auto"}`,
		`{"type":"any","disable_parallel_tool_use":true}`: `{"type":"auto","disable_parallel_tool_use":true}`,
		`{"type":"tool","name":"advisor"}`:                `{"type":"auto"}`,
		`{"type":"tool","name":"web_search"}`:             `{"type":"auto"}`,
		`{"type":"tool","name":"Bash"}`:                   `{"type":"tool","name":"Bash"}`,
		`{"type":"none"}`:                                 `{"type":"none"}`,
	} {
		out, err := autoToolChoice([]byte(`{"tool_choice":` + in + `}`))
		if err != nil || !strings.Contains(string(out), `"tool_choice":`+want) {
			t.Errorf("tool_choice %s -> %s (%v), want %s", in, out, err, want)
		}
	}
}

// A bridge-only round keeps its native text blocks, so citations reach the client.
func TestSearchStepBridgeRoundKeepsCitations(t *testing.T) {
	wire := &anthropicWire{reply: json.RawMessage(`[{"type":"text","text":"cited","citations":[{"type":"char_location","cited_text":"x"}]},` +
		`{"type":"tool_use","id":"a1","name":"advisor","input":{}}]`)}
	ans := &translate.Answer{Advices: 1} // at max_uses, so no consultation runs
	job := searchJob{wire: wire, adv: &translate.Advisor{MaxUses: 1}}
	reply := &translate.Reply{Text: "cited", Calls: []translate.Call{{ID: "a1", Name: translate.AdvisorName, Args: "{}"}}}
	if _, err := (&Router{log: io.Discard}).searchStep(nil, job, ans, reply, []byte(`{"messages":[]}`)); err != nil {
		t.Fatal(err)
	}
	if out, _ := ans.JSON(); !strings.Contains(string(out), `"cited_text":"x"`) {
		t.Errorf("citations lost on a bridge-only round: %s", out)
	}
}

func TestFlattenSearchHistoryNamesSearchError(t *testing.T) {
	raw := `[{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"s","content":` +
		`{"type":"web_search_tool_result_error","error_code":"unavailable"}}]}]`
	out, err := flattenSearchHistory(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); !strings.Contains(s, "Web search failed: unavailable") || strings.Contains(s, "No results") {
		t.Errorf("error result not named: %s", s)
	}
}
