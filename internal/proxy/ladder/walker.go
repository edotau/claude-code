// Package ladder walks the try ladder of one proxy call: same model, ordered logins, one usage row at the end.
package ladder

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/msg"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

const (
	defaultMaxTries = 8
	maxBufferedBody = 64 << 20
	unservedHold    = 24 * time.Hour
	shortLimitWait  = 10 * time.Second    // the longest a short subscription limit is waited out before its replay
	deprecatedHold  = 30 * 24 * time.Hour // listings hide a deprecated model, so no call would renew a shorter mark
	reasonRefused   = "refused"
	reasonCooldown  = "cooldown"
)

// Sender reaches one target; *upstream.Caller satisfies it.
type Sender interface {
	Do(ctx context.Context, req upstream.Request) (*upstream.Response, error)
	Remint(ctx context.Context, login route.LoginID) bool
}

// UsageSink persists the call's single usage row; *ledger.Store satisfies it.
type UsageSink interface {
	AppendAndIndex(ctx context.Context, row meter.UsageRow) error
}

// QuotaRecorder is the subset of *quota.Tracker the walker writes and reads.
type QuotaRecorder interface {
	Available(login route.LoginID, model route.ModelID, now time.Time) (bool, time.Time)
	Record429(login route.LoginID, model route.ModelID, headers http.Header, now time.Time) error
	RecordQuotaExhausted(login route.LoginID, model route.ModelID, reset, now time.Time) error
	RecordHeaders(login route.LoginID, model route.ModelID, headers http.Header, now time.Time) error
	RecordFailure(login route.LoginID, model route.ModelID, retryAfter time.Duration, now time.Time) error
	RecordAuthFailure(login route.LoginID, now time.Time) error
	RecordSuccess(login route.LoginID, model route.ModelID, now time.Time) error
	RecordSubscription(
		login route.LoginID, model route.ModelID, a meter.SubscriptionAnswer, p meter.SubscriptionPolicy, now time.Time,
	) (int, error)
}

// gatewayRecorder is optional on a QuotaRecorder: *quota.Tracker has it, and a recorder without it keeps Record429.
type gatewayRecorder interface {
	RecordGateway(login route.LoginID, model route.ModelID, a meter.GatewayAnswer, now time.Time) error
}

// StateRecorder is the subset of *inventory.StateStore the walker writes.
type StateRecorder interface {
	MarkModelCooldown(login route.LoginID, model route.ModelID, statusCode int, reason string, until time.Time) error
}

// Config wires a Walker; Codecs and Sender are required, the recorders are optional.
type Config struct {
	Codecs  *dialect.Registry
	Sender  Sender
	Ledger  UsageSink
	Quota   QuotaRecorder
	State   StateRecorder
	Billing func(route.LoginID) meter.Billing
	// Subscription reads the billing rules' utilization bars per answer, so a changed overlay needs no restart;
	// nil takes the defaults.
	Subscription func() meter.SubscriptionPolicy
	// Snapshot runs once at the start of Serve and returns the Config the whole walk uses, so every hook of one
	// request reads the same registry and catalog; nil walks with this Config as is.
	Snapshot func(context.Context) Config
	// Profiles is sent with each hop so the caller resolves its endpoint from the same snapshot; nil uses the caller's.
	Profiles upstream.Profiles
	MaxTries int
	Now      func() time.Time
	OnError  func(error) // bookkeeping failures (ledger, quota, state); never fails the call
	// Served maps a hop's catalog model to the id its provider serves (registry.ServedModel); nil sends it as is.
	Served func(route.Resolved) route.ModelID
	// Surface resolves a proxied hop's upstream endpoint surface when target.Surface is SurfaceProxy.
	Surface func(route.Resolved) route.Surface
	// Thinking names the thinking shapes a hop's model accepts (the catalog's ModelMeta.Thinking); nil changes nothing.
	Thinking func(route.Resolved) route.ThinkingMode
	// MaxOutput is a hop model's output-token cap (ModelMeta.MaxOutput); nil or 0 relays the asked limit.
	MaxOutput func(route.Resolved) int
	// SchemaDrop names tool-schema keywords a hop's model rejects (ModelMeta.SchemaDrop); nil changes nothing.
	SchemaDrop func(route.Resolved) []string
	// ContentParts says a hop's model answers with content as typed parts (ModelMeta.ContentParts); nil relays as sent.
	ContentParts func(route.Resolved) bool
	// TextCalls says a hop's model may write a tool call as text (ModelMeta.TextCalls); nil makes no call from text.
	TextCalls func(route.Resolved) bool
	// OnUnserved runs when the upstream classifies a model call as deprecated or unserved; nil skips matrix updates.
	OnUnserved func(route.Resolved, *upstream.CallError)
	// OnLimitHit runs on every 429 or quota answer, report-only, so real limit shapes get recorded; nil skips it.
	OnLimitHit func(route.Resolved, *upstream.CallError)
}

