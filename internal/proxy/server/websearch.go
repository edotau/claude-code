package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/remote/websearch"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

// searchRoundCap bounds one request's web searches, and the rounds a model may spend after its max_uses.
const searchRoundCap = 10

// searchResults is how many hits one search returns to the model.
const searchResults = 5

// searchWire is one upstream wire the search loop runs over: a round trip and the next body after tool results.
type searchWire interface {
	round(w *statusWriter, in *http.Request, body []byte) (reply *translate.Reply, done bool, err error)
	next(body []byte, reply *translate.Reply, results []translate.ToolResult) ([]byte, error)
}

// chatWire is the OpenAI chat route of a translated request.
type chatWire struct {
	r    *Router
	t    providers.Target
	last bool
}

func (c chatWire) round(w *statusWriter, in *http.Request, body []byte) (*translate.Reply, bool, error) {
	return c.r.chatRound(w, in, c.t, body, c.last)
}

func (chatWire) next(body []byte, reply *translate.Reply, results []translate.ToolResult) ([]byte, error) {
	return translate.AppendRound(body, reply, results)
}

// tryWebSearch answers a request carrying the web_search server tool: it runs the model's searches itself and loops.
func (r *Router) tryWebSearch(w *statusWriter, in *http.Request, chat []byte, ws *translate.WebSearch, t providers.Target,
	clientModel string, stream, last bool) (bool, error) {
	chat, err := translate.NonStreaming(chat)
	if err != nil {
		return false, err
	}
	return r.searchLoop(w, in, chat, searchJob{wire: chatWire{r, t, last}, ws: ws, t: t, clientModel: clientModel, stream: stream})
}

// searchJob is what a loop answers for: the bridged tools' limits (either may be nil), the target, model and stream.
type searchJob struct {
	wire        searchWire
	ws          *translate.WebSearch
	adv         *translate.Advisor
	t           providers.Target
	clientModel string
	stream      bool
}

// loopRounds bounds a loop: one round per allowed call, one recovery round per enabled tool, one to answer.
func loopRounds(job searchJob) int {
	n := searchLimit(job.ws) + advisorLimit(job.adv) + 1
	for _, on := range []bool{job.ws != nil, job.adv != nil} {
		if on {
			n++
		}
	}
	return n
}

func (r *Router) searchLoop(w *statusWriter, in *http.Request, body []byte, job searchJob) (bool, error) {
	t, stream, wire := job.t, job.stream, job.wire
	rounds := loopRounds(job)
	ans := &translate.Answer{Model: reportedModel(job.clientModel, t)}
	for round := 0; round < rounds && ans.Stop == ""; round++ {
		if round > 0 && r.capStop(in, t, ans) {
			break
		}
		reply, done, err := wire.round(w, spentRequest(in, ans), body)
		if done, err = r.failSpent(w, t, ans, done, err); done || err != nil {
			return done, err
		}
		if body, err = r.searchStep(in, job, ans, reply, body); err != nil {
			return false, err
		}
	}
	if ans.Stop == "" {
		ans.End("stop")
	}
	if err := writeAnswer(w, ans, stream); err != nil {
		fmt.Fprintf(r.log, "proxy: %s web_search reply: %v\n", t.Provider.Name, err)
	}
	return true, nil
}

// spentKey marks a request context whose answer already holds paid bridged calls.
type spentKey struct{}

// spentRequest is in marked spent once ans holds paid calls, so a terminal upstream error is relayed as no-retry.
func spentRequest(in *http.Request, ans *translate.Answer) *http.Request {
	if ans.Searches+ans.Advices == 0 {
		return in
	}
	return in.WithContext(context.WithValue(in.Context(), spentKey{}, true))
}

// noRetryIfSpent sets X-Should-Retry: false on h for a spent request, so the client does not buy the calls again.
func noRetryIfSpent(in *http.Request, h http.Header) {
	if in != nil && in.Context().Value(spentKey{}) != nil {
		h.Set("X-Should-Retry", "false")
	}
}

