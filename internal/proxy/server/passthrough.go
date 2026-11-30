package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/routing/googletools"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// noForward are inbound credentials and transport headers; egress auth is re-added by send.
var noForward = map[string]bool{
	"Authorization": true, "X-Api-Key": true, "X-Goog-Api-Key": true, "Host": true, "Accept-Encoding": true,
	googletools.Header: true,
}

// parsePassthrough splits /p/<provider>/<openai|responses|gemini>/<rest>.
func parsePassthrough(path string) (provider, dialect, rest string, ok bool) {
	provider, tail, ok := parseRoute(path)
	if !ok {
		return "", "", "", false
	}
	dialect, rest, found := strings.Cut(tail, "/")
	if !found || provider == "" || rest == "" {
		return "", "", "", false
	}
	switch dialect {
	case providers.ProtocolOpenAI, providers.ProtocolResponses, providers.ProtocolGemini:
		return provider, dialect, rest, true
	}
	return "", "", "", false
}

// passthrough forwards a same-dialect request to the provider's route with egress auth and model body fixes.
func (r *Router) passthrough(w http.ResponseWriter, in *http.Request, provider, dialect, rest string) {
	start := r.now()
	sw := &statusWriter{ResponseWriter: w, rc: http.NewResponseController(w),
		meta: &reqMeta{route: modelToken(provider), call: passthroughCall(dialect, rest)}}
	var model, extra string
	attempts := 0
	in = in.WithContext(context.WithValue(context.WithValue(in.Context(), attemptsKey{}, &attempts), metaKey{}, sw.meta))
	defer func() {
		fmt.Fprintf(r.log, "%s %s %s %d %d %s%s%s%s%s\n", start.Format(time.RFC3339), provider, cmp.Or(model, "-"), sw.status,
			attempts, time.Since(start).Round(time.Millisecond), sw.meta.diag(provider)+otherPathDiag(sw.meta, rest), viaDiag(in), dispatchDiag(in), extra)
	}()
	model, extra, provider = r.forwardPassthrough(sw, in, provider, dialect, rest)
	extra = addBroken(extra, brokenDiag(sw))
	sw.abortIfBroken() // the deferred log line still runs
}

// otherPathDiag names the path of a request no known call kind covers, so its failures trace to a client.
func otherPathDiag(m *reqMeta, rest string) string {
	if m.callKind() != callOther {
		return ""
	}
	return " path=" + modelToken(rest)
}

// addBroken puts the stream=broken token before the line's msg= token, which must stay last.
func addBroken(extra, broken string) string {
	if i := strings.Index(extra, " msg="); i >= 0 {
		return extra[:i] + broken + extra[i:]
	}
	return extra + broken
}

func (r *Router) forwardPassthrough(sw *statusWriter, in *http.Request,
	provider, dialect, rest string) (model, extra, answered string) {
	answered = provider
	if in.Method != http.MethodPost && in.Method != http.MethodGet {
		writeError(sw, http.StatusNotFound,
			"proxy: unsupported route "+in.Method+" "+in.URL.Path+" (passthrough takes GET or POST)")
		return
	}
	p, route, dbxGemini, ok := r.passthroughRoute(sw, provider, dialect)
	if !ok {
		return
	}
	if err := safeRest(rest); err != nil {
		writeError(sw, http.StatusBadRequest, err.Error())
		return
	}
	query := in.URL.RawQuery
	if dbxGemini {
		var err error
		if rest, query, model, err = geminiGatewayCall(p, in.Method, rest, in.URL.Query()); err != nil {
			writeError(sw, http.StatusNotFound, err.Error())
			return
		}
	}
	if in.Method == http.MethodPost && r.passthroughCapRefused(sw, in, p) {
		return
	}
	return r.passthroughRequest(sw, in, p, route, &url.URL{Path: rest, RawQuery: query}, model, dialect, dbxGemini)
}

// passthroughCapRefused is spendCapRefused for a passthrough POST; the registry read is cached.
func (r *Router) passthroughCapRefused(w http.ResponseWriter, in *http.Request, p *providers.Provider) bool {
	reg, err := r.registry()
	return err == nil && r.spendCapRefused(w, in, reg.Routing.SpendCap, p)
}

func (r *Router) passthroughRoute(w http.ResponseWriter,
	provider, dialect string) (p *providers.Provider, route string, dbxGemini, ok bool) {
	reg, err := r.registry()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "proxy: "+err.Error())
		return nil, "", false, false
	}
	p, err = reg.Get(provider)
	if err != nil {
		writeError(w, http.StatusBadRequest, "proxy: "+err.Error())
		return nil, "", false, false
	}
	route, ok = p.Route(dialect)
	if !ok && dialect == providers.ProtocolGemini {
		route, ok = databricksGemini(p)
	}
	if !ok {
		writeError(w, http.StatusNotFound, "proxy: provider "+p.Name+" has no "+dialect+" route")
		return nil, "", false, false
	}
	return p, route, p.Preset == providers.PresetDatabricks && dialect == providers.ProtocolGemini, true
}