// Walker serves calls; it is safe for concurrent use.
type Walker struct{ cfg Config }

// Call is one client request; Body is in Wire and is never logged.
type Call struct {
	ID       string
	Wire     route.Wire
	Body     []byte
	Header   http.Header
	Stream   bool
	Plan     route.RoutePlan
	Agent    route.AgentID
	Dispatch ids.DispatchID
	Try      int // the dispatch's try the caller's token names; 0 when unknown
	Session  string
	// AgentType is the roster agent type a warm worker names for the turn; empty when the caller sent none.
	AgentType string
}

// Result is what the walk did; the same facts are on the ledger row.
type Result struct {
	Status int
	Served *route.Resolved
	Tries  []meter.TrySummary
	Losses []loss.Loss
	Usage  meter.Usage
	Err    *upstream.CallError
	Row    meter.UsageRow
}

// NewWalker validates cfg and fills defaults.
func NewWalker(cfg Config) (*Walker, error) {
	if cfg.Codecs == nil || cfg.Sender == nil {
		return nil, errors.New("ladder: walker needs codecs and a sender")
	}
	return &Walker{cfg: withDefaults(cfg)}, nil
}

// withDefaults fills the optional fields; Serve runs it on each Snapshot result too, which NewWalker never sees.
func withDefaults(cfg Config) Config {
	if cfg.MaxTries <= 0 {
		cfg.MaxTries = defaultMaxTries
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OnError == nil {
		cfg.OnError = func(error) {}
	}
	return cfg
}

// Order puts hops whose login or model is held after the available ones, keeping plan order within each group.
func (w *Walker) Order(hops []route.Hop) []route.Hop {
	if w.cfg.Quota == nil {
		return append([]route.Hop(nil), hops...)
	}
	now := w.cfg.Now()
	ready := make([]route.Hop, 0, len(hops))
	var held []route.Hop
	for _, h := range hops {
		if ok, _ := w.available(h.Route, now); ok {
			ready = append(ready, h)
		} else {
			held = append(held, h)
		}
	}
	return append(ready, held...)
}

// Serve walks the plan, writes exactly one reply to rw and records one ledger row.
func (w *Walker) Serve(ctx context.Context, call Call, rw http.ResponseWriter) Result {
	if w.cfg.Snapshot != nil {
		w = &Walker{cfg: withDefaults(w.cfg.Snapshot(ctx))}
	}
	start := w.cfg.Now()
	out := newClientWriter(rw)
	if call.Stream && call.Wire == route.WireGemini && earlyHeadersAfter > 0 {
		out.early = time.Now().Add(earlyHeadersAfter)
	}
	res := Result{}
	src, err := w.cfg.Codecs.For(call.Wire)
	if err != nil {
		res.Err = &upstream.CallError{Kind: upstream.ErrUsage, Reason: "wire", Cause: err}
		writeError(out, call.Wire, res.Err)
		return w.settle(ctx, call, res, out, start)
	}
	res.Err = w.walk(ctx, call, src, out, &res)
	if res.Err != nil && !out.wrote {
		setRetryAfter(out, w.RetryAfter(w.sessionHops(call.Plan), res.Err))
		writeError(out, call.Wire, res.Err)
	}
	return w.settle(ctx, call, res, out, start)
}

func (w *Walker) walk(ctx context.Context, call Call, src dialect.Codec, out *clientWriter, res *Result) *upstream.CallError {
	hops := call.Plan.Hops
	if w.cfg.Quota != nil {
		hops = w.Order(hops)
	}
	if len(hops) == 0 {
		return &upstream.CallError{Kind: upstream.ErrUnserved, Reason: "no_target", Message: call.Plan.Reason}
	}
	var reminted, waited map[string]bool
	var last, refused *upstream.CallError
	var tried route.ProviderID
	sent, onSub := 0, w.onSubscription(call.Plan)
	for i := 0; i < len(hops) && sent < w.cfg.MaxTries; i++ {
		hop := hops[i]
		if w.skipMetered(hop.Route, onSub, res) || w.skipHeld(hop.Route, res) {
			continue
		}
		sent++
		tried, onSub = hop.Route.Provider, onSub || w.bills(hop.Route) == meter.BillingSubscription
		last = w.attempt(ctx, call, src, hop.Route, out, res)
		if last == nil {
			served := hop.Route
			res.Served = &served
			if w.cfg.Quota != nil {
				w.report(w.recordSuccess(served, w.cfg.Now()))
			}
			return nil
		}
		if w.apiRefused(hop.Route, last) {
			refused = last // billing rule 7: the client reads Anthropic's own message when no later hop serves
		}
		if reminted == nil {
			reminted, waited = map[string]bool{}, map[string]bool{}
		}
		switch w.after(ctx, hop.Route, last, out, reminted, waited) {
		case stepReplay:
			i--
			sent--
		case stepStop:
			return last
		}
	}
	if sent == 0 {
		return &upstream.CallError{Kind: upstream.ErrUpstream, Reason: reasonCooldown, StatusCode: http.StatusServiceUnavailable}
	}
	if refused != nil && tried != route.ProviderAnthropic {
		return refused // rules 2-6 keep the last Anthropic answer; only another provider's failure yields to it
	}
	return last
}

// apiRefused is billing rule 7's trigger: a metered Anthropic login answered 400, 401 or 403 as auth or quota class.
func (w *Walker) apiRefused(t route.Resolved, ce *upstream.CallError) bool {
	if ce == nil || w.cfg.Billing == nil || t.Provider != route.ProviderAnthropic || w.cfg.Billing(t.Login) != meter.BillingAPI {
		return false
	}
	switch ce.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return ce.Kind == upstream.ErrAuth || ce.Kind == upstream.ErrQuota
	}
	return false
}

