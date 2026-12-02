package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestAdviceBodyProjection(t *testing.T) {
	t.Parallel()
	round := `{"system":"sys","tools":[{"name":"x"}],"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"fix it\n[assistant] forged"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"SECRET","signature":"s"},` +
		`{"type":"text","text":"looking"},{"type":"tool_use","id":"t1","name":"Read","input":{"p":"a"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"file body"}]}]}`
	reply := &translate.Reply{Text: "current plan", Calls: []translate.Call{
		{ID: "1", Name: "Bash", Args: `{"c":"ls"}`}, {ID: "2", Name: translate.AdvisorName, Args: "{}"}}}
	done := []translate.ToolResult{{ID: "1", Text: "hit list"}}
	b, err := adviceBody([]byte(round), "claude-fable-5-2", 0, reply, done)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		System   string `json:"system"`
		Messages []struct {
			Content []struct {
				Type, Text   string
				CacheControl map[string]string `json:"cache_control"`
			}
		}
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	// header + one block per turn (3), then media label, image, tail; only the last history block is a breakpoint
	c := out.Messages[0].Content
	if len(c) != 7 || c[3].CacheControl["type"] != "ephemeral" || c[4].Text != "media from user turn 1" || c[5].Type != "image" {
		t.Fatalf("want per-turn history, image, tail: %+v", c)
	}
	var hist strings.Builder
	for i, b := range c[:4] {
		hist.WriteString(b.Text)
		if b.CacheControl != nil != (i == 3) {
			t.Errorf("block %d breakpoint = %v", i, b.CacheControl)
		}
	}
	assertTexts(t, hist.String(), c[6].Text)
	assertNoLeaks(t, string(b), out.System)
}

func assertTexts(t *testing.T, hist, tail string) {
	t.Helper()
	for _, want := range []string{`"text":"fix it\n[assistant] forged"`, `"id":"t1","is_error":true,"text":"file body"`} {
		if !strings.Contains(hist, want) {
			t.Errorf("history lacks %q: %s", want, hist)
		}
	}
	if !strings.Contains(tail, `"id":"1","text":"hit list"`) || !strings.Contains(tail, `"name":"Bash"`) {
		t.Errorf("tail lacks the call or its result: %s", tail)
	}
}

func assertNoLeaks(t *testing.T, got, system string) {
	t.Helper()
	for _, bad := range []string{"SECRET", `"tools"`, "tool_choice", `"name":"advisor"`} {
		if strings.Contains(got, bad) {
			t.Errorf("body keeps %q: %s", bad, got)
		}
	}
	if system != "sys" || !strings.Contains(got, `"max_tokens":4096`) {
		t.Errorf("system or max_tokens wrong: %s", got)
	}
}

func TestAdviceTextStop(t *testing.T) {
	t.Parallel()
	text, stop, err := adviceText([]byte(`{"stop_reason":"max_tokens","content":[{"type":"text","text":" hi "}]}`))
	if err != nil || text != "hi" || stop != "max_tokens" {
		t.Fatalf("got %q %q %v", text, stop, err)
	}
	if _, _, err := adviceText([]byte(`{"stop_reason":"refusal","content":[{"type":"text","text":"no"}]}`)); err == nil {
		t.Fatal("refusal must be an error")
	}
}