func (r *Router) passthroughRequest(sw *statusWriter, in *http.Request, p *providers.Provider,
	route string, path *url.URL, model, dialect string, dbxGemini bool) (string, string, string) {
	var original []byte
	sw.meta.route = p.Name // the profile the path resolved to, not its provider·profile label
	if in.Method == http.MethodPost {
		var ok bool
		if original, ok = readBody(sw, in); !ok {
			return model, "", p.Name
		}
		in = in.WithContext(context.WithValue(in.Context(), passthroughBodyKey{},
			&passthroughBodyState{original: decodeProxyBody(original)}))
	}
	body := original
	geminiChat := false
	var err error
	if in.Method == http.MethodPost {
		var asked string
		body, asked, model, geminiChat, err = fixPassthroughRequestBody(in, original, p, path.Path, model, dialect,
			googleToolsHeader(in), dbxGemini)
		if m, _ := in.Context().Value(metaKey{}).(*reqMeta); m != nil {
			m.asked = modelToken(cmp.Or(geminiPathModel(in.URL.Path, dialect), asked))
		}
	}
	if err != nil {
		writeError(sw, http.StatusBadRequest, "proxy: "+err.Error())
		return model, "", p.Name
	}
	return r.passthroughResponse(sw, in, passthroughHop{p, route, path, body, model, geminiChat}, dialect, original)
}

// passthroughBodyState keeps the original map immutable; each hop owns a shallow copy of its raw values.
type passthroughBodyState struct {
	original proxyBody
	outbound proxyBody
}

type passthroughBodyKey struct{}

func sameBodyBytes(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func fixPassthroughRequestBody(in *http.Request, body []byte, p *providers.Provider,
	path, model, dialect, googleTools string, dbxGemini bool) ([]byte, string, string, bool, error) {
	state, _ := in.Context().Value(passthroughBodyKey{}).(*passthroughBodyState)
	if state == nil || !sameBodyBytes(state.original.raw, body) {
		return fixPassthroughBody(body, p, path, model, dialect, googleTools, dbxGemini)
	}
	decoded := state.original
	if decoded.top != nil {
		decoded.top = maps.Clone(state.original.top)
	}
	out, asked, model, chat, err := decoded.fixPassthrough(p, path, model, dialect, googleTools, dbxGemini)
	if err == nil {
		decoded.raw = out
		decoded.model = wireBodyModel(decoded)
		if models.Has1M(decoded.model) && !sameBodyBytes(out, body) {
			// Marker stripping must retain the preceding marshal's HTML escaping.
			decoded.top = nil
		}
		state.outbound = decoded
	}
	return out, asked, model, chat, err
}

// wireBodyModel avoids scanning messages for the usual single, exact string model key.
func wireBodyModel(b proxyBody) string {
	if b.top == nil {
		return passthroughModel(b.raw)
	}
	for key := range b.top {
		if key != "model" && strings.EqualFold(key, "model") {
			return passthroughModel(b.raw)
		}
	}
	raw, ok := b.top["model"]
	if !ok {
		return ""
	}
	var model string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &model) != nil {
		return passthroughModel(b.raw)
	}
	return model
}

// fixPassthroughBody applies the per-dialect fixes; model is the wire model, asked the one before any rewrite.
func fixPassthroughBody(body []byte, p *providers.Provider, path, model, dialect, googleTools string,
	dbxGemini bool) (out []byte, asked, newModel string, geminiChat bool, err error) {
	return decodeProxyBody(body).fixPassthrough(p, path, model, dialect, googleTools, dbxGemini)
}

func (decoded proxyBody) fixPassthrough(p *providers.Provider, path, model, dialect, googleTools string,
	dbxGemini bool) (out []byte, asked, newModel string, geminiChat bool, err error) {
	body := decoded.raw
	var pend pendingMarshal
	decoded.lazy = &pend
	model = cmp.Or(decoded.model, model)
	asked = model
	if wire := passthroughWireModel(p, model, dialect); model != "" && wire != model {
		if decoded.top == nil {
			_, err := withModel(body, wire)
			return nil, asked, model, false, err
		}
		decoded, _ = decoded.withModel(wire) // lazy: finish reports the marshal error
		model = wire
	}
	if dbxGemini {
		decoded.raw = decoded.geminiThinking(model)
	}
	if dialect == providers.ProtocolGemini {
		if decoded.raw, err = decoded.withGoogleTools(googleTools, p.Options.GoogleTools); err != nil {
			return nil, asked, model, false, err
		}
	}
	if isChatCompletion(dialect, path) {
		decoded.raw, geminiChat = decoded.chatFixes(model)
	}
	if dialect != providers.ProtocolGemini {
		decoded.raw = decoded.clampOutputTokens(model)
	}
	out, err = pend.finish(decoded, body)
	return out, asked, model, geminiChat, err
}

func passthroughWireModel(p *providers.Provider, model, dialect string) string {
	if dialect == providers.ProtocolOpenAI || dialect == providers.ProtocolResponses {
		return models.Strip1M(p.WireModel(model))
	}
	return model
}

// chatFixes applies the chat-completion body fixes; the bool reports a gemini chat body.
func (b proxyBody) chatFixes(model string) ([]byte, bool) {
	gemini := translate.IsGeminiModel(model)
	if gemini {
		b.raw = b.fixGeminiChat()
	}
	return b.dropNonFunctionTools(), gemini
}

// upstreamNoRetry is true when the upstream answered x-should-retry: false.
func upstreamNoRetry(resp *http.Response) bool {
	return retry.ParseShouldRetry(resp.Header.Get("X-Should-Retry")) == retry.ShouldRetryNo
}

// announceLocal flags a session failure that would fall to the local row; it only announces, never relays.
func announceLocal(in *http.Request, h http.Header, profile string, status int, hint retry.ShouldRetry) {
	if hint == retry.ShouldRetryNo || sessionFailoverProvider(in) == "" {
		return
	}
	if status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusTooManyRequests && status < 500 {
		return
	}
	router.NoteLocalFallback(profile, strconv.Itoa(status), "session")
	h.Set("X-Harness-Local-Fallback", "session")
}