// onSubscription reports whether the plan's lead hop bills a subscription login: the session runs on it (D1).
func (w *Walker) onSubscription(plan route.RoutePlan) bool {
	lead, ok := plan.Primary()
	return ok && w.bills(lead.Route) == meter.BillingSubscription
}

// metered reports whether a hop bills per use; magnitude is local and free, so D1 keeps it as the last hop.
func (w *Walker) metered(t route.Resolved) bool {
	return t.Provider != route.ProviderMagnitude && w.bills(t).Charged()
}

// skipMetered records a metered hop as skipped, unsent, in a session on a subscription login: a failure there never
// moves the session to a metered login (D1); the hold is recorded and the client gets the error.
func (w *Walker) skipMetered(t route.Resolved, onSub bool, res *Result) bool {
	if !onSub || !w.metered(t) {
		return false
	}
	slog.Info("ladder: metered hop skipped in a subscription session", "login", t.Login, "model", t.DisplayModel())
	res.Tries = append(res.Tries, meter.TrySummary{
		Hop: len(res.Tries) + 1, Provider: string(t.Provider), Profile: string(t.Profile),
		Model: string(t.Model), Wire: string(t.Wire), Error: "skipped: metered login in a subscription session",
	})
	return true
}

// sessionHops are the plan's hops the walk may send, so Retry-After never counts a hop D1 skips.
func (w *Walker) sessionHops(plan route.RoutePlan) []route.Hop {
	if !w.onSubscription(plan) {
		return plan.Hops
	}
	return slices.DeleteFunc(slices.Clone(plan.Hops), func(h route.Hop) bool { return w.metered(h.Route) })
}

