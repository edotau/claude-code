package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/platform/audit"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

const (
	maxBody         = 64 << 20
	defaultCooldown = 30 * time.Second
	maxCooldown     = 5 * time.Minute
	coolPersistMin  = 5 * time.Second  // shorter holds stay in this process: not worth a quota.json write
	credTTL         = 60 * time.Second // providers.CredentialPresent cache: one keyring probe per provider per TTL
	// router.LoadState cache: quota.json is read at most once per TTL, not per request
	authStateTTL = 5 * time.Second
	oauthMissTTL = 5 * time.Second    // a missing sealed token is re-read at most this often, so a new seal shows soon
	oauthBeta    = "oauth-2025-04-20" // the anthropic-beta Claude Code sends with a subscription bearer token
)

// Router authenticates loopback clients and forwards each Messages request along its attempt ladder.
type Router struct {
	secret string
	client *http.Client
	log    io.Writer
	now    func() time.Time

	sessions *sessionStore // signed per-profile tokens, valid on every daemon of this config
	clients  *clientTokens // named long-lived editor tokens, hashes sealed in the vault
	inflight atomic.Int64
	draining atomic.Bool    // set by drain-if-idle: new requests are refused
	drainMu  sync.Mutex     // serializes drain-if-idle calls, so a busy one never clears another's drain
	scoped   bool           // a scoped proxy answers DrainPath; the shared daemon never drains
	bg       sync.WaitGroup // background state writes (cooling, quota-dead)

	regLoad  sync.Mutex // serializes providers.Load outside mu
	mu       sync.Mutex
	reg      *providers.Registry
	regStamp time.Time
	regRetry time.Time            // after a failed load, no new load before this instant
	cool     map[string]time.Time // provider → cooling-down until (after a 429); provider:model → a per-minute-token hold
	dead     map[string]time.Time // provider:model → quota-dead until (a hard 429: the key cannot use that model)
	deadAt   map[string]time.Time // provider:model → when its dead mark landed in quota.json
	cred     map[string]time.Time // provider name → present-credential cache expiry (credTTL)
	// provider → generation, bumped on invalidate so a stale in-flight probe never resurrects it
	credGen   map[string]int
	authState router.State // cached router.LoadState() for attempts: auth marks and persisted quota-dead models
	authAt    time.Time    // when authState was loaded
	authGen   int          // bumped by condemn: a load begun before its mark is not cached
	marked    map[string]bool
	// provider:endpoint pairs already recorded as deprecated by this process, guarded by mu
	deprecated map[string]bool
	used       map[string]profileUse // provider name → last request time and egress host, for the keepalive loop
	ka         keepalive
	files      map[string]fileEntry // scope|sha256 → uploaded file id (fileCacheTTL), guarded by mu
	// provider\x00model → until when its chat tools refuse reasoning_effort, so none goes up front; guarded by mu
	effortNone map[string]time.Time
	filesOff   string    // sha256 of the bearer the Files API refused; a new credential clears it
	filesTill  time.Time // filesOff holds until then (filesOffTTL)
	// cached vault CLAUDE_CODE_OAUTH_TOKEN ("" = none sealed), for the passthrough fallback
	oauthTok string
	oauthAt  time.Time         // oauthTok is valid until oauthAt+credTTL, a miss until oauthAt+oauthMissTTL
	oauth    func() string     // reads the sealed subscription token; a seam for tests
	headers  map[string]string // validated HARNESS_HEADERS, canonical names
	swapMu   sync.Mutex
	swapSeen map[string]time.Time // when each (profile, asked, served) swap was last logged, guarded by swapMu

	// provider:MenuID pairs served via the AI Gateway, and when each provider's record was last read; guarded by mu
	gateway   map[string]time.Time // gateway-only marks, keyed scope:MenuID; the value is when it was learned here
	gatewayAt map[string]time.Time

	advisorMu   sync.Mutex
	advisorHold map[string]time.Time // advisor source → held until (after a 429), guarded by advisorMu

	leases *opencode.Pool // warm opencode servers (LeasePath); nil on scoped routers, which answer it 404
}

// quotaDeadFor is how long a hard-quota model is skipped before the router tries it again.
const quotaDeadFor = 30 * time.Minute

func newRouter(secret string) *Router { return newRouterWith(secret, newMemorySessionStore) }