// passthroughRetryable: an upstream x-should-retry: false ends the failover; true and absent keep the status rule.
func passthroughRetryable(in *http.Request, status int, hint retry.ShouldRetry) bool {
	if hint == retry.ShouldRetryNo {
		return false
	}
	if status == http.StatusTooManyRequests {
		return true
	}
	if sessionFailoverProvider(in) == "" {
		return false
	}
	return retryable[status]
}

// passthroughHop is one upstream attempt: the row, its route, path, prepared body and model.
type passthroughHop struct {
	p          *providers.Provider
	route      string
	path       *url.URL
	body       []byte
	model      string
	geminiChat bool
}

func (h passthroughHop) target() string {
	target := h.route + "/" + h.path.Path
	if h.path.RawQuery != "" {
		target += "?" + h.path.RawQuery
	}
	return target
}

// nextHop picks the next untried sibling and prepares its request; false leaves the caller relaying what it has.
func (r *Router) nextHop(tc *passthroughTPM, cur passthroughHop, status int, cause error) (passthroughHop, bool) {
	next, nextRoute := r.passthroughFallback(tc.in, tc.origin, cur.p, cur.model, tc.dialect, tc.tried, status, cause)
	if next == nil {
		return cur, false
	}
	hop, err := r.preparePassthroughHop(tc.in, next, nextRoute, tc.path, cur.model, tc.dialect, tc.original)
	if err != nil {
		return cur, false
	}
	return hop, true
}

// refusedHop answers a first hop's gateway refusal (403, final); a later marked sibling hops on with prevErr.
func refusedHop(w *statusWriter, name string, err, prevErr error, first bool) (error, bool) {
	refusal, ok := errors.AsType[*gatewayRefusal](err)
	switch {
	case !ok:
		return err, false
	case first:
		writeError(w, http.StatusForbidden, "proxy: "+name+": "+refusal.Error())
		return nil, true
	case prevErr != nil:
		return prevErr, false
	}
	return err, false
}

func (r *Router) passthroughResponse(sw *statusWriter, in *http.Request, cur passthroughHop, dialect string,
	original []byte) (string, string, string) {
	p, path := cur.p, cur.path
	tried := map[string]bool{p.Name: true}
	tc := passthroughTPM{in: in, origin: p, dialect: dialect, tried: tried, path: path, original: original}
	gw := r.refuseGateway(p, ledgerModel(in, cur.model), path.Path, in.URL.Path, cur.target())
	if gw == nil && r.modelCooling(providers.Target{Provider: p, Model: cur.model}) { // a marked model never hops
		cur, _ = r.tpmPassthroughHop(&tc, cur, "TPM cooling")
	}
	var prevErr error
	var prev prevStatus
	for { // each hop marks a new sibling tried, so passthroughFallback ends the loop
		hopIn := withFastHeader(in, len(tried) == 1 && sessionFailoverProvider(in) != "", cur.model)
		resp, body, retried, err := r.sendHopServing(hopIn, cur, dialect)
		var refused bool
		if err, refused = refusedHop(sw, cur.p.Name, err, prevErr, len(tried) == 1); refused {
			return cur.model, "", cur.p.Name
		}
		if err != nil {
			if next, ok := r.nextHop(&tc, cur, 0, err); ok {
				cur, prevErr = next, err // prev keeps an earlier upstream status across send-error hops
				continue
			}
			if prev.relayOnRefusal(sw, err) {
				return cur.model, "", prev.name
			}
			r.finishPassthroughSendErr(sw, in, cur.p, err)
			return cur.model, "", cur.p.Name
		}
		cur.body = body
		hint := retry.ParseShouldRetry(resp.Header.Get("X-Should-Retry"))
		if next, ok := r.retryPassthroughResp(&tc, cur, resp, hint); ok {
			prev = prevStatus{cur.p.Name, resp.Status, resp.StatusCode, resp.Header.Get("Retry-After")}
			_ = resp.Body.Close()
			cur = next
			continue
		}
		announceLocal(in, resp.Header, cur.p.Name, resp.StatusCode, hint)
		defer resp.Body.Close()
		extra := passthroughDiag(resp, len(cur.body), hint) + retried
		return r.relayPassthrough(sw, in, cur.p, resp, cur.model, dialect, extra)
	}
}

func (r *Router) finishPassthroughSendErr(sw *statusWriter, in *http.Request, p *providers.Provider, err error) {
	var fe *fallbackError
	if errors.As(err, &fe) && fe.auth {
		announceLocal(in, sw.Header(), p.Name, fe.status, retry.ShouldRetryUnset)
	}
	writePassthroughSendError(sw, in, p, err)
}

func (r *Router) retryPassthroughResp(tc *passthroughTPM, cur passthroughHop, resp *http.Response,
	hint retry.ShouldRetry) (passthroughHop, bool) {
	if next, ok := r.after429(tc, cur, resp, hint); ok {
		return next, true
	}
	if passthroughRetryable(tc.in, resp.StatusCode, hint) && (!tc.hopped || resp.StatusCode != http.StatusTooManyRequests) {
		return r.nextHop(tc, cur, resp.StatusCode, errors.New(resp.Status))
	}
	return cur, false
}

// passthroughTPM is one passthrough's state for its single per-minute-token hop to another workspace.
type passthroughTPM struct {
	in       *http.Request
	origin   *providers.Provider
	dialect  string
	tried    map[string]bool
	path     *url.URL
	original []byte
	hopped   bool
}