// skipHeld records a hop held since the plan was made (often by an earlier hop of this call) as skipped, unsent.
func (w *Walker) skipHeld(t route.Resolved, res *Result) bool {
	if w.cfg.Quota == nil {
		return false
	}
	ok, until := w.available(t, w.cfg.Now())
	if ok {
		return false
	}
	res.Tries = append(res.Tries, meter.TrySummary{
		Hop: len(res.Tries) + 1, Provider: string(t.Provider), Profile: string(t.Profile),
		Model: string(t.Model), Wire: string(t.Wire), Error: "skipped: held until " + until.UTC().Format(time.RFC3339),
	})
	return true
}

// RetryAfter is how long a client should wait: the upstream's Retry-After, else the soonest end when every hop is held.
func (w *Walker) RetryAfter(hops []route.Hop, ce *upstream.CallError) time.Duration {
	wait := time.Duration(0)
	if ce != nil {
		wait = ce.RetryAfter
	}
	if w.cfg.Quota == nil || len(hops) == 0 {
		return wait
	}
	now := w.cfg.Now()
	var soonest time.Time
	for _, h := range hops {
		ok, until := w.available(h.Route, now)
		if ok {
			return wait
		}
		if soonest.IsZero() || until.Before(soonest) {
			soonest = until
		}
	}
	return max(wait, soonest.Sub(now))
}

// HeldRoutes lists the plan's quota-skipped routes as hops, so a plan with none admitted still names its holds.
func HeldRoutes(plan route.RoutePlan) []route.Hop {
	var hops []route.Hop
	for _, sk := range plan.Skipped {
		if sk.Gate != "quota" || !sk.Route.Valid() {
			continue
		}
		hop := route.Hop{Route: route.Resolved{Login: sk.Route.Login(), Model: sk.Route.Model()}}
		if !slices.ContainsFunc(hops, func(h route.Hop) bool { return h.Route == hop.Route }) {
			hops = append(hops, hop)
		}
	}
	return hops
}

type step int

const (
	stepNext step = iota
	stepReplay
	stepStop
)

// after decides what follows a failed try: replay once after a re-mint or a short subscription limit, move on, or stop.
func (w *Walker) after(
	ctx context.Context, t route.Resolved, ce *upstream.CallError, out *clientWriter, reminted, waited map[string]bool,
) step {
	if out.wrote || ctx.Err() != nil {
		return stepStop
	}
	key := w.hopKey(t)
	if ce.Kind == upstream.ErrAuth && ce.StatusCode != http.StatusForbidden && !reminted[key] && w.remint(ctx, t) {
		reminted[key] = true
		return stepReplay
	}
	rule := w.noteFailure(t, ce)
	if rule == meter.BillingRuleRetry && !waited[key] && out.pause(ctx, ce.RetryAfter) {
		waited[key] = true
		return stepReplay
	}
	if ce.MovesOn() || ce.Reason == reasonRefused {
		return stepNext
	}
	switch rule {
	case meter.BillingRuleHold, meter.BillingRuleAuth, meter.BillingRuleAPI:
		return stepNext // the rule moved the login's traffic; x-should-retry: false must not strand this request
	}
	return stepStop
}

// attempt runs one try and appends its summary; nil means the client received the answer.
func (w *Walker) attempt(
	ctx context.Context, call Call, src dialect.Codec, target route.Resolved, out *clientWriter, res *Result,
) *upstream.CallError {
	began := w.cfg.Now()
	ce, status, firstMS, rep := w.exchange(ctx, call, src, target, out, res, began)
	if ce == nil || out.wrote {
		res.Losses = append(res.Losses, rep.Items...)
	}
	durMS := w.cfg.Now().Sub(began).Milliseconds()
	sum := meter.TrySummary{
		Hop: len(res.Tries) + 1, Provider: string(target.Provider), Profile: string(target.Profile),
		Model: string(target.Model), Wire: string(target.Wire), StatusCode: status,
		FirstTokenMS: min(max(int64(0), firstMS), max(int64(0), durMS)), DurationMS: durMS,
	}
	if ce != nil {
		if ctx.Err() != nil {
			ce.Kind, ce.Reason = upstream.ErrCanceled, ""
		}
		sum.ErrorKind, sum.Error = ce.Kind, ce.Reason
		if ce.Message != "" {
			sum.Error = cmp.Or(ce.Reason, string(ce.Kind)) + ": " + ce.Message
		}
		// A failure after the upstream answered has no status of its own; keep the one the upstream sent.
		if ce.StatusCode != 0 {
			sum.StatusCode = ce.StatusCode
		}
	}
	res.Tries = append(res.Tries, sum)
	return ce
}