// newRouterWith builds a router whose session store comes from mk, so a scoped one never reads the daemon's files.
func newRouterWith(secret string, mk func(string, func() time.Time) *sessionStore) *Router {
	r := &Router{secret: secret, client: guardedClient(), log: os.Stderr, now: time.Now,
		cool: map[string]time.Time{}, dead: map[string]time.Time{}, deadAt: map[string]time.Time{},
		cred: map[string]time.Time{}, credGen: map[string]int{},
		marked: map[string]bool{}, deprecated: map[string]bool{},
		gateway: map[string]time.Time{}, gatewayAt: map[string]time.Time{}, used: map[string]profileUse{}, ka: newKeepalive(), oauth: providers.HeadlessOAuthToken}
	r.sessions = mk(secret, func() time.Time { return r.now() })
	r.clients = &clientTokens{load: loadClientHashes}
	r.headers = parseHeaders(os.Getenv(headersEnv), r.log)
	return r
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	req, ok := stripVia(w, req)
	if !ok || r.serveGate(w, req) {
		return
	}
	r.inflight.Add(1)
	defer r.inflight.Add(-1)
	if r.draining.Load() && !drainCleared(r) { // after the increment: a drain sees this request or it sees the drain
		r.refuse(w, req, http.StatusServiceUnavailable, "proxy: draining")
		return
	}
	req = r.leaseDispatch(r.admit(req))
	if prov, dialect, rest, ok := parsePassthrough(req.URL.Path); ok {
		r.passthrough(w, req, prov, dialect, rest)
		return
	}
	if session, ok := parseSystemOne(req.URL.Path); ok {
		r.systemOne(w, req, session)
		return
	}
	session, count, ok := parsePath(req.URL.Path)
	if !ok || req.Method != http.MethodPost {
		r.refuse(w, req, http.StatusNotFound, // the message is logged too, so the path is quoted here as well
			fmt.Sprintf("proxy: unsupported route %s %q (want POST /p/<provider>/v1/messages)", req.Method, req.URL.Path))
		return
	}
	start := r.now()
	sw := &statusWriter{ResponseWriter: w, rc: http.NewResponseController(w),
		meta: &reqMeta{route: modelToken(session), call: callMessages}}
	if count {
		sw.meta.call = callCountTokens
	}
	provider, model, attempts := r.route(sw, req, session, count)
	fmt.Fprintf(r.log, "%s %s %s %d %d %s%s%s%s%s\n", start.Format(time.RFC3339), modelToken(provider), modelToken(model), sw.status, attempts,
		time.Since(start).Round(time.Millisecond), reqDiag(sw.meta.plain, model)+sw.meta.diag(provider), viaDiag(req),
		dispatchDiag(req), addBroken(errDiag(sw.errBuf), brokenDiag(sw)))
	sw.abortIfBroken()
}

// withLaunchIdentity puts the launch's IdentityHeader (--user) on req's context for the credential mint.
func withLaunchIdentity(req *http.Request) *http.Request {
	if id := req.Header.Get(proxy.IdentityHeader); id != "" {
		return req.WithContext(providers.WithIdentity(req.Context(), providers.UserIdentity(id)))
	}
	return req
}

// refuse writes and logs an error for a request turned away before routing, which otherwise leaves no log line.
func (r *Router) refuse(w http.ResponseWriter, req *http.Request, status int, msg string) {
	// %q: the decoded path is client text, and a raw newline in it would forge a log line
	fmt.Fprintf(r.log, "%s refused %d %s %q: %s\n", r.now().Format(time.RFC3339), status, req.Method, req.URL.Path, msg)
	writeError(w, status, msg)
}

// serveGate answers the host check, health, session and auth-failure requests; true when it wrote the response.
func (r *Router) serveGate(w http.ResponseWriter, req *http.Request) bool {
	if !loopbackHost(req.Host) {
		r.refuse(w, req, http.StatusForbidden, "proxy: Host must be 127.0.0.1, localhost or [::1]")
		return true
	}
	if req.URL.Path == "/healthz" {
		r.health(w)
		return true
	}
	if helloProbe(req) { // Claude Code's keyless startup reachability check: answered here, never forwarded
		w.WriteHeader(http.StatusOK)
		return true
	}
	if secretRoute(req.URL.Path) {
		r.serveSecretRoute(w, req)
		return true
	}
	if req.URL.Path == proxy.RetryPath {
		r.serveRetry(w, req)
		return true
	}
	if r.scoped && req.URL.Path == proxy.DrainPath {
		serveDrain(r, w, req)
		return true
	}
	if !r.authorized(req) {
		r.refuseUnauthorized(w, req)
		return true
	}
	return false
}