// after429 cools cur's row on a 429, plus its model on a per-minute-token one, which hops once; ok: cur moved.
func (r *Router) after429(tc *passthroughTPM, cur passthroughHop, resp *http.Response,
	hint retry.ShouldRetry) (passthroughHop, bool) {
	if resp.StatusCode != http.StatusTooManyRequests {
		return cur, false
	}
	peek := peekBody(resp, 64<<10)
	if !providers.ModelDenied(string(peek)) {
		r.coolDown(cur.p, resp) // a passthrough 429 sinks p in this proxy's /v1/messages ladders too
	}
	if !tpmLimited(resp.StatusCode, peek) {
		return cur, false
	}
	r.coolModel(providers.Target{Provider: cur.p, Model: cur.model}, resp)
	if tc.hopped || hint == retry.ShouldRetryNo {
		return cur, false
	}
	return r.tpmPassthroughHop(tc, cur, "429 TPM")
}

// tpmPassthroughHop moves cur to the next workspace in vault order serving its model on the dialect; false keeps cur.
func (r *Router) tpmPassthroughHop(tc *passthroughTPM, cur passthroughHop, why string) (passthroughHop, bool) {
	var route string
	t, ok := r.tpmHop(tc.in, providers.Target{Provider: cur.p, Model: cur.model}, func(t providers.Target) bool {
		var fits bool
		route, fits = r.siblingRoute(t, tc.origin, cur.model, tc.dialect, tc.tried)
		return fits && servesGoogleTools(t.Provider, googleToolsHeader(tc.in))
	})
	if !ok {
		return cur, false
	}
	hop, err := r.preparePassthroughHop(tc.in, t.Provider, route, tc.path, cur.model, tc.dialect, tc.original)
	if err != nil {
		return cur, false
	}
	tc.tried[t.Provider.Name], tc.hopped = true, true
	r.logTPMHop(cur.p, t.Provider, cur.model, why)
	return hop, true
}

// preparePassthroughHop is the hop to p on route: the gateway path for Databricks Gemini, and the fixed body.
func (r *Router) preparePassthroughHop(in *http.Request, p *providers.Provider, route string, path *url.URL,
	model, dialect string, original []byte) (passthroughHop, error) {
	dbxGemini := dialect == providers.ProtocolGemini && p.Preset == providers.PresetDatabricks
	nextPath := *path
	if dbxGemini {
		var err error
		_, _, rest, _ := parsePassthrough(in.URL.Path)
		if nextPath.Path, nextPath.RawQuery, model, err = geminiGatewayCall(p, in.Method, rest, in.URL.Query()); err != nil {
			return passthroughHop{}, err
		}
	}
	body, _, model, geminiChat, err := fixPassthroughRequestBody(in, original, p, nextPath.Path, model, dialect,
		googleToolsHeader(in), dbxGemini)
	return passthroughHop{p, route, &nextPath, body, model, geminiChat}, err
}

func (r *Router) relayPassthrough(sw *statusWriter, in *http.Request, p *providers.Provider,
	resp *http.Response, model, dialect string, extra string) (string, string, string) {
	r.noteUnserved(p, resp)
	if err := flattenPassthroughResponse(resp, isChatCompletion(dialect, in.URL.Path)); err != nil {
		writeError(sw, http.StatusBadGateway, "proxy: "+p.Name+": "+err.Error())
		return model, extra, p.Name
	}
	if dialect == providers.ProtocolOpenAI || dialect == providers.ProtocolResponses {
		overflowRewrite(resp) // a no-op on every status but 400/413, so successful replies pay nothing
	}
	tail := teeUsageTail(resp, in, p, dialect)
	relayFor(sw, resp, p)
	if tail != nil {
		logLedgerUsage(in, p, ledgerModel(in, model), scrapeUsage(tail.Bytes(), dialect))
	}
	return model, extra, p.Name
}

func (r *Router) passthroughFallback(in *http.Request, origin, cur *providers.Provider, model, dialect string,
	tried map[string]bool, status int, cause error) (*providers.Provider, string) {
	fp := sessionFailoverProvider(in)
	if (origin.Preset != providers.PresetDatabricks && (fp == "" || fp != origin.Provider)) || model == "" {
		return nil, ""
	}
	reg, err := r.registry()
	if err != nil {
		return nil, ""
	}
	target := providers.Target{Provider: origin, Model: model}
	ladder := r.attempts(in, reg, target, false)
	for i := range ladder.rows {
		ladder.rows[i].Model = model // the requested id, not each profile's alias: siblings serve what the client asked
	}
	ladder.rankSiblings(0, r.now())
	for _, t := range ladder.rows {
		route, ok := r.siblingRoute(t, origin, model, dialect, tried)
		if !ok || !servesGoogleTools(t.Provider, googleToolsHeader(in)) {
			continue
		}
		tried[t.Provider.Name] = true
		r.noteFailure([]providers.Target{{Provider: cur, Model: model}, t}, 0, &fallbackError{error: cause, status: status})
		return t.Provider, route
	}
	return nil, ""
}

// siblingRoute is t's route for dialect when t is an untried, ready sibling of origin serving model.
func (r *Router) siblingRoute(t providers.Target, origin *providers.Provider, model, dialect string,
	tried map[string]bool) (string, bool) {
	if tried[t.Provider.Name] || t.Provider.Provider != origin.Provider || t.Provider.Preset != origin.Preset {
		return "", false
	}
	if _, ready, fresh := router.ServedListed(t.Provider, model, r.now()); fresh && !ready {
		return "", false
	}
	route, ok := t.Provider.Route(dialect)
	if !ok && dialect == providers.ProtocolGemini {
		route, ok = databricksGemini(t.Provider)
	}
	return route, ok
}