// failSpent turns an upstream failure after paid bridged calls into a client error, which a sibling row would repeat.
func (r *Router) failSpent(w *statusWriter, t providers.Target, ans *translate.Answer, done bool, err error) (bool, error) {
	if err == nil || ans.Searches+ans.Advices == 0 {
		return done, err
	}
	status := http.StatusBadGateway
	var fe *fallbackError
	if errors.As(err, &fe) && fe.status >= 400 {
		status = fe.status
	}
	fmt.Fprintf(r.log, "proxy: %s bridged loop failed after paid calls: %v\n", t.Provider.Name, err)
	w.Header().Set("X-Should-Retry", "false")
	writeError(w, status, "upstream failed after the proxy ran web_search or advisor calls; not retried to avoid repeating them")
	return true, nil
}

// capStop announces a reached spend cap on ans before a follow-up round, which is another metered call.
func (r *Router) capStop(in *http.Request, t providers.Target, ans *translate.Answer) bool {
	msg, hit := r.capHit(in, t.Provider)
	if hit {
		ans.AddText("The proxy stopped before the next upstream round: " + strings.TrimPrefix(msg, "proxy: "))
	}
	return hit
}

// capHit is spendCapHit's text for a metered provider whose spend cap is reached; a registry error fails open.
func (r *Router) capHit(in *http.Request, p *providers.Provider) (string, bool) {
	reg, err := r.registry()
	if err != nil || !metered(p) {
		return "", false
	}
	return r.spendCapHit(in, reg.Routing.SpendCap)
}

// searchOverChat reports a Databricks request whose web_search server tool its Anthropic route rejects.
func searchOverChat(p *providers.Provider, body []byte) bool {
	_, chat := p.Route(providers.ProtocolOpenAI)
	return chat && p.Preset == providers.PresetDatabricks && translate.WebSearchOf(body) != nil
}

// anthropicWire runs the search loop on a Databricks Anthropic route, which rejects the server tool.
type anthropicWire struct {
	r       *Router
	t       providers.Target
	route   string
	last    bool
	reply   json.RawMessage // the last reply's content blocks, replayed as the assistant turn
	stop    string          // the last reply's stop_reason
	stopSeq string          // the last reply's stop_sequence
}

// nativeWire is a wire whose last reply can be relayed as it came, with its own blocks and stop_reason.
type nativeWire interface {
	native() (blocks []map[string]any, stop, stopSeq string, err error)
}

func (a *anthropicWire) native() ([]map[string]any, string, string, error) {
	dec := json.NewDecoder(bytes.NewReader(a.reply))
	dec.UseNumber() // keeps integer ids exact
	var blocks []map[string]any
	return blocks, cmp.Or(a.stop, "end_turn"), a.stopSeq, dec.Decode(&blocks)
}

func (a *anthropicWire) round(w *statusWriter, in *http.Request, body []byte) (*translate.Reply, bool, error) {
	p := a.t.Provider
	url := served.EndpointURL(a.route, providers.ProtocolAnthropic, a.t.Model, false)
	headers := func(h http.Header) {
		copyRequestHeaders(h, in.Header)
		dropDatabricksBetas(p, h)
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "application/json")
	}
	hopIn := withFastHeader(in, !a.last, a.t.Model)
	resp, err := a.r.viaServing(a.t, url, func() (*http.Response, error) {
		return a.r.sendWithAuth(hopIn, p, func(credential string) (*http.Response, error) {
			return a.r.sendRequestBody(hopIn, http.MethodPost, p, url, proxyBody{raw: body, model: a.t.Model}, headers, credential)
		})
	})
	if err != nil {
		return nil, false, err
	}
	if moveOn, hard := a.r.failover(in, resp, a.t, a.last); moveOn {
		return nil, false, &fallbackError{error: errors.New(resp.Status), status: resp.StatusCode, hard: hard}
	}
	if resp.StatusCode != http.StatusOK {
		noRetryIfSpent(in, resp.Header)
		relayFor(w, resp, p)
		return nil, true, nil
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if metered(p) { // before the read error: a truncated 200 was still billed for the usage it carried
		logLedgerUsage(in, p, a.t.Model, scrapeAnthropicUsage(b))
	}
	if err != nil {
		return nil, false, err
	}
	if len(b) > maxBody {
		return nil, false, fmt.Errorf("upstream reply exceeds %d bytes", maxBody)
	}
	chat, content, err := anthropicAsChat(b)
	if err != nil {
		return nil, false, err
	}
	a.reply = content
	a.stop, a.stopSeq = anthropicStop(b)
	reply, err := translate.ParseReply(chat)
	return reply, false, err
}