// serveDrain answers POST DrainPath: 200 when idle (and now draining for good), 409 when busy.
func serveDrain(r *Router, w http.ResponseWriter, req *http.Request) {
	switch {
	case req.Method != http.MethodPost:
		r.refuse(w, req, http.StatusMethodNotAllowed, "proxy: POST only")
	case !r.secretOK(req):
		r.refuse(w, req, http.StatusUnauthorized, "proxy: missing or wrong client secret")
	case !drainIfIdle(r):
		r.refuse(w, req, http.StatusConflict, "proxy: busy")
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// drainIfIdle starts refusing requests when none is in flight; a busy router is left served.
func drainIfIdle(r *Router) bool {
	r.drainMu.Lock()
	defer r.drainMu.Unlock()
	if r.draining.Load() { // an earlier call drained it; rejected requests count in flight only for an instant
		return true
	}
	if r.inflight.Load() > 0 { // busy: leave admission open, so a busy proxy never refuses a request
		return false
	}
	r.draining.Store(true)
	if r.inflight.Load() > 0 {
		r.draining.Store(false)
		return false
	}
	return true
}

// drainCleared waits out a drain attempt in progress, then reports whether it left the router admitting.
func drainCleared(r *Router) bool {
	r.drainMu.Lock()
	defer r.drainMu.Unlock()
	return !r.draining.Load()
}

// helloProbe reports a HEAD or GET of /p/<profile>/api/hello.
func helloProbe(req *http.Request) bool {
	_, rest, ok := parseRoute(req.URL.Path)
	return ok && rest == "api/hello" && (req.Method == http.MethodHead || req.Method == http.MethodGet)
}

// stripClientAuth drops the proxy secret headers; Authorization survives only as the client's own credential.
func stripClientAuth(req *http.Request) {
	if req.Header.Get(proxy.ClientHeader) == "" {
		req.Header.Del("Authorization")
		req.Header.Del("X-Api-Key")
		req.Header.Del("X-Goog-Api-Key")
	}
	req.Header.Del(proxy.ClientHeader)
}

// fallbackError keeps audit metadata separate from upstream error text, which may contain credentials.
type fallbackError struct {
	error
	status int
	hard   bool   // a 429 that denies the model outright (quota 0), not a transient rate limit
	auth   bool   // the credential was condemned (login required or rejected after a re-mint)
	text   string // the 401 text after "proxy: <p>: " when the row names its own login command; else authHint's
}

func (e *fallbackError) Unwrap() error { return e.error }

// prevStatus is the upstream status a hop moved on from, kept so a refused later hop does not replace it.
type prevStatus struct {
	name, text string
	code       int
	retryAfter string
}

// relayOnRefusal answers the kept status and Retry-After when err is a gateway refusal of a later hop.
func (p prevStatus) relayOnRefusal(w http.ResponseWriter, err error) bool {
	if _, ok := errors.AsType[*gatewayRefusal](err); !ok || p.code == 0 {
		return false
	}
	if p.retryAfter != "" {
		w.Header().Set("Retry-After", p.retryAfter)
	}
	writeError(w, p.code, "proxy: "+p.name+": "+p.text)
	return true
}

// route resolves the target and walks the attempt ladder; it returns what the log line names.
func (r *Router) route(w *statusWriter, in *http.Request, session string, count bool) (string, string, int) {
	body, ok := readBody(w, in)
	if !ok {
		return session, "-", 0
	}
	decoded := decodeProxyBody(body)
	model := decoded.model
	if w.meta == nil {
		w.meta = &reqMeta{route: modelToken(session), call: callMessages}
	}
	w.meta.noteBody(model, decoded.top)
	if model == "" {
		writeError(w, http.StatusBadRequest, "proxy: request body must be JSON with a model")
		return session, "-", 0
	}
	reg, err := r.registry()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "proxy: "+err.Error())
		return session, model, 0
	}
	target, plain, ok := r.resolveTarget(w, in, reg, session, model)
	if !ok {
		return session, model, 0
	}
	clientModel := models.Strip1M(plain) // the ledger keeps the plain id; the row is the target's
	w.meta.plain, w.meta.route, in = clientModel, target.Provider.Name, withMeta(in, w.meta)
	clientAuth := in.Header.Get("Authorization") != "" || r.oauthToken() != ""
	if msg := unroutable(target.Provider, clientAuth); msg != "" {
		writeError(w, http.StatusBadRequest, "proxy: "+msg)
		return target.Provider.Name, target.Model, 0
	}
	ladder, ok := r.capLadder(w, in, r.attempts(in, reg, target, clientAuth), count)
	if !ok {
		return target.Provider.Name, target.Model, 0
	}
	return r.walkAttempts(w, in, decoded, ladder, clientModel, count)
}