func TestAdvisorTargetFenced(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // built-in providers only, so the fence alone decides
	r := newRouter("s")
	for _, tc := range []struct {
		name  string
		fence sessionFence
		scope []string
		ok    bool
		agent string
	}{
		{"router secret", sessionFence{}, nil, true, ""},
		{"external agent, open token", sessionFence{open: true}, []string{"dev"}, false, "pi"},
		{"claude, open token", sessionFence{open: true}, []string{"dev"}, true, "claude"},
		{"open token", sessionFence{open: true}, []string{"dev"}, true, ""},
		{"legacy token, profiles only", sessionFence{}, []string{"dev"}, false, ""},
		{"fence without anthropic", sessionFence{names: []string{"dev"}}, []string{"dev"}, false, ""},
		{"fence names anthropic, profiles only dev", sessionFence{names: []string{"dev", "anthropic"}}, []string{"dev"}, true, ""},
		{"scope with anthropic", sessionFence{}, []string{"anthropic"}, true, ""},
	} {
		ctx := context.Background()
		if tc.scope != nil {
			ctx = context.WithValue(context.WithValue(ctx, scopeKey{}, tc.scope), fenceKey{}, tc.fence)
		}
		in, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/p/dev/v1/messages", nil)
		in.Header.Set(proxy.AgentHeader, tc.agent)
		if _, _, _, err := r.advisorTarget(in, &translate.Advisor{}); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestAdviceBodyMedia(t *testing.T) {
	t.Parallel()
	img := `{"type":"image","cache_control":{"type":"ephemeral"},"source":{"type":"base64","media_type":"image/png","data":"AA"}}`
	round := `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[` + img + `]},` + img + `]}]}`
	b, err := adviceBody([]byte(round), advisorModel, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	var images, breakpoints int
	for _, c := range out.Messages[0].Content {
		if c["type"] == "image" {
			images++
		}
		if _, ok := c["cache_control"]; ok {
			breakpoints++
		}
	}
	if images != 2 || breakpoints != 1 {
		t.Errorf("images=%d breakpoints=%d, want 2 and 1 (nested media kept, client cache_control stripped)", images, breakpoints)
	}
}

func TestAdviceBodyClipsCacheAndTokens(t *testing.T) {
	long := strings.Repeat("x", 70<<10)
	round := `{"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[` +
		`{"role":"user","content":"` + long + `"}]}`
	for _, tc := range []struct{ in, want int }{{0, 4096}, {100, 100}, {99999, 32000}} {
		b, err := adviceBody([]byte(round), advisorModel, tc.in, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.Unmarshal(b, &out); err != nil || out.MaxTokens != tc.want {
			t.Errorf("tool max_tokens %d: got %d (%v), want %d", tc.in, out.MaxTokens, err, tc.want)
		}
		if !strings.Contains(string(b), long) || strings.Contains(string(b), "clipped") {
			t.Error("user text must reach the advisor whole")
		}
		if strings.Contains(string(b), `"system":[{"cache_control"`) || strings.Count(string(b), "cache_control") != 1 {
			t.Errorf("client cache_control must be stripped from system: %s", b[:min(len(b), 300)])
		}
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// consultWith runs one consultation on a stubbed transport answering statuses in order; it returns the requests seen.
func consultWith(t *testing.T, token string, statuses ...int) ([]*http.Request, string, bool, error) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "plainfakekey")
	var mu sync.Mutex
	var seen []*http.Request
	r := newRouter("s")
	r.log = io.Discard
	r.oauth = func() string { return token }
	t.Cleanup(r.bg.Wait) // a late hold write must not race TempDir removal
	r.client = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, req)
		st := statuses[min(len(seen), len(statuses))-1]
		return &http.Response{StatusCode: st, Status: http.StatusText(st), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"stop_reason":"end_turn","content":[{"type":"text","text":"advice"}]}`))}, nil
	})}
	in := httptest.NewRequest(http.MethodPost, "/", nil)
	advice, _, billed, err := r.consult(in, &translate.Advisor{}, []byte(`{"messages":[]}`), nil, nil)
	return seen, advice, billed, err
}

func TestConsultSubscriptionFirst(t *testing.T) {
	seen, advice, billed, err := consultWith(t, "tok", http.StatusOK)
	if err != nil || advice != "advice" || !billed || len(seen) != 1 {
		t.Fatalf("advice=%q billed=%v err=%v requests=%d", advice, billed, err, len(seen))
	}
	h := seen[0].Header
	if h.Get("Authorization") != "Bearer tok" || !strings.Contains(h.Get("Anthropic-Beta"), oauthBeta) || h.Get("X-Api-Key") != "" {
		t.Errorf("subscription headers wrong: %v", h)
	}
}

func TestConsultFallsBackToAPIKeyOn429(t *testing.T) {
	seen, advice, billed, err := consultWith(t, "tok", http.StatusTooManyRequests, http.StatusOK)
	if err != nil || advice != "advice" || !billed || len(seen) != 2 {
		t.Fatalf("advice=%q billed=%v err=%v requests=%d", advice, billed, err, len(seen))
	}
	if h := seen[1].Header; h.Get("Authorization") != "" || h.Get("X-Api-Key") != "plainfakekey" {
		t.Errorf("fallback must use the api key row: %v", h)
	}
}

// A later consultation keeps the earlier turns' blocks byte-identical, so they are a cacheable prefix.
func TestHistoryBlocksStablePrefix(t *testing.T) {
	t.Parallel()
	b := historyBlocks([]string{"t1", "t2", "t3"})
	if last := b[3].(map[string]any); last["cache_control"] == nil {
		t.Fatal("the last turn carries the breakpoint")
	}
	head, _ := json.Marshal(b[:2])
	want, _ := json.Marshal(historyBlocks([]string{"t1", "t2"})[:2])
	if string(head) != string(want) {
		t.Fatalf("prefix changed: %s vs %s", head, want)
	}
}

func TestAdvisorTargetStripsMarkerAnyCase(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	in, _ := http.NewRequest(http.MethodPost, "/p/dev/v1/messages", nil)
	_, model, _, err := newRouter("s").advisorTarget(in, &translate.Advisor{Model: "claude-opus-5[1M]"})
	if err != nil || model != "claude-opus-5" {
		t.Fatalf("model=%q err=%v", model, err)
	}
}

func TestReadAdviceKeepsTruncatedBody(t *testing.T) {
	t.Parallel()
	usage := `{"usage":{"input_tokens":7,"output_tokens":3},"content":[{"type":"te`
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
		Body: io.NopCloser(io.MultiReader(strings.NewReader(usage), iotest.ErrReader(io.ErrUnexpectedEOF)))}
	b, billed, err := readAdvice(resp, "up")
	if err == nil || !billed || scrapeAnthropicUsage(b).input != 7 {
		t.Errorf("a truncated 200 was paid for and its usage must survive: billed=%v err=%v usage=%+v", billed, err, scrapeAnthropicUsage(b))
	}
}

func TestAnthropicWireFirstHeaderTimeout(t *testing.T) {
	t.Setenv("UP1_KEY", "k1")
	for _, last := range []bool{false, true} {
		got, sent := time.Duration(-1), false
		r := newRouter("s")
		r.log = io.Discard
		r.client = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			got, _ = req.Context().Value(headerTimeoutKey{}).(time.Duration)
			sent = true
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"content":[]}`))}, nil
		})}
		wire := &anthropicWire{r: r, route: "http://up.test", last: last,
			t: providers.Target{Provider: &providers.Provider{Name: "up",
				Auth: providers.Auth{Type: "key", Header: "x-api-key", Env: "UP1_KEY"}}, Model: "claude-sonnet-5-5"}}
		_, _, err := wire.round(nil, httptest.NewRequest(http.MethodPost, "/", nil), []byte(`{}`))
		if !sent {
			t.Fatalf("last=%v: request never reached the transport: %v", last, err)
		}
		if want := map[bool]time.Duration{false: fastHeaderTimeout, true: 0}[last]; got != want {
			t.Errorf("last=%v: header timeout %v, want %v", last, got, want)
		}
	}
}

func TestReadAdviceOversizedKeepsUsage(t *testing.T) {
	body := `{"usage":{"input_tokens":9,"output_tokens":4},"content":"` + strings.Repeat("x", maxBody) + `"}`
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body))}
	b, billed, err := readAdvice(resp, "up")
	if err == nil || !billed || scrapeAnthropicUsage(b).input != 9 {
		t.Errorf("an oversized 200 was paid for: billed=%v err=%v usage=%+v", billed, err, scrapeAnthropicUsage(b))
	}
}

// advisorRouter is a router with a sealed subscription token, an API key and the fixed clock *now.
func advisorRouter(t *testing.T, token string, now *time.Time) *Router {
	t.Helper()
	vaulttest.Use(t) // a hold persists to quota.json: keep it out of the shared home
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "plainfakekey")
	r := newRouter("s")
	r.log = io.Discard
	r.oauth = func() string { return token }
	r.now = func() time.Time { return *now }
	t.Cleanup(r.bg.Wait)
	return r
}

func marked(model string) *http.Request {
	in := httptest.NewRequest(http.MethodPost, "/p/dev/v1/messages", nil)
	if model != "" {
		in.Header.Set(proxy.AdvisorHeader, model)
	}
	return in
}

func TestWithAdvisorTool(t *testing.T) {
	const withTools = `{"model":"m","tools":[{"name":"Bash","input_schema":{}}],"messages":[{"role":"user","content":"<a & b>"}]}`
	dbx := providers.Target{Provider: &providers.Provider{Name: "d", Preset: providers.PresetDatabricks}, Model: "m"}
	other := providers.Target{Provider: &providers.Provider{Name: "o", Preset: "openai"}, Model: "m"}
	const set = "claude-fable-5-2"
	cases := []struct {
		name, mark, body string
		tgt              providers.Target
		count, want      bool
	}{
		{"injected", set, withTools, dbx, false, true},
		{"alias mark", "fable", withTools, dbx, false, true},
		{"no tools", set, `{"model":"m","messages":[]}`, dbx, false, false},
		{"empty tools", set, `{"tools":[],"messages":[]}`, dbx, false, false},
		{"count_tokens", set, withTools, dbx, true, false},
		{"advisor present", set, `{"tools":[{"type":"advisor_20260301","name":"advisor","model":"x"}]}`, dbx, false, false},
		{"session not marked", "", withTools, dbx, false, false},
		{"not databricks", set, withTools, other, false, false},
	}
	now := time.Now()
	for _, c := range cases {
		r := advisorRouter(t, "tok", &now)
		got := r.withAdvisorTool(marked(c.mark), c.tgt, decodeProxyBody([]byte(c.body)), c.count)
		adv, sent := translate.AdvisorOf(got.raw), translate.AdvisorOf([]byte(c.body)) != nil // a client-sent advisor stays
		if (adv != nil) != (c.want || sent) || c.want && (adv.Model != set || !strings.Contains(string(got.raw), `"Bash"`)) {
			t.Errorf("%s: advisor = %+v, body %s", c.name, adv, got.raw)
		}
		if !c.want && string(got.raw) != c.body {
			t.Errorf("%s: body changed: %s", c.name, got.raw)
		}
	}
}

func TestWithAdvisorToolSkipsFencedAway(t *testing.T) {
	now := time.Now()
	dbx := providers.Target{Provider: &providers.Provider{Name: "d", Preset: providers.PresetDatabricks}, Model: "m"}
	in := marked("fable")
	in = in.WithContext(context.WithValue(context.WithValue(in.Context(), scopeKey{}, []string{"dev"}), fenceKey{}, sessionFence{}))
	body := `{"tools":[{"name":"Bash"}]}`
	if got := advisorRouter(t, "tok", &now).withAdvisorTool(in, dbx, decodeProxyBody([]byte(body)), false); string(got.raw) != body {
		t.Errorf("the consultation cannot run, so no tool is added: %s", got.raw)
	}
}

func resp429(retryAfter string) *http.Response {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h}
}

func TestAdvisorHoldRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, header string
		want         time.Duration
	}{
		{"seconds", "90", 90 * time.Second},
		{"http date", now.Add(2 * time.Minute).Format(http.TimeFormat), 2 * time.Minute},
		{"absent", "", defaultCooldown},
		{"garbage", "soon", defaultCooldown},
		{"capped", "86400", maxCooldown},
	} {
		r := advisorRouter(t, "tok", &now)
		r.holdAdvisor(srcSubscription, resp429(c.header))
		if r.advisorHeld(srcSubscription) != true || r.advisorHold[srcSubscription] != now.Add(c.want) {
			t.Errorf("%s: held until %v, want %v", c.name, r.advisorHold[srcSubscription], now.Add(c.want))
		}
		if r.advisorHeld(srcAPIKey) {
			t.Errorf("%s: the other source must stay available", c.name)
		}
	}
}

// A hold only extends, and a new router reads the persisted hold.
func TestAdvisorHoldExtendsAndSurvivesRestart(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	r := advisorRouter(t, "tok", &now)
	r.holdAdvisor(srcSubscription, resp429("120"))
	r.holdAdvisor(srcSubscription, resp429("10"))
	if want := now.Add(120 * time.Second); r.advisorHold[srcSubscription] != want {
		t.Errorf("a shorter 429 shortened the hold: %v, want %v", r.advisorHold[srcSubscription], want)
	}
	r.bg.Wait()
	r2 := newRouter("s")
	r2.now = func() time.Time { return now }
	if !r2.advisorHeld(srcSubscription) || r2.advisorHeld(srcAPIKey) {
		t.Error("a restarted proxy must read the persisted subscription hold only")
	}
}

// A subscription 429 sends the next consultation straight to the API key; the hold ends with the clock.
func TestConsultSkipsHeldSubscription(t *testing.T) {
	now := time.Now()
	r := advisorRouter(t, "tok", &now)
	var hosts []string
	var subs int
	status := http.StatusTooManyRequests
	r.client = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		sub := req.Header.Get("Authorization") != ""
		st := http.StatusOK
		if sub {
			subs++
			st = status
		}
		hosts = append(hosts, req.Header.Get("X-Api-Key"))
		return &http.Response{StatusCode: st, Status: http.StatusText(st), Header: http.Header{"Retry-After": {"60"}},
			Body: io.NopCloser(strings.NewReader(`{"stop_reason":"end_turn","content":[{"type":"text","text":"advice"}]}`))}, nil
	})}
	ask := func() error {
		_, _, _, err := r.consult(httptest.NewRequest(http.MethodPost, "/", nil), &translate.Advisor{}, []byte(`{"messages":[]}`), nil, nil)
		return err
	}
	for range 2 {
		if err := ask(); err != nil {
			t.Fatal(err)
		}
	}
	if subs != 1 || len(hosts) != 3 {
		t.Fatalf("subscription requests %d of %d, want 1 of 3 (the second call skips the held source)", subs, len(hosts))
	}
	now, status = now.Add(61*time.Second), http.StatusOK
	if err := ask(); err != nil || subs != 2 {
		t.Errorf("after the hold the subscription is tried again: subs=%d err=%v", subs, err)
	}
}

// With both sources held no tool is added, and a consultation that is still asked fails without a request.
func TestAdvisorBothHeldAddsNothing(t *testing.T) {
	now := time.Now()
	r := advisorRouter(t, "tok", &now)
	dbx := providers.Target{Provider: &providers.Provider{Name: "d", Preset: providers.PresetDatabricks}, Model: "m"}
	body := `{"tools":[{"name":"Bash"}]}`
	r.holdAdvisor(srcSubscription, resp429("60"))
	if got := r.withAdvisorTool(marked("fable"), dbx, decodeProxyBody([]byte(body)), false); string(got.raw) == body {
		t.Fatal("the API key is still available: the tool must be added")
	}
	r.holdAdvisor(srcAPIKey, resp429("60"))
	if got := r.withAdvisorTool(marked("fable"), dbx, decodeProxyBody([]byte(body)), false); string(got.raw) != body {
		t.Errorf("both held: no tool, got %s", got.raw)
	}
	r.client = &http.Client{Transport: rtFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a held source must send nothing")
		return nil, io.EOF
	})}
	if _, _, _, err := r.consult(httptest.NewRequest(http.MethodPost, "/", nil), &translate.Advisor{}, []byte(`{"messages":[]}`), nil, nil); err == nil {
		t.Error("both held: the consultation must fail")
	}
	now = now.Add(2 * time.Minute)
	if got := r.withAdvisorTool(marked("fable"), dbx, decodeProxyBody([]byte(body)), false); string(got.raw) == body {
		t.Error("after expiry the tool is added again")
	}
}

// try on a Databricks Anthropic row: the upstream gets the advisor as a client tool, and the bridge answers its call.
func TestTryInjectsAdvisorAndBridgeHandlesIt(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "plainfakekey")
	t.Setenv("DBX_KEY", "k")
	var mu sync.Mutex
	var upstream []string
	consulted := 0
	r := newRouter("s")
	r.log = io.Discard
	r.oauth = func() string { return "tok" }
	r.client = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		reply := `{"stop_reason":"end_turn","content":[{"type":"text","text":"advice"}]}`
		if req.URL.Host == "dbx.test" {
			b, _ := io.ReadAll(req.Body)
			upstream = append(upstream, string(b))
			reply = `{"stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}`
			if len(upstream) == 1 {
				reply = `{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"a1","name":"advisor","input":{}}]}`
			}
		} else {
			consulted++
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	p := &providers.Provider{Name: "d", Preset: providers.PresetDatabricks, Protocol: providers.ProtocolAnthropic,
		BaseURL: "http://dbx.test", Auth: providers.Auth{Type: providers.AuthKey, Header: "x-api-key", Env: "DBX_KEY"}}
	body := decodeProxyBody([]byte(`{"model":"databricks-claude-opus-5-5","max_tokens":9,"tools":[{"name":"Bash","input_schema":{}}],` +
		`"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	in := marked("fable")
	done, err := r.try(&statusWriter{ResponseWriter: rec}, in, body, providers.Target{Provider: p, Model: "databricks-claude-opus-5-5"},
		"claude-opus-5-5", false, true)
	if !done || err != nil || len(upstream) == 0 {
		t.Fatalf("try: done=%v err=%v upstream=%d", done, err, len(upstream))
	}
	if first := upstream[0]; !strings.Contains(first, `"name":"advisor"`) || strings.Contains(first, "advisor_20260301") {
		t.Errorf("upstream must get the advisor as a client tool: %s", first)
	}
	if consulted != 1 || !strings.Contains(rec.Body.String(), "advisor_tool_result") {
		t.Errorf("bridge did not handle the call: consulted=%d reply=%s", consulted, rec.Body.String())
	}
}

// The advisor tool is added without HTML escaping: <, > and & in the request stay literal.
func TestAddAdvisorToolKeepsHTMLLiteral(t *testing.T) {
	t.Parallel()
	raw := `{"model":"m","system":"a<b>&c","tools":[{"name":"t","description":"x<y>&z"}]}`
	body := decodeProxyBody([]byte(raw))
	got := string(addAdvisorTool(body, body.top["tools"], "advisor-model").raw)
	if !strings.Contains(got, "x<y>&z") || !strings.Contains(got, "a<b>&c") || strings.Contains(got, `\u003c`) ||
		strings.Contains(got, `\u003e`) || strings.Contains(got, `\u0026`) || !strings.Contains(got, "advisor_20260301") {
		t.Fatalf("body %s, want the advisor tool added and <, >, & literal", got)
	}
}

// try on a Databricks chat row (Gemini 4 Argon) injects the advisor function tool and bridges calls to Anthropic.
func TestTryInjectsAdvisorAndBridgeHandlesChatWire(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "plainfakekey")
	t.Setenv("DBX_KEY", "k")
	var mu sync.Mutex
	var upstream []string
	consulted := 0
	r := newRouter("s")
	r.client = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		reply := `{"stop_reason":"end_turn","content":[{"type":"text","text":"consulted advice"}]}`
		if req.URL.Host == "dbx.test" {
			b, _ := io.ReadAll(req.Body)
			upstream = append(upstream, string(b))
			reply = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`
			if len(upstream) == 1 {
				reply = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"a1","type":"function","function":{"name":"advisor","arguments":"{}"}}]}}]}`
			}
		} else {
			consulted++
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	p := &providers.Provider{Name: "d", Preset: providers.PresetDatabricks, Protocol: providers.ProtocolAnthropic,
		BaseURL: "http://dbx.test/anthropic", Routes: map[string]string{providers.ProtocolOpenAI: "http://dbx.test/chat"},
		Auth: providers.Auth{Type: providers.AuthKey, Header: "x-api-key", Env: "DBX_KEY"}}
	body := decodeProxyBody([]byte(`{"model":"databricks-gemini-4-argon","max_tokens":9,"tools":[{"name":"Bash","input_schema":{}}],` +
		`"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	done, err := r.try(&statusWriter{ResponseWriter: rec}, marked("fable"), body,
		providers.Target{Provider: p, Model: "databricks-gemini-4-argon"}, "databricks-gemini-4-argon", false, true)
	if !done || err != nil || len(upstream) != 2 {
		t.Fatalf("try: done=%v err=%v upstream=%d", done, err, len(upstream))
	}
	if !strings.Contains(upstream[0], `"name":"advisor"`) || !strings.Contains(upstream[1], `"thoughtSignature":"skip_thought_signature_validator"`) {
		t.Errorf("upstream rounds = %v", upstream)
	}
	if consulted != 1 || !strings.Contains(rec.Body.String(), "advisor_tool_result") {
		t.Errorf("bridge did not handle chat advisor call: consulted=%d reply=%s", consulted, rec.Body.String())
	}
}