func isChatCompletion(dialect, path string) bool {
	return dialect == providers.ProtocolOpenAI && strings.HasSuffix(path, "chat/completions")
}

// flattenPassthroughResponse joins a chat reply's content-part arrays, reasoning items dropped, into plain text.
func flattenPassthroughResponse(resp *http.Response, chat bool) error {
	if !chat || resp.StatusCode != http.StatusOK {
		return nil
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
		resp.Body = &flatStream{src: bufio.NewReader(resp.Body), closer: resp.Body}
		return nil
	}
	return flattenGeminiResponse(resp)
}

// flatStream rewrites an SSE body line by line through translate.FlattenChatStreamLine.
type flatStream struct {
	src    *bufio.Reader
	closer io.Closer
	buf    []byte
	err    error
}

func (f *flatStream) Read(p []byte) (int, error) {
	for len(f.buf) == 0 && f.err == nil {
		var line []byte
		line, f.err = f.src.ReadBytes('\n')
		f.buf = translate.FlattenChatStreamLine(line)
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	if len(f.buf) == 0 && f.err != nil {
		return n, f.err
	}
	return n, nil
}

func (f *flatStream) Close() error { return f.closer.Close() }

const (
	effortNoneTTL = time.Hour
	effortNoneCap = 256
)

// sendHop sends one hop; known effort-refusing pairs send reasoning_effort "none" up front and fall back on 400.
func (r *Router) sendHop(in *http.Request, cur passthroughHop, target string,
	chat bool) (*http.Response, []byte, string, error) {
	if chat && !models.ResponsesOnly(cur.model) && r.effortRefused(cur.p.Name, cur.model) {
		if none, tools := withEffortNone(cur.body); none != nil && tools {
			resp, err := r.sendMethod(in, in.Method, cur.p, target, none, copyClientHeaders(in))
			if err != nil || resp.StatusCode != http.StatusBadRequest {
				return resp, none, " reasoning_effort=none", err
			}
			_ = resp.Body.Close()
			r.markEffortRefused(cur.p.Name, cur.model, false)
		}
	}
	resp, err := r.sendMethod(in, in.Method, cur.p, target, cur.body, copyClientHeaders(in))
	if err != nil || !chat {
		return resp, cur.body, "", err
	}
	resp, body, retried := r.retryWithoutEffort(in, cur.p, target, cur.model, resp, cur.body)
	return resp, body, retried, nil
}

// sendHopServing is sendHop that refuses a marked gateway-only model and marks one on its 403.
func (r *Router) sendHopServing(in *http.Request, cur passthroughHop, dialect string) (*http.Response, []byte, string, error) {
	// the endpoint is the body's model, else the one the path names (a marked endpoint with no model field)
	endpoint := ledgerModel(in, cur.model)
	if err := r.refuseGateway(cur.p, endpoint, cur.path.Path, in.URL.Path, cur.target()); err != nil {
		return nil, nil, "", err
	}
	resp, body, retried, err := r.sendHop(in, cur, cur.target(), isChatCompletion(dialect, cur.path.Path))
	if err == nil && r.learnGateway(providers.Target{Provider: cur.p, Model: endpoint}, resp) {
		drain(resp)
		return nil, nil, "", &gatewayRefusal{served.GatewayRefusal(endpoint)}
	}
	return resp, body, retried, err
}

// withEffortNone is body with reasoning_effort "none" (nil when not a JSON object) and whether it carries tools.
func withEffortNone(body []byte) ([]byte, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return nil, false
	}
	top["reasoning_effort"] = json.RawMessage(`"none"`) // deleting it leaves the model default, refused the same
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	_, tools := top["tools"]
	return out, tools
}

func effortKey(provider, model string) string { return provider + "\x00" + model }

func (r *Router) effortRefused(provider, model string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Before(r.effortNone[effortKey(provider, model)])
}

// markEffortRefused remembers (on) or forgets a pair; a write prunes expired entries and stays under effortNoneCap.
func (r *Router) markEffortRefused(provider, model string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := effortKey(provider, model)
	if !on {
		delete(r.effortNone, key)
		return
	}
	now := r.now()
	for k, until := range r.effortNone {
		if !now.Before(until) {
			delete(r.effortNone, k)
		}
	}
	if r.effortNone == nil {
		r.effortNone = map[string]time.Time{}
	}
	if _, ok := r.effortNone[key]; !ok && len(r.effortNone) >= effortNoneCap {
		return // full of live pairs: this one keeps the retry path
	}
	jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(effortNoneTTL)) // ±10% so pairs don't expire together
	r.effortNone[key] = now.Add(effortNoneTTL + jitter)
}

// retryWithoutEffort resends a chat body once with reasoning_effort "none" after a non-Responses-only 400 on tools.
func (r *Router) retryWithoutEffort(in *http.Request, p *providers.Provider, target, model string,
	resp *http.Response, body []byte) (*http.Response, []byte, string) {
	if resp.StatusCode != http.StatusBadRequest || models.ResponsesOnly(model) {
		return resp, body, ""
	}
	msg := strings.ToLower(string(peekBody(resp, 64<<10)))
	if !strings.Contains(msg, "function tools with reasoning_effort") {
		return resp, body, ""
	}
	stripped, _ := withEffortNone(body)
	if stripped == nil {
		return resp, body, ""
	}
	retry, err := r.sendMethod(in, in.Method, p, target, stripped, copyClientHeaders(in))
	if err != nil {
		return resp, body, ""
	}
	_ = resp.Body.Close()
	if retry.StatusCode < http.StatusMultipleChoices {
		r.markEffortRefused(p.Name, model, true)
	}
	fmt.Fprintf(r.log, "proxy: %s: model %s rejected function tools with reasoning_effort; retried with none\n",
		p.Name, agentToken(model))
	return retry, stripped, " reasoning_effort=none"
}