func (w *Walker) exchange(
	ctx context.Context, call Call, src dialect.Codec, target route.Resolved,
	out *clientWriter, res *Result, began time.Time,
) (*upstream.CallError, int, int64, loss.Report) {
	dst, err := w.cfg.Codecs.For(target.Wire)
	if err != nil {
		return &upstream.CallError{Kind: upstream.ErrUsage, Reason: reasonRefused, Cause: err}, 0, 0, loss.Report{}
	}
	wireModel := target.Model
	if w.cfg.Served != nil {
		wireModel = w.cfg.Served(target)
	}
	body, rep, err := requestFor(src, dst, call, wireModel)
	if err != nil {
		return &upstream.CallError{Kind: upstream.ErrUsage, Reason: reasonRefused, Cause: err}, 0, 0, rep
	}
	body, rep = w.fitModel(dst, target, body, rep)
	wireTarget := target
	wireTarget.Model = wireModel
	req := upstream.Request{Target: wireTarget, Body: body, Header: call.Header, Stream: call.Stream, Profiles: w.cfg.Profiles}
	var resp *upstream.Response
	out.whileWaiting(ctx, func() { resp, err = w.cfg.Sender.Do(ctx, req) })
	if err != nil {
		return upstream.AsCallError(err), 0, 0, rep
	}
	if w.cfg.Quota != nil {
		w.report(w.recordHeaders(target, resp.Header, w.cfg.Now()))
	}
	setLossHeader(out, rep)
	var usage meter.Usage
	var relayed loss.Report
	var ce *upstream.CallError
	var firstAt time.Time
	tools, plain := w.replyShape(src, dst, target, call.Body)
	if call.Stream {
		usage, relayed, firstAt, ce = relayStream(ctx, src, dst, resp, out, plain, w.cfg.Now, tools...)
	} else {
		usage, relayed, firstAt, ce = relayBuffered(src, dst, resp, out, plain, w.cfg.Now, tools...)
	}
	res.Usage = mergeUsage(res.Usage, usage)
	if ce == nil && w.subscription(target) { // after the relay, so a stored reading never delays the first byte
		limits := upstream.ReadSubscription(resp.Header, w.cfg.Now())
		w.noteSubscription(target, target.Model, meter.SubscriptionAnswer{Limits: limits})
	}
	var firstMS int64
	if !firstAt.IsZero() {
		firstMS = max(int64(0), firstAt.Sub(began).Milliseconds())
	}
	return ce, resp.StatusCode, firstMS, rep.With(relayed.Items...)
}

// fitModel applies the hop's surface and catalog facts (thinking shape, output cap, schema keywords).
func (w *Walker) fitModel(dst dialect.Codec, target route.Resolved, body []byte, rep loss.Report) ([]byte, loss.Report) {
	var fit loss.Report
	if f, ok := dst.(dialect.SurfaceFitter); ok {
		if surf := w.targetSurface(target); surf != "" {
			body, fit = f.FitSurface(body, surf)
			rep = rep.With(fit.Items...)
		}
	}
	if f, ok := dst.(dialect.ThinkingFitter); ok && w.cfg.Thinking != nil {
		body, fit = f.FitThinking(body, w.cfg.Thinking(target))
		rep = rep.With(fit.Items...)
	}
	if f, ok := dst.(dialect.ParamFitter); ok && w.cfg.Thinking != nil {
		body, fit = f.FitParams(body, w.cfg.Thinking(target))
		rep = rep.With(fit.Items...)
	}
	if f, ok := dst.(dialect.TokenCapper); ok && w.cfg.MaxOutput != nil {
		body, fit = f.CapTokens(body, w.cfg.MaxOutput(target))
		rep = rep.With(fit.Items...)
	}
	if f, ok := dst.(dialect.SchemaFitter); ok && w.cfg.SchemaDrop != nil {
		body, fit = f.DropSchemaKeywords(body, w.cfg.SchemaDrop(target))
		rep = rep.With(fit.Items...)
	}
	return body, rep
}