// anthropicStop is a Messages reply's stop_reason and stop_sequence; "" when absent or unparsable.
func anthropicStop(b []byte) (stop, seq string) {
	var head struct {
		Stop    string `json:"stop_reason"`
		StopSeq string `json:"stop_sequence"`
	}
	_ = json.Unmarshal(b, &head)
	return head.Stop, head.StopSeq
}

func (a *anthropicWire) next(body []byte, _ *translate.Reply, results []translate.ToolResult) ([]byte, error) {
	var blocks []map[string]any
	for _, res := range results {
		block := map[string]any{"type": "tool_result", "tool_use_id": res.ID, "content": res.Text}
		if res.IsError {
			block["is_error"] = true
		}
		blocks = append(blocks, block)
	}
	user, err := json.Marshal(blocks)
	if err != nil {
		return nil, err
	}
	if body, err = autoToolChoice(body); err != nil {
		return nil, err
	}
	return appendMessages(body, []map[string]any{{"role": "assistant", "content": a.reply}, {"role": "user", "content": json.RawMessage(user)}})
}

// autoToolChoice makes a tool_choice that forces any tool or a bridged one "auto", so a follow-up round can answer.
func autoToolChoice(body []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, err
	}
	var tc struct {
		Type       string `json:"type"`
		Name       string `json:"name"`
		NoParallel bool   `json:"disable_parallel_tool_use"`
	}
	if json.Unmarshal(top["tool_choice"], &tc) != nil {
		return body, nil
	}
	if forced := tc.Type == "any" || tc.Type == "tool" && (tc.Name == "advisor" || tc.Name == "web_search"); !forced {
		return body, nil
	}
	top["tool_choice"] = json.RawMessage(`{"type":"auto"}`)
	if tc.NoParallel { // the caller's parallel opt-out outlives the forced choice
		top["tool_choice"] = json.RawMessage(`{"type":"auto","disable_parallel_tool_use":true}`)
	}
	return json.Marshal(top)
}

// anthropicSearchJob is the loop for a Databricks request with web_search or advisor and no chat route to divert it to.
func (r *Router) anthropicSearchJob(t providers.Target, body []byte, route, clientModel string, last bool) (searchJob, bool) {
	if route == "" || t.Provider.Preset != providers.PresetDatabricks {
		return searchJob{}, false
	}
	ws, adv := translate.WebSearchOf(body), advisorBridged(body)
	if adv == nil && searchOverChat(t.Provider, body) { // search alone keeps the chat diversion; with advice it stays here
		return searchJob{}, false
	}
	wire := &anthropicWire{r: r, t: t, route: route, last: last}
	return searchJob{wire: wire, ws: ws, adv: adv, t: t, clientModel: clientModel}, ws != nil || adv != nil
}

// flattenAdvisorHistory rewrites earlier proxy-made advisor blocks as text on a Databricks row, which 400s on them.
func flattenAdvisorHistory(t providers.Target, body proxyBody) proxyBody {
	if t.Provider.Preset != providers.PresetDatabricks || !bytes.Contains(body.raw, []byte("advisor_tool_result")) &&
		!bytes.Contains(body.raw, []byte(`\u`)) { // a \u escape can spell the type, as in WebSearchOf
		return body
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body.raw, &top) != nil || top["messages"] == nil || !hasAdvisorResult(top["messages"]) {
		return body
	}
	msgs, err := flattenSearchHistory(top["messages"])
	if err != nil {
		return body
	}
	top["messages"] = msgs
	raw, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return decodeProxyBody(raw)
}