// copyClientHeaders returns a hook copying the client's non-hop, non-blocked headers onto the upstream request.
func copyClientHeaders(in *http.Request) func(http.Header) {
	listed := map[string]bool{} // headers the client's Connection value marks hop-by-hop
	for _, v := range in.Header.Values("Connection") {
		for _, name := range textutil.SplitCSV(v) {
			listed[http.CanonicalHeaderKey(name)] = true
		}
	}
	return func(h http.Header) {
		for k, vs := range in.Header {
			ck := http.CanonicalHeaderKey(k)
			if !hopHeaders[ck] && !noForward[ck] && !listed[ck] {
				h[ck] = append([]string(nil), vs...)
			}
		}
	}
}

// writeSendError answers a failed upstream send: 401 with a hint for auth failures, else 502.
func writeSendError(w http.ResponseWriter, p *providers.Provider, err error) {
	var failure *fallbackError
	if errors.As(err, &failure) && failure.auth {
		text := cmp.Or(failure.text, "authentication failed; "+authHint(p))
		writeError(w, http.StatusUnauthorized, "proxy: "+p.Name+": "+text)
		return
	}
	writeError(w, http.StatusBadGateway, "proxy: "+p.Name+": "+err.Error())
}

// usageTee is the bounded copy of a reply that its usage is scraped from.
type usageTee interface {
	io.Writer
	Bytes() []byte
}

// teeUsageTail wraps a metered 200 POST reply so its usage is captured; nil when not metered.
func teeUsageTail(resp *http.Response, in *http.Request, p *providers.Provider, dialect string) usageTee {
	if !metered(p) || in.Method != http.MethodPost || resp.StatusCode != http.StatusOK {
		return nil
	}
	var tail usageTee = &tailBuffer{}
	if dialect == providers.ProtocolGemini { // JSON member order does not pin usageMetadata after a long candidates list
		tail = &headTailBuffer{}
	}
	resp.Body = teeReadCloser{io.TeeReader(resp.Body, tail), resp.Body}
	return tail
}

// flattenGeminiResponse buffers a non-stream chat reply and joins its content parts into one string.
func flattenGeminiResponse(resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read upstream reply: %w", err)
	}
	if len(raw) > maxBody {
		return fmt.Errorf("upstream reply exceeds %d bytes", maxBody)
	}
	out := translate.FlattenChatContent(raw)
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(out)), int64(len(out))
	resp.Header.Del("Content-Length")
	return nil
}

// geminiTools strips the schema keys Google rejects from every tool's parameters; false when none changed.
func geminiTools(raw json.RawMessage) (json.RawMessage, bool) {
	var tools []map[string]json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return raw, false
	}
	changed := false
	for _, t := range tools {
		var fn map[string]json.RawMessage
		if json.Unmarshal(t["function"], &fn) != nil {
			continue
		}
		if params, ok := translate.GeminiSchema(fn["parameters"]); ok {
			fn["parameters"] = params
			t["function"], _ = json.Marshal(fn)
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(tools)
	return out, err == nil
}

// dropNonFunctionTools removes tools[] entries with no function object (custom, web_search): chat endpoints 400.
func (b proxyBody) dropNonFunctionTools() []byte {
	top := b.top
	var tools []map[string]json.RawMessage
	if json.Unmarshal(top["tools"], &tools) != nil {
		return b.raw
	}
	kept := make([]map[string]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		if fn := bytes.TrimSpace(t["function"]); len(fn) > 0 && fn[0] == '{' {
			kept = append(kept, t)
		}
	}
	if len(kept) == len(tools) {
		return b.raw
	}
	if len(kept) == 0 {
		delete(top, "tools")
		delete(top, "tool_choice")
		delete(top, "parallel_tool_calls")
	} else {
		top["tools"], _ = json.Marshal(kept)
	}
	return b.marshalTop()
}

// fixGeminiChat normalizes streaming options, tool choice, schemas, and thought signatures.
func (b proxyBody) fixGeminiChat() []byte {
	top := b.top
	changed := false
	if _, ok := top["stream_options"]; ok {
		delete(top, "stream_options")
		changed = true
	}
	if tc, ok := top["tool_choice"]; ok {
		if fixed, ok := translate.ChatToolChoice(tc); ok {
			top["tool_choice"], changed = fixed, true
		}
	}
	if fixed, ok := geminiTools(top["tools"]); ok {
		top["tools"], changed = fixed, true
	}
	changed = geminiSignatures(top, changed)
	if !changed {
		return b.raw
	}
	return b.marshalTop()
}

// marshalOr marshals v, or returns body when v cannot be encoded.
func marshalOr(v any, body []byte) []byte {
	if out, err := json.Marshal(v); err == nil {
		return out
	}
	return body
}

// outputTokenKeys are the top-level request keys that set an output cap on the OpenAI chat and Responses wires.
var outputTokenKeys = [...]string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// clampOutputTokens lowers any output cap above model's catalog limit, so the endpoint can't 400; else body as is.
func (b proxyBody) clampOutputTokens(model string) []byte {
	limits, ok := models.Limits(model)
	if !ok || limits.Output <= 0 || !clampCaps(b.top, limits.Output) {
		return b.raw
	}
	return b.marshalTop()
}

// clampCaps lowers every output cap in top above max to max; false when none changed.
func clampCaps(top map[string]json.RawMessage, max int) bool {
	changed := false
	for _, key := range outputTokenKeys {
		var asked float64
		if json.Unmarshal(top[key], &asked) != nil || asked <= float64(max) {
			continue
		}
		top[key], changed = json.RawMessage(strconv.Itoa(max)), true
	}
	return changed
}

// tailBuffer keeps the last tailCap bytes written, so a stream's closing usage chunk survives without buffering it all.
type tailBuffer struct{ buf []byte }

const tailCap = 256 << 10

// headTailBuffer keeps the first and last tailCap bytes written: usage sits in a stream's first and last events.
type headTailBuffer struct {
	head []byte
	tail tailBuffer
}

func (h *headTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := tailCap - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
		p = p[min(room, len(p)):]
	}
	_, _ = h.tail.Write(p)
	return n, nil
}