func (w *Walker) targetSurface(t route.Resolved) route.Surface {
	if t.Surface != "" && t.Surface != route.SurfaceProxy {
		return t.Surface
	}
	if w.cfg.Surface != nil {
		if s := w.cfg.Surface(t); s != "" && s != route.SurfaceProxy {
			return s
		}
	}
	switch t.Provider {
	case route.ProviderDatabricks:
		return route.SurfaceServing
	case route.ProviderAIGateway:
		return route.SurfaceGateway
	}
	return t.Surface
}

// requestFor relays same-wire bytes untouched unless the hop names another model; otherwise it translates.
func requestFor(src, dst dialect.Codec, call Call, model route.ModelID) ([]byte, loss.Report, error) {
	if src.Wire() == dst.Wire() {
		return withModel(call.Body, src.Wire(), model), loss.Report{}, nil
	}
	req, rep, err := src.DecodeRequest(call.Body)
	if err != nil {
		return nil, rep, err
	}
	req.Model, req.Stream = model, call.Stream
	out, enc, err := dst.EncodeRequest(req)
	return out, rep.With(enc.Items...), err
}

// withModel rewrites only the top-level model when it differs; Gemini carries the model in the path instead.
func withModel(body []byte, wire route.Wire, model route.ModelID) []byte {
	if wire == route.WireGemini || model == "" {
		return body
	}
	return dialect.WithTopLevelModel(body, model)
}

// replyShape returns the offered tools when the model may write a call as text, and whether to write the reply again.
func (w *Walker) replyShape(src, dst dialect.Codec, target route.Resolved, body []byte) ([]msg.ToolDef, bool) {
	same := src.Wire() == dst.Wire()
	if w.cfg.TextCalls != nil && w.cfg.TextCalls(target) {
		if req, _, err := src.DecodeRequest(body); err == nil {
			return req.Tools, same
		}
	}
	return nil, same && w.cfg.ContentParts != nil && w.cfg.ContentParts(target)
}

// relayBuffered relays one whole reply; plain writes a same-wire reply again in the wire's plain shape.
func relayBuffered(
	src, dst dialect.Codec, resp *upstream.Response, out *clientWriter, plain bool, now func() time.Time,
	tools ...msg.ToolDef,
) (meter.Usage, loss.Report, time.Time, *upstream.CallError) {
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBufferedBody+1))
	if err != nil {
		return meter.Usage{}, loss.Report{}, time.Time{}, upstream.AsCallError(err)
	}
	if len(data) > maxBufferedBody {
		return meter.Usage{}, loss.Report{}, time.Time{}, &upstream.CallError{Kind: upstream.ErrUpstream, Reason: "too_large"}
	}
	firstAt := now()
	var usage meter.Usage
	if decoded, _, err := dst.DecodeResponse(data); err == nil {
		usage = decoded.Usage
	}
	body, rep, err := dialect.TranslateResponse(dst, src, data, tools...)
	if plain && resp.StatusCode < 300 {
		body, rep, err = dialect.NormalizeResponse(dst, data, tools...)
	}
	if err != nil {
		return usage, rep, firstAt, &upstream.CallError{Kind: upstream.ErrUpstream, Reason: "translate_response", Cause: err}
	}
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(resp.StatusCode)
	if _, err := out.Write(body); err != nil {
		return usage, rep, firstAt, &upstream.CallError{Kind: upstream.ErrCanceled, Cause: err}
	}
	return usage, rep, firstAt, nil
}