// hasAdvisorResult decodes the history, so an escaped type counts and an unrelated \u escape does not.
func hasAdvisorResult(msgs json.RawMessage) bool {
	var list []struct {
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	_ = json.Unmarshal(msgs, &list) // a string content leaves Content empty, which has no advisor block
	for _, m := range list {
		for _, b := range m.Content {
			if b.Type == "advisor_tool_result" {
				return true
			}
		}
	}
	return false
}

// advisorBridged is the request's advisor server tool, or nil when a same-named client tool makes calls ambiguous.
func advisorBridged(body []byte) *translate.Advisor {
	adv := translate.AdvisorOf(body)
	if adv == nil {
		return nil
	}
	var in struct {
		Tools []struct{ Name, Type string } `json:"tools"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil
	}
	for _, t := range in.Tools {
		if t.Name == translate.AdvisorName && !strings.HasPrefix(t.Type, "advisor_") {
			return nil
		}
	}
	return adv
}

// tryAnthropicSearch answers web_search on a Databricks Anthropic route: the server tool becomes a client tool.
func (r *Router) tryAnthropicSearch(w *statusWriter, in *http.Request, body []byte, job searchJob) (bool, error) {
	out, stream, err := anthropicSearchBody(body, job.t.Model)
	if err != nil {
		return false, err
	}
	job.stream = stream
	return r.searchLoop(w, in, out, job)
}

// anthropicSearchBody makes a Messages body one buffered reply asking for web_search as a client tool.
func anthropicSearchBody(body []byte, model string) (out []byte, stream bool, err error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, false, err
	}
	_ = json.Unmarshal(top["stream"], &stream)
	delete(top, "stream")
	top["model"], _ = json.Marshal(model)
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(top["tools"], &tools); err != nil {
		return nil, false, err
	}
	bridgeAdvisor := advisorBridged(body) != nil
	for i, t := range tools {
		var name, typ string
		_ = json.Unmarshal(t["name"], &name)
		_ = json.Unmarshal(t["type"], &typ)
		if c := bridgedClientTool(name, typ, bridgeAdvisor); c != nil {
			if cc, ok := t["cache_control"]; ok { // the client's breakpoint stays on the tool that replaces it
				c["cache_control"] = cc
			}
			tools[i] = c
		}
	}
	top["tools"], _ = json.Marshal(tools)
	if top["messages"], err = flattenSearchHistory(top["messages"]); err != nil {
		return nil, false, err
	}
	out, err = json.Marshal(top)
	return out, stream, err
}

// advisorToolDescription tells the executor how to use the client tool that replaces the advisor server tool.
const advisorToolDescription = "Call with no input to get strategic advice from a stronger reviewer that sees the " +
	"whole conversation; use it before substantive work and before declaring the task done."

// bridgedClientTool is the client tool that replaces a web_search or advisor server tool, or nil for any other tool.
func bridgedClientTool(name, typ string, advisor bool) map[string]json.RawMessage {
	switch {
	case name == "web_search" && strings.HasPrefix(typ, "web_search"):
		description, _ := json.Marshal(assets.ProxySearchDescription())
		return map[string]json.RawMessage{"name": json.RawMessage(`"web_search"`),
			"description": description, "input_schema": json.RawMessage(assets.ProxySearchSchema())}
	case advisor && name == translate.AdvisorName && strings.HasPrefix(typ, "advisor_"):
		description, _ := json.Marshal(advisorToolDescription)
		return map[string]json.RawMessage{"name": json.RawMessage(`"advisor"`), "description": description,
			"input_schema": json.RawMessage(`{"type":"object","properties":{}}`)}
	}
	return nil
}

// advisorHistoryBlock is an earlier advisor result as a text block; nil drops an error result.
func advisorHistoryBlock(content any) map[string]any {
	c, _ := content.(map[string]any)
	switch c["type"] {
	case "advisor_result":
		text, _ := c["text"].(string)
		return map[string]any{"type": "text", "text": "Advisor:\n" + text}
	case "advisor_redacted_result":
		return map[string]any{"type": "text", "text": "Advisor: (earlier advice, not readable here)"}
	}
	return nil
}

// emptiedPlaceholder keeps a message that held only bridged blocks, where dropping it would join two same-role turns.
const emptiedPlaceholder = `[{"type":"text","text":"(earlier server tool output omitted)"}]`

// flattenSearchHistory turns earlier turns' server search and advisor blocks into plain text, which the route accepts.
func flattenSearchHistory(raw json.RawMessage) (json.RawMessage, error) {
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	out := make([]map[string]json.RawMessage, 0, len(msgs))
	for i, m := range msgs {
		content, empty := flattenContent(m["content"])
		if content != nil {
			m["content"] = content
		}
		if empty {
			if len(out) > 0 && i+1 < len(msgs) && messageRole(out[len(out)-1]) != messageRole(msgs[i+1]) {
				continue
			}
			m["content"] = json.RawMessage(emptiedPlaceholder)
		}
		out = append(out, m)
	}
	return json.Marshal(out)
}

func messageRole(m map[string]json.RawMessage) string {
	var role string
	_ = json.Unmarshal(m["role"], &role)
	return role
}

// flattenContent rewrites a message's block list, leaving untouched blocks byte for byte; empty means none are left.
func flattenContent(content json.RawMessage) (out json.RawMessage, empty bool) {
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return content, false
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		if nb := flattenBlock(b); nb != nil {
			kept = append(kept, nb)
		}
	}
	out, _ = json.Marshal(kept)
	return out, len(kept) == 0
}

// flattenBlock is a block as plain text where it is a bridged tool's result, nil where it is dropped, else unchanged.
func flattenBlock(raw json.RawMessage) json.RawMessage {
	var b struct {
		Type    string          `json:"type"`
		Name    string          `json:"name"`
		Content any             `json:"content"`
		Cache   json.RawMessage `json:"cache_control"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return raw
	}
	var text map[string]any
	switch b.Type {
	case "server_tool_use":
		if b.Name == "web_search" || b.Name == translate.AdvisorName {
			return nil
		}
		return raw
	case "web_search_tool_result":
		text = map[string]any{"type": "text", "text": "Web search results:\n" + searchBlockText(b.Content)}
	case "advisor_tool_result":
		if text = advisorHistoryBlock(b.Content); text == nil {
			return nil
		}
	default:
		return raw
	}
	if len(b.Cache) > 0 { // the client's breakpoint stays on the text that replaces the block
		text["cache_control"] = b.Cache
	}
	out, _ := json.Marshal(text)
	return out
}

func searchBlockText(content any) string {
	if e, _ := content.(map[string]any); e != nil && e["type"] == "web_search_tool_result_error" {
		code, _ := e["error_code"].(string)
		return "Web search failed: " + code
	}
	list, _ := content.([]any)
	var hits []translate.SearchHit
	for _, e := range list {
		m, _ := e.(map[string]any)
		title, _ := m["title"].(string)
		url, _ := m["url"].(string)
		snippet, _ := m["encrypted_content"].(string)
		hits = append(hits, translate.SearchHit{Title: title, URL: url, Snippet: snippet})
	}
	return hitsText(hits)
}

// appendMessages adds turns to a body's messages.
func appendMessages(body []byte, turns []map[string]any) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, err
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(top["messages"], &msgs); err != nil {
		return nil, err
	}
	for _, t := range turns {
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, raw)
	}
	top["messages"], _ = json.Marshal(msgs)
	return json.Marshal(top)
}