// Bytes returns the head followed by the retained tail, dropping an oversized middle.
func (h *headTailBuffer) Bytes() []byte {
	t := h.tail.buf
	return append(append([]byte(nil), h.head...), t[max(0, len(t)-tailCap):]...)
}

func (t *tailBuffer) Bytes() []byte { return t.buf }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*tailCap {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-tailCap:]...)
	}
	return len(p), nil
}

// scrapeUsage reads a passthrough reply's usage: Gemini usageMetadata, chat prompt/completion or responses tokens.
func scrapeUsage(body []byte, dialect string) ledgerUsage {
	if dialect == providers.ProtocolGemini {
		return scrapeGeminiUsage(body)
	}
	if u := scrapeChatUsage(body); u.input != 0 || u.output != 0 || u.cacheRead != 0 {
		return u
	}
	return scrapeLastUsage(body, "input_tokens", "output_tokens", "input_tokens_details")
}

// attemptsKey carries a passthrough's upstream-attempt counter into sendMethod (auth refresh replays count).
type attemptsKey struct{}

// passthroughModel is the request body's "model", or "" when absent or not JSON.
var passthroughModel = func(body []byte) string {
	var head struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &head)
	return head.Model
}

// passthroughDiag is the log suffix: request id, Retry-After, request bytes and, on an error, its code and message.
func passthroughDiag(resp *http.Response, reqBytes int, hint retry.ShouldRetry) string {
	var b strings.Builder
	for _, k := range []string{"X-Request-Id", "X-Databricks-Request-Id", "X-Databricks-Requestid", "Request-Id"} {
		if v := resp.Header.Get(k); v != "" {
			b.WriteString(" req=")
			b.WriteString(agentToken(v))
			break
		}
	}
	if v := resp.Header.Get("Retry-After"); v != "" {
		b.WriteString(" retry_after=")
		b.WriteString(agentToken(v))
	}
	if hint != retry.ShouldRetryUnset {
		b.WriteString(" should_retry=")
		b.WriteString(strconv.FormatBool(hint == retry.ShouldRetryYes))
	}
	if reqBytes > 0 {
		b.WriteString(" bytes=")
		b.WriteString(strconv.Itoa(reqBytes))
	}
	if resp.StatusCode >= 400 {
		b.WriteString(errDiag(peekBody(resp, 64<<10)))
	}
	return b.String()
}

// errDiag is the " err=<code> msg=<quoted message>" suffix of an upstream error body; msg= stays last on the line.
func errDiag(body []byte) string {
	var e struct {
		Code    string `json:"error_code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	out := ""
	if c := cmp.Or(e.Code, e.Error.Code, e.Error.Type); c != "" {
		out += " err=" + agentToken(c)
	}
	if m := logMessage(cmp.Or(e.Message, e.Error.Message)); m != "" {
		out += " msg=" + strconv.Quote(m)
	}
	return out
}

// logMessage is an upstream error message on one line: control characters dropped, capped at 160 runes.
func logMessage(s string) string {
	var b strings.Builder
	n := 0
	for _, c := range s {
		if n == 160 {
			break
		}
		if c >= 0x20 && c != 0x7f && (c < 0x80 || c > 0x9f) {
			b.WriteRune(c)
			n++
		}
	}
	return strings.TrimSpace(b.String())
}

// databricksGemini is a Databricks row's native Gemini base from its host.
func databricksGemini(p *providers.Provider) (string, bool) {
	if p.Preset != providers.PresetDatabricks {
		return "", false
	}
	if base := served.BaseURL(p.Host, providers.ProtocolGemini); base != "" {
		return base, true
	}
	return "", false
}

// safeRest rejects a passthrough tail that could climb out of the route: dot segments, empty segments, escapes.
func safeRest(rest string) error {
	if strings.ContainsAny(rest, "\\%?#\x00") || strings.Contains(rest, "//") || strings.HasPrefix(rest, "/") {
		return errors.New("proxy: passthrough path must be plain segments")
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "." || seg == ".." {
			return errors.New("proxy: passthrough path must not contain dot segments")
		}
	}
	return nil
}

// geminiPathModel is the model id the client's gemini path named, before the gateway rewrite; "" for another dialect.
func geminiPathModel(path, dialect string) string {
	if dialect != providers.ProtocolGemini {
		return ""
	}
	_, _, rest, _ := parsePassthrough(path)
	if m := geminiModelRE().FindStringSubmatch(rest); m != nil {
		return m[1]
	}
	return ""
}

// geminiModelRE finds <id> in any [version/]models/<id>:<method> path, native or gateway.
var geminiModelRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|/)models/([A-Za-z0-9._-]+):[A-Za-z]+$`)
})