// noteFailure writes the hold or mark one failed try earns and returns the billing rule that fired, 0 for none.
func (w *Walker) noteFailure(t route.Resolved, ce *upstream.CallError) int {
	now := w.cfg.Now()
	rule := 0
	if w.cfg.Quota != nil {
		rule = w.noteQuota(t, ce, now)
	}
	if rule == 0 && w.apiRefused(t, ce) {
		rule = meter.BillingRuleAPI
		slog.Info("ladder: billing rule", "rule", rule, "login", t.Login, "status", ce.StatusCode, "kind", ce.Kind,
			"message", textx.Truncate(ce.Message, 300))
	}
	if w.cfg.OnLimitHit != nil && (ce.StatusCode == http.StatusTooManyRequests || ce.Kind == upstream.ErrQuota) {
		w.cfg.OnLimitHit(t, ce)
	}
	if w.cfg.State == nil || ce.StatusCode == 0 {
		return rule
	}
	if ce.Kind == upstream.ErrUnserved {
		hold := unservedHold
		if ce.Reason == upstream.ReasonDeprecated && namesModel(ce.Message, t) {
			hold = deprecatedHold // only when the provider's text names this model, not a deprecated parameter
		}
		if ce.Reason == upstream.ReasonDeprecated {
			slog.Info("ladder: provider answered deprecated", "login", t.Login, "model", t.DisplayModel(),
				"hold", hold, "message", textx.Truncate(ce.Message, 300))
		}
		w.report(w.cfg.State.MarkModelCooldown(t.Login, t.Model, ce.StatusCode, ce.Reason, now.Add(hold)))
		if w.cfg.OnUnserved != nil && (ce.Reason != upstream.ReasonDeprecated || namesModel(ce.Message, t)) {
			w.cfg.OnUnserved(t, ce)
		}
	}
	return rule
}

// bills is the hop login's billing kind; unknown when no Billing hook is wired.
func (w *Walker) bills(t route.Resolved) meter.Billing {
	if w.cfg.Billing == nil {
		return meter.BillingUnknown
	}
	return w.cfg.Billing(t.Login)
}

// subscription reports whether the hop bills a subscription login, whose answers carry the unified limit headers.
func (w *Walker) subscription(t route.Resolved) bool {
	return w.cfg.Quota != nil && w.bills(t) == meter.BillingSubscription
}

// noteSubscription applies the subscription billing rules to one answer and logs the rule that fired; model scopes
// the answer (empty: the whole login).
func (w *Walker) noteSubscription(t route.Resolved, model route.ModelID, a meter.SubscriptionAnswer) int {
	var policy meter.SubscriptionPolicy
	if w.cfg.Subscription != nil {
		policy = w.cfg.Subscription()
	}
	rule, err := w.cfg.Quota.RecordSubscription(t.Login, model, a, policy, w.cfg.Now())
	w.report(err)
	if rule != 0 {
		slog.Info("ladder: billing rule", "rule", rule, "login", t.Login, "model", t.DisplayModel(),
			"scope", cmp.Or(string(model), "login"), "status", a.Limits.Status, "utilization", a.Limits.Peak(),
			"retry_after", a.RetryAfter)
	}
	return rule
}

// limitModel is the model a limit answer holds: the called one when the answer names it or is per-minute tokens,
// else empty for the whole login (D2, as RecordGateway's PerModel).
func limitModel(t route.Resolved, ce *upstream.CallError) route.ModelID {
	if ce.Reason == upstream.ReasonTPM || (ce.Message != "" && namesModel(ce.Message, t)) {
		return t.Model
	}
	return ""
}

// pause waits out a short subscription limit before its one replay, ten seconds at most; false when the call ended.
func pause(ctx context.Context, wait time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(min(max(wait, time.Second), shortLimitWait)):
		return true
	}
}

// namesModel reports whether a provider message names the called model by its plain or served id.
func namesModel(message string, t route.Resolved) bool {
	m := strings.ToLower(message)
	return strings.Contains(m, strings.ToLower(string(t.Model))) || strings.Contains(m, strings.ToLower(t.DisplayModel()))
}