type attemptLadder struct {
	rows        []providers.Target
	primary     providers.Target
	coolingFrom int
	ranked      bool
	spendCap    providers.SpendCap
}

// spareFor arms a TPM spare slot on the ladder's last row (when want), so a 429 there can hop once more.
func spareFor(r *Router, in *http.Request, t providers.Target, ladder attemptLadder, want bool) (*http.Request, *tpmSpareSlot) {
	if !want {
		return in, nil
	}
	spare := &tpmSpareSlot{find: func() (providers.Target, bool) { return r.tpmHop(in, t, ladder.lacks(r.now())) }}
	return in.WithContext(context.WithValue(in.Context(), tpmSpareKey{}, spare)), spare
}

func (r *Router) walkAttempts(w *statusWriter, in *http.Request, body proxyBody, ladder attemptLadder,
	clientModel string, count bool) (string, string, int) {
	var lastErr error
	tpmHopped := r.tpmFront(in, &ladder)
	for i := 0; i < len(ladder.rows); i++ { // indexed: a hard-quota failure inserts the demoted model right after t
		t := ladder.rows[i]
		if !count && r.spendCapRefused(w, in, ladder.spendCap, t.Provider) { // every hop, so a failover cannot dodge it
			return t.Provider.Name, t.Model, i + 1
		}
		last := i == len(ladder.rows)-1
		tin, spare := spareFor(r, in, t, ladder, last && !tpmHopped)
		done, err := r.try(w, tin, body, t, clientModel, count, last)
		if done {
			r.clearOnSuccess(t.Provider, w.status)
			return t.Provider.Name, t.Model, i + 1
		}
		if refusal, ok := errors.AsType[*gatewayRefusal](err); ok {
			if i == 0 { // the primary's refusal is final: no sibling, failover or replay
				writeError(w, http.StatusForbidden, "proxy: "+t.Provider.Name+": "+refusal.Error())
				return t.Provider.Name, t.Model, i + 1
			}
			continue // a marked sibling is unusable; keep the earlier error and try the next row
		}
		lastErr = err
		if r.noRetry(w, in, t, err) {
			return t.Provider.Name, t.Model, i + 1
		}
		r.advanceLadder(&ladder, i, err)
		if next, ok := spare.found(); ok { // failover moved on from the last row only because a spare exists
			ladder.rows, tpmHopped = append(ladder.rows, next), true
			r.logTPMHop(t.Provider, next.Provider, t.Model, "429 TPM")
		}
	}
	return exhausted(w, ladder.rows, lastErr)
}

// noRetry reports whether a failed try must end the walk: the client's context ended or bytes already went out.
func (r *Router) noRetry(w *statusWriter, in *http.Request, t providers.Target, err error) bool {
	if in.Context().Err() != nil {
		return true
	}
	if w.status == 0 {
		return false
	}
	if err != nil {
		fmt.Fprintf(r.log, "proxy: %s failed after forwarding: %v\n", t.Provider.Name, err)
	}
	return true
}

func (r *Router) advanceLadder(l *attemptLadder, i int, err error) {
	n := len(l.rows)
	l.rows = r.noteFailure(l.rows, i, err)
	if len(l.rows) != n {
		if i < l.coolingFrom {
			l.coolingFrom++
		}
		return
	}
	if l.ranked || i+2 >= n || l.primary.Provider.Preset != providers.PresetDatabricks ||
		l.rows[i].Provider.Preset != providers.PresetDatabricks || !retryableStatus(err) {
		return
	}
	l.rankSiblings(i+1, r.now())
	l.ranked = true
}

func retryableStatus(err error) bool {
	var failure *fallbackError
	return errors.As(err, &failure) && retryable[failure.status]
}