// geminiCallRE is the one call agy's gateway mode makes: v1beta/models/<id>:(stream)GenerateContent.
var geminiCallRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^v1beta/models/([A-Za-z0-9._-]+):(generateContent|streamGenerateContent)$`)
})

// geminiGatewayCall maps an allowed POST call onto the row's wire id; the query keeps only alt=sse.
func geminiGatewayCall(p *providers.Provider, method, rest string, q url.Values) (path, query, model string, err error) {
	m := geminiCallRE().FindStringSubmatch(rest)
	if m == nil {
		return "", "", "", errors.New(
			"proxy: databricks gemini route serves only v1beta/models/<id>:(stream)GenerateContent",
		)
	}
	if method != http.MethodPost {
		return "", "", "", errors.New("proxy: databricks gemini route takes POST only")
	}
	model = p.WireModel(m[1])
	if q.Get("alt") == "sse" {
		query = "alt=sse"
	}
	return "v1beta/models/" + model + ":" + m[2], query, model, nil
}

// geminiThinking fits thinkingConfig to the model; the gemini-4 family rejects thinkingBudget and takes thinkingLevel.
func (b proxyBody) geminiThinking(model string) []byte {
	if strings.Contains(model, "gemini-4-") {
		return b.thinkingLevel()
	}
	return b.dropOffThoughts()
}

// thinkingLevel swaps thinkingBudget for thinkingLevel (<=2048 low, <=16384 medium, else high; -1 = model default).
func (b proxyBody) thinkingLevel() []byte {
	var gen map[string]json.RawMessage
	var think map[string]json.RawMessage
	var budget float64
	if json.Unmarshal(b.top["generationConfig"], &gen) != nil || json.Unmarshal(gen["thinkingConfig"], &think) != nil ||
		json.Unmarshal(think["thinkingBudget"], &budget) != nil {
		return b.raw
	}
	delete(think, "thinkingBudget")
	if budget >= 0 {
		level := "high"
		if budget <= 2048 {
			level = "low"
		} else if budget <= 16384 {
			level = "medium"
		}
		think["thinkingLevel"], _ = json.Marshal(level)
	}
	gen["thinkingConfig"], _ = json.Marshal(think)
	b.top["generationConfig"], _ = json.Marshal(gen)
	return b.marshalTop()
}

// dropOffThoughts removes includeThoughts when thinkingBudget is 0: Vertex rejects thoughts with thinking off.
func (b proxyBody) dropOffThoughts() []byte {
	top := b.top
	var gen map[string]json.RawMessage
	if json.Unmarshal(top["generationConfig"], &gen) != nil {
		return b.raw
	}
	var think map[string]json.RawMessage
	if json.Unmarshal(gen["thinkingConfig"], &think) != nil {
		return b.raw
	}
	var budget float64
	if _, ok := think["includeThoughts"]; !ok || json.Unmarshal(think["thinkingBudget"], &budget) != nil ||
		budget != 0 {
		return b.raw
	}
	delete(think, "includeThoughts")
	gen["thinkingConfig"], _ = json.Marshal(think)
	top["generationConfig"], _ = json.Marshal(gen)
	return b.marshalTop()
}

func geminiSignatures(top map[string]json.RawMessage, changed bool) bool {
	var msgs []map[string]json.RawMessage
	if json.Unmarshal(top["messages"], &msgs) != nil {
		return changed
	}
	for _, m := range msgs {
		var calls []map[string]json.RawMessage
		if json.Unmarshal(m["tool_calls"], &calls) != nil || !signCalls(calls) {
			continue
		}
		m["tool_calls"], _ = json.Marshal(calls)
		changed = true
	}
	if changed {
		top["messages"], _ = json.Marshal(msgs)
	}
	return changed
}

// signCalls adds the skip thought signature to each call lacking one; true when any changed.
func signCalls(calls []map[string]json.RawMessage) bool {
	touched := false
	for _, c := range calls {
		if c == nil { // a null entry: nothing to sign, and writing to it would panic
			continue
		}
		_, sig := c["thoughtSignature"]
		_, extra := c["extra_content"]
		if !sig && !extra {
			c["thoughtSignature"] = json.RawMessage(`"` + translate.SkipThoughtSignature + `"`)
			touched = true
		}
	}
	return touched
}

const statusClientClosed = 499

// writePassthroughSendError answers 499 when the client hung up (a cancelled hedge), else writeSendError.
func writePassthroughSendError(w http.ResponseWriter, in *http.Request, p *providers.Provider, err error) {
	if in.Context().Err() != nil {
		writeError(w, statusClientClosed, "proxy: client closed request")
		return
	}
	writeSendError(w, p, err)
}

var passthroughSafeRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ledgerModel names a passthrough ledger row: the body's model, else the endpoint in the path, else a route label.
func ledgerModel(in *http.Request, model string) string {
	if model != "" {
		return model
	}
	_, _, rest, _ := parsePassthrough(in.URL.Path)
	if m := geminiCallRE().FindStringSubmatch(rest); m != nil {
		return m[1]
	}
	segs := strings.Split(strings.TrimPrefix(rest, "v1/"), "/")
	if len(segs) == 2 && segs[1] == "invocations" && passthroughSafeRE.MatchString(segs[0]) {
		return segs[0]
	}
	kind := make([]string, 0, 2)
	for _, s := range segs[:min(len(segs), 2)] {
		if passthroughSafeRE.MatchString(s) {
			kind = append(kind, s)
		}
	}
	return "(passthrough:" + cmp.Or(strings.Join(kind, "/"), "unknown") + ")"
}