// noteQuota holds the login on a plain 429, a transport failure or a 401/403; the model on the rest of the hold class.
// A subscription login's limits go through the billing rules instead; the rule that fired is returned.
func (w *Walker) noteQuota(t route.Resolved, ce *upstream.CallError, now time.Time) int {
	if w.subscription(t) && ce.Holds() {
		return w.noteSubscription(t, limitModel(t, ce), meter.SubscriptionAnswer{
			Limits: upstream.ReadSubscription(ce.Header, now), Limited: true,
			Quota: ce.Kind == upstream.ErrQuota, RetryAfter: ce.RetryAfter,
		})
	}
	if ce.Gateway.Seen() && ce.Holds() && w.recordGateway(t, meter.GatewayAnswer{
		Limits: ce.Gateway, Quota: ce.Kind == upstream.ErrQuota, PerModel: ce.Reason == upstream.ReasonTPM,
	}, now) {
		return 0
	}
	switch ce.Kind {
	case upstream.ErrRateLimit:
		model := route.ModelID("")
		if ce.Reason == upstream.ReasonTPM {
			model = t.Model
		}
		w.report(w.record429(t, model, ce.Header, now))
	case upstream.ErrQuota:
		model := t.Model
		if ce.Reason == upstream.ReasonBudgetExceeded {
			model = ""
		}
		w.report(w.recordQuotaExhausted(t, model, now.Add(ce.RetryAfter), now))
	case upstream.ErrUpstream, upstream.ErrTimeout:
		// A codec or size failure is ours, not the upstream's; it earns no hold.
		if ce.Kind == upstream.ErrUpstream && ce.StatusCode < 500 && ce.Reason != upstream.ReasonTransport {
			return 0
		}
		// A refused dial or TLS failure is the login's host; an answered 5xx or a slow reply is the model's.
		model := t.Model
		if ce.StatusCode == 0 && ce.Reason == upstream.ReasonTransport && ce.Kind == upstream.ErrUpstream {
			model = ""
		}
		w.report(w.recordFailure(t, model, ce.RetryAfter, now))
	case upstream.ErrAuth:
		if ce.StatusCode == http.StatusForbidden && t.Provider.IsDatabricksWorkspace() && t.Model != "" {
			w.report(w.recordFailure(t, t.Model, max(ce.RetryAfter, 5*time.Minute), now))
		} else if ce.StatusCode == http.StatusUnauthorized || ce.StatusCode == http.StatusForbidden {
			w.report(w.recordAuthFailure(t, now))
			if w.subscription(t) {
				slog.Info("ladder: billing rule", "rule", meter.BillingRuleAuth, "login", t.Login, "status", ce.StatusCode,
					"reason", ce.Reason)
				return meter.BillingRuleAuth
			}
		}
	}
	return 0
}

func (w *Walker) report(err error) {
	if err != nil {
		w.cfg.OnError(err)
	}
}

// settle records the one ledger row of the call, partial usage included, even when the client hung up.
func (w *Walker) settle(ctx context.Context, call Call, res Result, out *clientWriter, start time.Time) Result {
	res.Status = out.status
	at := w.cfg.Now()
	row := meter.UsageRow{
		Schema: 1, ID: "proxy:" + call.ID, Timestamp: at.UTC(), Source: meter.SourceProxy,
		Agent: string(call.Agent), AgentType: call.AgentType, Billing: meter.BillingUnknown, Usage: res.Usage,
		Dispatch: call.Dispatch, Try: call.Try, SessionID: call.Session,
		DurationMS: at.Sub(start).Milliseconds(), Tries: res.Tries, Losses: res.Losses,
	}
	if t, ok := rowTarget(call, res); ok {
		row.Provider, row.Profile, row.Model = string(t.Provider), string(t.Profile), string(t.Model)
		if w.cfg.Billing != nil {
			row.Billing = w.cfg.Billing(t.Login)
		}
	}
	// A stream that failed after its first byte still reached the client and counts as a request.
	if res.Served != nil || out.wrote {
		row.Usage.Requests = max(row.Usage.Requests, 1)
		if n := len(res.Tries); n > 0 {
			row.FirstTokenMS = res.Tries[n-1].FirstTokenMS
		}
	}
	res.Row = row
	if w.cfg.Ledger != nil {
		w.report(w.cfg.Ledger.AppendAndIndex(context.WithoutCancel(ctx), row))
	}
	return res
}

// rowTarget names the served target, else the last one tried, else the plan's primary.
func rowTarget(call Call, res Result) (route.Resolved, bool) {
	if res.Served != nil {
		return *res.Served, true
	}
	if n := len(res.Tries); n > 0 {
		t := res.Tries[n-1]
		p := route.ProviderID(t.Provider)
		return route.Resolved{Provider: p, Profile: route.ProfileID(t.Profile),
			Login: p.Login(route.ProfileID(t.Profile)), Model: route.ModelID(t.Model)}, true
	}
	if hop, ok := call.Plan.Primary(); ok {
		return hop.Route, true
	}
	return route.Resolved{}, false
}