// anthropicAsChat re-expresses a Messages reply as a chat-completions one, so the search loop reads both wires alike.
func anthropicAsChat(body []byte) (chat []byte, content json.RawMessage, err error) {
	var raw struct {
		Content []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Text  string          `json:"text"`
			Input json.RawMessage `json:"input"`
		} `json:"-"`
		Blocks     json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      struct {
			In        int `json:"input_tokens"`
			Out       int `json:"output_tokens"`
			CacheRead int `json:"cache_read_input_tokens"`
			CacheWrt  int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, nil, fmt.Errorf("anthropic reply: %w", err)
	}
	if err := json.Unmarshal(raw.Blocks, &raw.Content); err != nil {
		return nil, nil, fmt.Errorf("anthropic reply content: %w", err)
	}
	var text strings.Builder
	var calls []map[string]any
	for _, b := range raw.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			calls = append(calls, map[string]any{"id": b.ID, "type": "function",
				"function": map[string]any{"name": b.Name, "arguments": string(b.Input)}})
		}
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	finish := cmp.Or(map[string]string{"max_tokens": "length", "tool_use": "tool_calls"}[raw.StopReason], "stop")
	u := raw.Usage
	chat, err = json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": msg, "finish_reason": finish}},
		"usage": map[string]any{"prompt_tokens": u.In + u.CacheRead + u.CacheWrt, "completion_tokens": u.Out,
			"prompt_tokens_details": map[string]any{"cached_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrt}}})
	return chat, raw.Blocks, err
}

// searchLimit is the request's max_uses, held to searchRoundCap; 0 when the request has no web_search.
func searchLimit(ws *translate.WebSearch) int {
	if ws == nil {
		return 0
	}
	if ws.MaxUses <= 0 || ws.MaxUses > searchRoundCap {
		return searchRoundCap
	}
	return ws.MaxUses
}

// searchStep records one reply on ans; after bridged-only calls it returns the next body, else it ends the answer.
func (r *Router) searchStep(in *http.Request, job searchJob, ans *translate.Answer,
	reply *translate.Reply, chat []byte) ([]byte, error) {
	ans.AddUsage(reply.Usage)
	searches, advice, others := splitSearches(job, reply.Calls)
	native, stop, seq, nativeOK := nativeReply(job.wire)
	if nativeOK && len(searches)+len(advice) == 0 { // nothing bridged: the client gets the upstream blocks as sent
		ans.Content, ans.Stop, ans.StopSequence = thinkingFirst(ans.Content, native), stop, seq
		return chat, nil
	}
	mixed := len(others) > 0
	leadText(ans, reply, native, nativeOK, mixed)
	start := len(ans.Content)
	results := r.runSearches(in, job.ws, searchLimit(job.ws), ans, searches)
	results = append(results, r.runAdvice(in, job, ans, chat, reply, advice, results)...)
	if !mixed && len(searches)+len(advice) > 0 {
		return job.wire.next(chat, reply, results)
	}
	if nativeOK {
		bridged := append([]map[string]any(nil), ans.Content[start:]...) // out below reuses this backing array
		ans.Content = spliceNative(ans.Content[:start], bridged, native, append(searches, advice...))
		ans.Stop, ans.StopSequence = stop, seq
		return chat, nil
	}
	ans.AddCalls(others)
	ans.End(reply.Finish)
	return chat, nil
}

// nativeReply is the wire's last reply as sent upstream; ok is false when the wire has none or it does not decode.
func nativeReply(wire any) (native []map[string]any, stop, seq string, ok bool) {
	nw, isNative := wire.(nativeWire)
	if !isNative {
		return nil, "", "", false
	}
	native, stop, seq, err := nw.native()
	return native, stop, seq, err == nil
}

// leadText records the reply text ahead of the bridged answers: plain text, or a bridge-only round's native blocks.
func leadText(ans *translate.Answer, reply *translate.Reply, native []map[string]any, nativeOK, mixed bool) {
	switch {
	case !nativeOK:
		ans.AddText(reply.Text)
	case !mixed: // a bridge-only round keeps its native text blocks, citations included
		for _, b := range native {
			if b["type"] == "text" {
				ans.Content = append(ans.Content, b)
			}
		}
	}
}

// thinkingFirst puts the reply's thinking blocks ahead of the earlier blocks, then the rest of the reply.
func thinkingFirst(earlier, native []map[string]any) []map[string]any {
	var think, rest []map[string]any
	for _, b := range native {
		if t := b["type"]; t == "thinking" || t == "redacted_thinking" {
			think = append(think, b)
		} else {
			rest = append(rest, b)
		}
	}
	out := append(think, earlier...)
	return append(out, rest...)
}

// spliceNative is the upstream's blocks with each bridged tool_use replaced by its answer pair, thinking first.
func spliceNative(out, bridged, native []map[string]any, calls []translate.Call) []map[string]any {
	pairs := map[string][]map[string]any{}
	for i, c := range calls {
		if 2*i+2 <= len(bridged) {
			pairs[c.ID] = bridged[2*i : 2*i+2]
		}
	}
	var rest []map[string]any
	for _, b := range native {
		if id, _ := b["id"].(string); b["type"] == "tool_use" && pairs[id] != nil {
			rest = append(rest, pairs[id]...)
			continue
		}
		rest = append(rest, b)
	}
	return thinkingFirst(out, rest)
}

// splitSearches separates the web_search and advisor calls the gateway answers from the client's own tool calls.
func splitSearches(job searchJob, calls []translate.Call) (searches, advice, others []translate.Call) {
	for _, c := range calls {
		switch {
		case c.Name == "web_search" && job.ws != nil:
			searches = append(searches, c)
		case c.Name == translate.AdvisorName && job.adv != nil:
			advice = append(advice, c)
		default:
			others = append(others, c)
		}
	}
	return searches, advice, others
}

// runSearches searches for each call, records the blocks on ans, and returns the tool results for the model.
func (r *Router) runSearches(in *http.Request, ws *translate.WebSearch, limit int, ans *translate.Answer,
	calls []translate.Call) []translate.ToolResult {
	var out []translate.ToolResult
	for _, c := range calls {
		q := strings.TrimSpace(c.SearchQuery())
		var hits []translate.SearchHit
		code, text := "", ""
		sentFailed := false
		switch {
		case q == "":
			code, text = translate.SearchBadInput, "web_search needs a non-empty query"
		case ans.Searches >= limit:
			code, text = translate.SearchMaxUses, "the web search limit is reached; answer with what you have"
		default:
			found, err := websearch.Search(in.Context(), q, searchResults, ws.Allowed, ws.Blocked)
			if err != nil {
				fmt.Fprintf(r.log, "proxy: web_search: %v\n", err)
				code, text = translate.SearchUnavailable, "web search is unavailable right now"
				sentFailed = !websearch.NotSent(err)
				break
			}
			for _, h := range found {
				hits = append(hits, translate.SearchHit{Title: h.Title, URL: h.URL, Snippet: h.Snippet})
			}
			text = hitsText(hits)
		}
		ans.AddSearch(q, hits, code)
		if sentFailed { // the request reached the search provider, so it counts as spent
			ans.Searches++
		}
		out = append(out, translate.ToolResult{ID: c.ID, Text: text, IsError: code != ""})
	}
	return out
}

// hitsText renders hits as the tool result text the model reads.
func hitsText(hits []translate.SearchHit) string {
	if len(hits) == 0 {
		return "No results found."
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s\n%s\n%s\n\n", h.Title, h.URL, h.Snippet)
	}
	return strings.TrimSpace(b.String())
}

// chatRound sends one buffered chat request; done means the reply was already written (an upstream error status).
func (r *Router) chatRound(w *statusWriter, in *http.Request, t providers.Target, chat []byte, last bool) (
	reply *translate.Reply, done bool, err error) {
	p := t.Provider
	route, _ := p.Route(providers.ProtocolOpenAI)
	url := route + "/chat/completions"
	resp, err := r.viaServing(t, url, func() (*http.Response, error) {
		return r.sendMethod(in, http.MethodPost, p, url, chat, func(h http.Header) {
			h.Set("Content-Type", "application/json")
		})
	})
	if err != nil {
		return nil, false, err
	}
	if moveOn, hard := r.failover(in, resp, t, last); moveOn {
		return nil, false, &fallbackError{error: errors.New(resp.Status), status: resp.StatusCode, hard: hard}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode != http.StatusOK {
		noRetryIfSpent(in, w.Header())
		writeJSON(w, resp.StatusCode, translate.FromChatError(resp.StatusCode, b))
		return nil, true, nil
	}
	if len(b) > maxBody {
		return nil, false, fmt.Errorf("upstream reply exceeds %d bytes", maxBody)
	}
	if metered(p) {
		logLedgerUsage(in, p, t.Model, scrapeChatUsage(b))
	}
	reply, err = translate.ParseReply(b)
	return reply, false, err
}

// writeAnswer sends ans as one JSON reply, or as an event stream when the client asked for one.
func writeAnswer(w *statusWriter, ans *translate.Answer, stream bool) error {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		return ans.WriteSSE(w, flusher(w))
	}
	body, err := ans.JSON()
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, body)
	return nil
}