func (l attemptLadder) rankSiblings(start int, now time.Time) {
	reg := providers.Registry{Providers: make(map[string]*providers.Provider)}
	slots := make(map[string]int)
	var positions []int
	for i, t := range l.rows[start:] {
		p := t.Provider
		if p == l.primary.Provider || p.Preset != providers.PresetDatabricks || !models.SameModel(t.Model, l.primary.Model) {
			continue
		}
		slot := start + i
		reg.Providers[p.Name], slots[p.Name] = p, slot
		positions = append(positions, slot)
	}
	if len(positions) < 2 {
		return
	}
	// Eligibility is already fixed by the ladder; the ranker must only order these rows.
	q := router.WorkspaceQuery[struct{}]{
		Findings: func(*providers.Provider, string, string, time.Time) []struct{} { return nil },
		Cooling:  func(p *providers.Provider, _ time.Time) bool { return slots[p.Name] >= l.coolingFrom },
	}
	names, _, err := router.RankWorkspaces(&reg, q, now)
	if err != nil {
		return
	}
	ranked := make([]providers.Target, len(names))
	for i, name := range names {
		ranked[i] = l.rows[slots[name]]
	}
	for i, slot := range positions {
		l.rows[slot] = ranked[i]
	}
}

// noteFailure logs attempt i's failure; a hard-quota one returns the ladder with a demoted model inserted after i.
func (r *Router) noteFailure(ladder []providers.Target, i int, err error) []providers.Target {
	t := ladder[i]
	var failure *fallbackError
	isFailure := errors.As(err, &failure)
	if isFailure && failure.hard {
		if d, ok := r.demotion(t); ok {
			fmt.Fprintf(r.log, "proxy: %s %s is quota-dead for this key, demoting to %s\n", t.Provider.Name, t.Model,
				d.Model)
			audit.Log(audit.RouterFallback, t.Provider.Name, "status=429 quota; demoted to "+d.Model)
			return slices.Insert(ladder, i+1, d)
		}
	}
	if i < len(ladder)-1 {
		fmt.Fprintf(r.log, "proxy: %s %s failed, failing over: %v\n", t.Provider.Name, t.Model, err)
		if isFailure {
			detail := "connect error"
			if failure.status != 0 {
				detail = fmt.Sprintf("status=%d", failure.status)
			}
			audit.Log(audit.RouterFallback, t.Provider.Name, detail)
		}
	}
	return ladder
}

// attempts is the target then each usable fallback provider; cooling-down providers sink to the end.
func (r *Router) attempts(in *http.Request, reg *providers.Registry, target providers.Target, clientAuth bool) attemptLadder {
	if r.refuseGateway(target.Provider, target.Model) != nil { // a marked model is refused as asked: no demotion, cooling or sibling
		return attemptLadder{rows: []providers.Target{target}, primary: target, coolingFrom: 1, spendCap: reg.Routing.SpendCap}
	}
	out := r.failoverLadderFor(in, reg, target, clientAuth)
	for i, t := range out { // replace any model this key cannot use with its provider's next slot up front
		if r.isDead(t) {
			if d, ok := r.demotion(t); ok {
				r.noteSwap(t.Provider.Name, t.Model, d.Model, "quota-dead for this key")
				out[i] = d
			}
		}
	}
	state, _ := r.routeStateAt()
	now := r.now()
	out = confineLadder(in, withoutAuthMarked(state, now, out))
	r.mu.Lock()
	defer r.mu.Unlock()
	cooling := func(t providers.Target) bool { // this process's hold, else one another process persisted
		return now.Before(r.cool[t.Provider.Name]) || now.Before(state.CoolingUntil(router.AccountOf(t.Provider)))
	}
	sort.SliceStable(out, func(i, j int) bool { return !cooling(out[i]) && cooling(out[j]) })
	first := len(out)
	if target.Provider.Preset == providers.PresetDatabricks && first > 2 {
		first = sort.Search(first, func(i int) bool { return cooling(out[i]) })
	}
	return attemptLadder{rows: out, primary: target, coolingFrom: first, spendCap: reg.Routing.SpendCap}
}

// failoverLadderFor adds reg.Fallback plus, for auto-failover tokens, same-provider healthy siblings.
func (r *Router) failoverLadderFor(in *http.Request, reg *providers.Registry, target providers.Target, clientAuth bool) []providers.Target {
	out := []providers.Target{target}
	seen := map[*providers.Provider]bool{target.Provider: true}
	addRow := func(p *providers.Provider, checkListed bool) {
		if p == nil || seen[p] || unroutable(p, clientAuth) != "" || !r.credentialPresent(p) {
			return
		}
		ft, ok := providers.FailoverTarget(target.Provider, target.Model, p)
		if !ok {
			return
		}
		if checkListed && servedUnready(p, ft.Model, r.now()) {
			return
		}
		seen[p] = true
		out = append(out, ft)
	}
	for _, name := range reg.Fallback {
		addRow(reg.Providers[name], false)
	}
	for _, name := range sessionSiblings(in, reg, target) {
		addRow(reg.Providers[name], true)
	}
	return out
}

// servedUnready reports a fresh served listing that does not have the model ready.
func servedUnready(p *providers.Provider, model string, now time.Time) bool {
	_, ready, fresh := router.ServedListed(p, model, now)
	return fresh && !ready
}

// sessionSiblings is the target provider's profiles when the session token auto-fails-over within that provider.
func sessionSiblings(in *http.Request, reg *providers.Registry, target providers.Target) []string {
	if fp := sessionFailoverProvider(in); fp != "" && fp == target.Provider.Provider {
		return reg.ProfilesOf(fp)
	}
	return nil
}

// withoutAuthMarked drops targets whose provider has a live auth mark; when that empties the ladder it is kept whole.
func withoutAuthMarked(state router.State, now time.Time, out []providers.Target) []providers.Target {
	kept := make([]providers.Target, 0, len(out))
	for _, t := range out {
		if _, ok := state.AuthMarked(router.AccountOf(t.Provider), now); !ok {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return out
	}
	return kept
}

// routeStateAt is the route state, re-read from quota.json at most once per authStateTTL, plus when its read began.
func (r *Router) routeStateAt() (router.State, time.Time) {
	r.mu.Lock()
	now, state, at, gen := r.now(), r.authState, r.authAt, r.authGen
	fresh := state != nil && now.Sub(at) < authStateTTL
	r.mu.Unlock()
	if fresh {
		return state, at
	}
	state = router.LoadState() // read quota.json without holding mu
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.authGen == gen {
		r.authState, r.authAt = state, now
	}
	return state, now
}

// condemn records a provider as auth-dead in the route state; best-effort, the caller moves on regardless.
func (r *Router) condemn(p *providers.Provider, v providers.AuthVerdict) {
	ran, err := router.TryMarkAuth(router.AccountOf(p), "auth "+string(v)+": "+authHint(p))
	if err != nil || !ran {
		fmt.Fprintf(r.log, "proxy: mark %s auth-dead: %v\n", p.Name, cmp.Or(err, errors.New("state lock busy")))
		return
	}
	r.mu.Lock()
	r.marked[p.Name] = true
	r.authAt = time.Time{} // the next attempts() re-reads the state and sees the mark
	r.authGen++
	r.mu.Unlock()
}

// clearOnSuccess lifts a mark this process set once the provider answers with a 2xx.
func (r *Router) clearOnSuccess(p *providers.Provider, status int) {
	if status < 200 || status > 299 {
		return
	}
	r.mu.Lock()
	was := r.marked[p.Name]
	delete(r.marked, p.Name)
	r.mu.Unlock()
	if was {
		_ = router.ClearAuth(router.AccountOf(p)) // best-effort: the TTL backstop expires a missed clear
	}
}

// oauthToken is the vault's sealed subscription token, cached for credTTL, or oauthMissTTL when none is sealed.
func (r *Router) oauthToken() string {
	r.mu.Lock()
	ttl := credTTL
	if r.oauthTok == "" {
		ttl = oauthMissTTL
	}
	if !r.oauthAt.IsZero() && r.now().Sub(r.oauthAt) < ttl {
		tok := r.oauthTok
		r.mu.Unlock()
		return tok
	}
	r.mu.Unlock()
	tok := r.oauth()
	r.mu.Lock()
	r.oauthTok, r.oauthAt = tok, r.now()
	r.mu.Unlock()
	return tok
}

// try runs one attempt. done=false means nothing was written and err says why (the caller may fail over).
func (r *Router) try(w *statusWriter, in *http.Request, body proxyBody, t providers.Target, clientModel string,
	count, last bool) (bool, error) {
	// Databricks serving endpoints have no count_tokens path (400 BAD_REQUEST), so the estimate is answered here.
	route, ok := providers.AnthropicRoute(t.Provider, t.Model)
	body = r.withAdvisorTool(in, t, body, count, ok)
	if job, yes := r.anthropicSearchJob(t, body.raw, route, clientModel, last); yes && !count {
		return r.tryAnthropicSearch(w, in, body.raw, job)
	}
	body = flattenAdvisorHistory(t, body)
	if ok && (!count || t.Provider.Preset != providers.PresetDatabricks) && !searchOverChat(t.Provider, body.raw) {
		return r.tryAnthropic(w, in, body, t, route, clientModel, count, last)
	}
	if count {
		return answerCount(w, body.raw)
	}
	wire, servable, why := providers.WireFor(t.Provider, t.Model)
	if !servable {
		writeError(w, http.StatusBadRequest, why)
		return true, nil
	}
	if wire == providers.ProtocolResponses { // the translate path has no Responses wire
		writeError(w, http.StatusBadRequest, providers.ClaudeCodeError(t.Provider, t.Model).Error())
		return true, nil
	}
	return r.tryOpenAI(w, in, body.raw, t, clientModel, last)
}

func answerCount(w http.ResponseWriter, body []byte) (bool, error) {
	out, err := translate.CountTokens(body)
	if err != nil {
		return false, err
	}
	writeJSON(w, http.StatusOK, out)
	return true, nil
}

func (r *Router) tryAnthropic(w http.ResponseWriter, in *http.Request, body proxyBody, t providers.Target, route,
	clientModel string, count, last bool) (bool, error) {
	p := t.Provider
	url := served.EndpointURL(route, providers.ProtocolAnthropic, t.Model, false)
	if count {
		url += "/count_tokens"
	}
	if in.URL.RawQuery != "" {
		url += "?" + in.URL.RawQuery
	}
	if err := r.refuseGateway(p, t.Model, url); err != nil {
		return false, err
	}
	out, err := anthropicBody(t, body, r.rewriteFiles(in, p, route, body, count))
	if err != nil {
		return false, err
	}
	headers := func(h http.Header) {
		copyRequestHeaders(h, in.Header)
		dropDatabricksBetas(p, h)
		if p.Auth.Method() == providers.AuthCLI {
			r.passthroughAuth(h, in, route)
		}
	}
	hopIn := withFastHeader(in, !last, t.Model)
	resp, err := r.viaServing(t, url, func() (*http.Response, error) {
		return r.sendWithAuth(hopIn, p, func(credential string) (*http.Response, error) {
			return r.sendRequestBody(hopIn, http.MethodPost, p, url, out, headers, credential)
		})
	})
	if err != nil {
		return false, err
	}
	if moveOn, hard := r.failover(in, resp, t, last); moveOn {
		return false, &fallbackError{error: errors.New(resp.Status), status: resp.StatusCode, hard: hard}
	}
	if unserved(resp, p) {
		writeError(w, resp.StatusCode, unservedMessage(p, clientModel, t.Model, r.now()))
		drain(resp)
		return true, nil
	}
	r.relayAnthropic(w, in, p, resp, t.Model, count)
	return true, nil
}

func (r *Router) relayAnthropic(w http.ResponseWriter, in *http.Request, p *providers.Provider, resp *http.Response, model string, count bool) {
	if !count && metered(p) {
		var capture headTailBuffer
		orig := resp.Body
		resp.Body = teeReadCloser{io.TeeReader(orig, &capture), orig}
		relayFor(w, resp, p)
		logLedgerUsage(in, p, model, scrapeAnthropicUsage(capture.Bytes()))
		return
	}
	relayFor(w, resp, p)
}

func anthropicBody(t providers.Target, body, out proxyBody) (proxyBody, error) {
	if models.Has1M(out.model) && out.model != t.Model && !bytes.Equal(out.raw, body.raw) {
		// A file rewrite sorts the keys, so the exact key that withModel ensures will win.
		out.model = t.Model
	}
	return out.withModel(t.Model)
}

func (r *Router) tryOpenAI(w *statusWriter, in *http.Request, body []byte, t providers.Target, clientModel string,
	last bool) (bool, error) {
	p := t.Provider
	route, _ := p.Route(providers.ProtocolOpenAI)
	out, stream, err := translate.ToChatRequest(body, t.Model)
	if err != nil {
		return false, err
	}
	if ws := translate.WebSearchOf(body); ws != nil {
		return r.tryWebSearch(w, in, out, ws, t, clientModel, stream, last)
	}
	hdr := func(h http.Header) {
		h.Set("Content-Type", "application/json")
		if stream {
			h.Set("Accept", "text/event-stream")
		}
	}
	url := served.EndpointURL(route, providers.ProtocolOpenAI, t.Model, false)
	resp, err := r.viaServing(t, url, func() (*http.Response, error) {
		return r.sendMethod(in, http.MethodPost, p, url, out, hdr)
	})
	if err != nil {
		return false, err
	}
	if moveOn, hard := r.failover(in, resp, t, last); moveOn {
		return false, &fallbackError{error: errors.New(resp.Status), status: resp.StatusCode, hard: hard}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		writeJSON(w, resp.StatusCode, translate.FromChatError(resp.StatusCode, b))
		return true, nil
	}
	return r.relayChat(w, in, resp, t, clientModel, stream)
}

// sendMethod sends body with the provider's auth; a 401/403 refreshes the credential and replays once.
func (r *Router) sendMethod(in *http.Request, method string, p *providers.Provider, url string, body []byte,
	hdr func(http.Header)) (*http.Response, error) {
	return r.sendWithAuth(in, p, func(credential string) (*http.Response, error) {
		return r.sendRequest(in, method, p, url, body, hdr, credential)
	})
}

// sendWithAuth replays a rejected credential once re-minted: recovery, not a retry, so x-should-retry never gates it.
func (r *Router) sendWithAuth(in *http.Request, p *providers.Provider,
	do func(string) (*http.Response, error)) (*http.Response, error) {
	ctx := in.Context()
	send := do
	do = func(credential string) (*http.Response, error) {
		if m, _ := ctx.Value(metaKey{}).(*reqMeta); m != nil {
			m.sent, m.first = time.Now(), time.Time{} // per outbound send: a failed or replayed attempt wrote nothing
		}
		return send(credential)
	}
	r.touch(ctx, p.Name)
	sent, cerr := providers.Credential(ctx, p) // the exact credential this identity sends, so a replay never crosses it
	if cerr != nil {
		sent = ""
	}
	resp, err := do(sent)
	if err != nil {
		return nil, r.authFailure(ctx, p, err)
	}
	resp.Body = newIdleBody(resp.Body, idleTimeout) // before invalidToken's peek, so a stalled 400 body cannot hang
	if !authRejected(resp, p) {
		return resp, nil
	}
	drain(resp)
	resp, rejected, ok, err := replayReminted(ctx, p, sent, do)
	if err != nil || ok {
		return resp, err
	}
	r.invalidateCredential(p.Name) // before Refresh: a failure must not leave a stale "present" cached
	credential, err := providers.RefreshRejected(ctx, p, rejected)
	if err != nil {
		return nil, r.authFailure(ctx, p, err)
	}
	if resp, err = do(credential); err != nil {
		return nil, err
	}
	resp.Body = newIdleBody(resp.Body, idleTimeout)
	if rejectedAfterRemint(resp, p) { // a policy/WAF 403 is relayed to the client, never condemned
		drain(resp)
		return nil, r.condemned(ctx, p, providers.VerdictRejected, "credential rejected after re-mint")
	}
	return resp, nil
}

// replayReminted replays a peer's re-minted credential; ok is false when none exists or it is rejected.
func replayReminted(ctx context.Context, p *providers.Provider, sent string,
	do func(string) (*http.Response, error)) (resp *http.Response, rejected string, ok bool, err error) {
	if sent == "" {
		return nil, sent, false, nil
	}
	cur, cerr := providers.Credential(ctx, p)
	if cerr != nil || cur == "" || cur == sent {
		return nil, sent, false, nil
	}
	if resp, err = do(cur); err != nil {
		return nil, cur, false, err
	}
	resp.Body = newIdleBody(resp.Body, idleTimeout)
	if rejectedAfterRemint(resp, p) {
		drain(resp)
		return nil, cur, false, nil
	}
	return resp, cur, true, nil
}

func authRejected(resp *http.Response, p *providers.Provider) bool {
	if gatewayOnly403(resp, p) { // a workspace answer about the model, not the credential
		return false
	}
	return (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || invalidToken(resp, p)) &&
		p.Auth.HeaderStyle() != ""
}

func goStateWrite(r *Router, fn func()) {
	r.bg.Add(1)
	r.inflight.Add(1)
	finish := func() { r.inflight.Add(-1); r.bg.Done() }
	parallel.Go(func() { fn(); finish() }, func(error) {
		defer finish()
		fmt.Fprintln(r.log, "proxy: state write panicked")
	})
}

// stateWriteDrain allows the state lock's two-second wait plus a short write, without delaying shutdown indefinitely.
const stateWriteDrain = 3 * time.Second

func drainStateWrites(r *Router) {
	timer := time.NewTimer(min(stateWriteDrain, proxy.ShutdownDrain))
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for r.inflight.Load() != 0 {
		select {
		case <-tick.C:
		case <-timer.C:
			fmt.Fprintln(r.log, "proxy: state write drain timed out")
			return
		}
	}
}
