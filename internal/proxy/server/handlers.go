package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/tokenledger"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// retryable statuses move to the next attempt when nothing has been written to the client yet.
var retryable = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true, 529: true}

var loadRegistry = providers.Load

var persistCooling = router.MarkCooling

// authFailure condemns p when err's verdict says only a login can fix it (the router then moves on); else err as is.
func (r *Router) authFailure(ctx context.Context, p *providers.Provider, err error) error {
	v := providers.Verdict(err)
	if !v.Condemns() {
		return err
	}
	return r.condemned(ctx, p, v, "authentication failed ("+string(v)+")")
}

// condemned marks p auth-dead and returns the 401 failure, naming an oauth row's login command.
func (r *Router) condemned(ctx context.Context, p *providers.Provider, v providers.AuthVerdict, msg string) error {
	r.condemn(p, v)
	text := loginText(ctx, p, v)
	return &fallbackError{error: errors.New(cmp.Or(text, msg)), status: http.StatusUnauthorized, auth: true, text: text}
}

// loginText is an oauth row's client and log text for a condemned login, "" for other rows and the sp identity.
func loginText(ctx context.Context, p *providers.Provider, v providers.AuthVerdict) string {
	kind := providers.CredentialKind(ctx, p)
	if p.Auth.Type != providers.AuthOAuth || kind == providers.IdentitySP {
		return ""
	}
	login := providers.LoginCommand(p.Name)
	fallback := "no service principal is paired, so there was no fallback"
	switch {
	case providers.IdentityFrom(ctx) == providers.IdentityUser:
		fallback = "the service principal fallback was not used: this request required the user identity"
	case providers.SPPresent(p):
		fallback = "the paired service principal fallback was tried and failed"
	}
	return fmt.Sprintf("authentication failed (%s); run `%s`; %s", v, login, fallback)
}

// bodyPresize is the initial read buffer: the declared length plus bytes.MinRead (ReadFrom's free space), capped.
func bodyPresize(declared int64) int {
	if declared <= 0 {
		return 512
	}
	return int(min(declared, 1<<20)) + bytes.MinRead
}

// readBody reads the request body up to maxBody; a read error or an oversize body is written out and returns false.
func readBody(w http.ResponseWriter, in *http.Request) ([]byte, bool) {
	buf := bytes.NewBuffer(make([]byte, 0, bodyPresize(in.ContentLength)))
	_, err := buf.ReadFrom(io.LimitReader(in.Body, maxBody+1))
	body := buf.Bytes()
	if err != nil {
		writeError(w, http.StatusBadRequest, "proxy: read body: "+err.Error())
		return nil, false
	}
	if len(body) > maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "proxy: request body over 64MiB")
		return nil, false
	}
	return body, true
}

// invalidToken is a 400 "Invalid Token" on p; it peeks 256 bytes and leaves the body readable.
func invalidToken(resp *http.Response, p *providers.Provider) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	peek := peekBody(resp, 256)
	return providers.IsInvalidTokenResponse(p, resp.StatusCode, peek)
}

// peekBody reads up to n bytes of resp.Body and leaves the whole body readable again.
func peekBody(resp *http.Response, n int64) []byte {
	peek, _ := io.ReadAll(io.LimitReader(resp.Body, n))
	resp.Body = teeReadCloser{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	return peek
}

// credentialMarkers are lower-cased 403 body fragments naming a refused credential, not a policy or WAF block.
var credentialMarkers = []string{"invalid_token", "invalid_grant", "invalid_client", "invalid access token",
	"invalid token", "expired_token", "expired token", "token expired", "token has expired", "token is expired"}

// rejectedAfterRemint reports a 401, a 400 Invalid Token, or a 403 whose body or WWW-Authenticate names the credential.
func rejectedAfterRemint(resp *http.Response, p *providers.Provider) bool {
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		if strings.Contains(strings.ToLower(resp.Header.Get("WWW-Authenticate")), "invalid_token") {
			return true
		}
		peek := peekBody(resp, 4<<10)
		low := strings.ToLower(string(peek))
		for _, m := range credentialMarkers {
			if strings.Contains(low, m) {
				return true
			}
		}
		return false
	}
	return invalidToken(resp, p)
}

// failover marks denied models dead, cools rate-limited providers, and drains responses when moving on.
func (r *Router) failover(in *http.Request, resp *http.Response, t providers.Target, last bool) (moveOn, hard bool) {
	p := t.Provider
	r.noteUnserved(p, resp)
	if tooLong(resp) {
		return false, false
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		peek := peekBody(resp, 64<<10)
		if hard = providers.ModelDenied(string(peek)); hard {
			r.markDead(t)
			if r.mayDemote(t, resp) {
				drain(resp)
				return true, true
			}
		} else {
			r.coolDown(p, resp)
		}
		if tpmLimited(resp.StatusCode, peek) {
			r.coolModel(t, resp)
			last = last && !tpmSpare(in) // walkAttempts holds a workspace to hop to
		}
	}
	if last || !retryable[resp.StatusCode] || upstreamNoRetry(resp) {
		return false, hard
	}
	drain(resp)
	return true, hard
}

// mayDemote is true when t has a demotion target and the upstream did not say x-should-retry: false.
func (r *Router) mayDemote(t providers.Target, resp *http.Response) bool {
	_, ok := r.demotion(t)
	return ok && !upstreamNoRetry(resp)
}

// coolDown sinks p for resp's Retry-After (clamped) after a transient 429; a hold of coolPersistMin+ is also persisted.
func (r *Router) coolDown(p *providers.Provider, resp *http.Response) {
	now := r.now()
	d := retryAfter(resp.Header, now)
	until := now.Add(d)
	r.mu.Lock()
	r.cool[p.Name] = until
	r.mu.Unlock()
	if d < coolPersistMin {
		return
	}
	goStateWrite(r, func() {
		ran, err := persistCooling(router.AccountOf(p), until, now)
		if err != nil || !ran {
			fmt.Fprintf(r.log, "proxy: persist %s cooling: %v\n", p.Name, cmp.Or(err, errors.New("state lock busy")))
		}
	})
}

// promptTooLong is b's first "prompt is too long" with any ": N tokens > M maximum" tail, else nil; it only extracts.
func promptTooLong(b []byte) []byte {
	const head = "prompt is too long"
	i := bytes.Index(b, []byte(head))
	if i < 0 {
		return nil
	}
	end := i + len(head)
	j := end
	for _, part := range []string{": ", "", " tokens > ", "", " maximum"} { // "" is a run of digits
		n := len(part)
		if part == "" {
			for j+n < len(b) && b[j+n] >= '0' && b[j+n] <= '9' {
				n++
			}
		}
		if n == 0 || !bytes.HasPrefix(b[j:], []byte(part)) {
			return b[i:end]
		}
		j += n
	}
	return b[i:j]
}

// tooLong rewrites a 400 "prompt is too long" into the router's invalid_request_error, quoting only the limit text.
func tooLong(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	peek := peekBody(resp, 512)
	if !retry.IsContextOverflow(resp.StatusCode, string(peek)) {
		return false
	}
	m := promptTooLong(peek)
	if m == nil {
		return false
	}
	drain(resp)
	body := translate.ErrorBody(http.StatusBadRequest, string(m))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header = http.Header{"Content-Type": {"application/json"}}
	return true
}

// overflowTextMax caps the upstream error text overflowRewrite quotes (textutil.Truncate's unit).
const overflowTextMax = 1024

// overflowRewrite turns a 4xx context-overflow reply into the OpenAI-form error Copilot compacts on, keeping the text.
func overflowRewrite(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusRequestEntityTooLarge {
		return false
	}
	peek := peekBody(resp, 8<<10)
	if !retry.IsContextOverflow(resp.StatusCode, string(peek)) || promptTooLong(peek) != nil {
		return false
	}
	msg := textutil.Truncate(translate.UpstreamMessage(peek), overflowTextMax)
	drain(resp)
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"message": "prompt is too long: " + msg, "type": "invalid_request_error",
		"code": "context_length_exceeded", "param": "messages"}})
	if err != nil {
		return false
	}
	resp.StatusCode = http.StatusBadRequest
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header = http.Header{"Content-Type": {"application/json"}}
	return true
}

func retryAfter(h http.Header, now time.Time) time.Duration {
	d := defaultCooldown
	if got, ok := textutil.HeaderRetryAfter(h, now); ok && got > 0 {
		d = got
	}
	return min(d, maxCooldown)
}

// registryRetry spaces vault reloads after a failed load.
const registryRetry = 5 * time.Second

// registry reloads on vault mtime changes, keeping the last good table on a bad overlay or a busy vault.
func (r *Router) registry() (*providers.Registry, error) {
	var stamp time.Time
	if fi, err := os.Stat(vault.Path()); err == nil {
		stamp = fi.ModTime()
	}
	if reg, ok := r.cachedRegistry(stamp); ok {
		return reg, nil
	}
	r.regLoad.Lock() // one load at a time, without r.mu: a slow vault decrypt must not stall every request
	defer r.regLoad.Unlock()
	if reg, ok := r.cachedRegistry(stamp); ok { // another caller loaded it while this one waited
		return reg, nil
	}
	if prev, backoff := r.registryBackoff(); backoff {
		return prev, nil
	}
	reg, err := loadRegistry()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		if r.reg == nil {
			return nil, err
		}
		// regStamp stays behind and retries wait out registryRetry, so a bad overlay is neither cached nor hammered.
		r.regRetry = r.now().Add(registryRetry)
		fmt.Fprintf(r.log, "proxy: keeping previous registry (retry in %s): %v\n", registryRetry, err)
		return r.reg, nil
	}
	r.reg, r.regStamp, r.regRetry = reg, stamp, time.Time{}
	return reg, nil
}

// registryBackoff returns the previous registry while a failed load's retry window is still open.
func (r *Router) registryBackoff() (*providers.Registry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reg, r.reg != nil && r.now().Before(r.regRetry)
}

// cachedRegistry returns the loaded table when it matches the vault stamp.
func (r *Router) cachedRegistry(stamp time.Time) (*providers.Registry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reg, r.reg != nil && stamp.Equal(r.regStamp)
}

func presentedSecret(req *http.Request) string {
	got := req.Header.Get(proxy.ClientHeader)
	if got == "" {
		got = req.Header.Get("X-Api-Key")
	}
	if got == "" {
		got = req.Header.Get("X-Goog-Api-Key")
	}
	if got == "" {
		if tok, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer "); ok {
			got = tok
		}
	}
	return got
}

func (r *Router) secretOK(req *http.Request) bool {
	got := presentedSecret(req)
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(r.secret)) == 1
}

// authorized accepts the router secret anywhere, a session token on its profile's /p/ routes, or a client token.
func (r *Router) authorized(req *http.Request) bool {
	if r.secretOK(req) {
		return true
	}
	tok, profile := presentedSecret(req), profileOfPath(req.URL.Path)
	return r.sessions.accept(tok, profile) || r.clientAccepted(req, tok, profile)
}

// admit scopes a token to its profile set, drops the proxy auth headers, and honours the identity for launches only.
func (r *Router) admit(req *http.Request) *http.Request {
	launch := true
	if !r.secretOK(req) { // a session or client token: pin its profiles for the resolved target and fallbacks
		tok := presentedSecret(req)
		launch = !strings.HasPrefix(tok, clientTokenPf) // an editor's client token picks no identity
		c, _ := r.sessions.claims(tok)
		scope := c.FencedProfiles()
		if scope == nil { // a client token reaches only its path's profile
			scope = []string{profileOfPath(req.URL.Path)}
		}
		r.touch(req.Context(), scope...)
		ctx := context.WithValue(req.Context(), scopeKey{}, scope)
		ctx = context.WithValue(ctx, fenceKey{}, sessionFence{open: c.Open, names: c.Fence})
		// a fenced token never fails over: the sibling profiles of its provider lie outside the fence
		if c.Failover != "" && !c.Fenced() {
			ctx = context.WithValue(ctx, failoverProviderKey{}, c.Failover)
		}
		req = req.WithContext(ctx)
	}
	stripClientAuth(req)
	if launch {
		req = withLaunchIdentity(req)
	}
	return req
}

// refuseUnauthorized answers a request no credential admits: 403 for a client token out of scope, else 401.
func (r *Router) refuseUnauthorized(w http.ResponseWriter, req *http.Request) {
	if tok := presentedSecret(req); !r.clients.valid(tok) {
		w.Header().Set(proxy.RefusalHeader, proxy.RefusalSession) // the proxy's own refusal: no upstream ever saw it
		why := r.sessions.refusal(tok, profileOfPath(req.URL.Path))
		if c, ok := r.sessions.claims(tok); ok && !c.FenceAllows(profileOfPath(req.URL.Path)) {
			why = whyFenced
		}
		r.refuse(w, req, http.StatusUnauthorized, "proxy: missing or wrong client secret: "+why+
			" ("+proxy.RefusalSession+"; apiKeyHelper: claude-code resolve --secret --proxy)")
		return
	}
	if _, err := r.registry(); err != nil { // the scope check could not run: not the token's fault
		r.refuse(w, req, http.StatusServiceUnavailable, "proxy: provider registry unavailable: "+err.Error())
		return
	}
	r.refuse(w, req, http.StatusForbidden, "proxy: a client token reaches only /p/<Databricks serving profile>/ routes")
}

// clientAccepted reports a valid client token on a Databricks serving row's /p/<profile>/ route, never under /via/.
func (r *Router) clientAccepted(req *http.Request, tok, profile string) bool {
	if egress.PinnedHost(req.Context()) != "" || !validProfile(profile) || !r.clients.valid(tok) {
		return false
	}
	reg, err := r.registry()
	return err == nil && reg.ServingRow(profile) == nil
}

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

// unroutable explains why the router cannot serve p at all, or returns "".
func unroutable(p *providers.Provider, clientAuth bool) string {
	if p.Auth.Login != "" {
		return fmt.Sprintf("provider %s is the %s sign-in; only claude-code %s --profile %s can use it", p.Name,
			p.Auth.Login, p.Auth.Login, p.Name)
	}
	if p.Auth.Method() == providers.AuthCLI && !clientAuth {
		return fmt.Sprintf(
			"provider %s uses passthrough auth but the request carries no client credential; "+
				"launch it as the session provider (claude-code --profile %s) so its login reaches the router",
			p.Name,
			p.Name,
		)
	}
	_, a := p.Route(providers.ProtocolAnthropic)
	_, o := p.Route(providers.ProtocolOpenAI)
	if !a && !o {
		return fmt.Sprintf("provider %s has no anthropic or openai route (dialects: %s)", p.Name,
			strings.Join(p.Dialects(), ","))
	}
	return ""
}

// authHint names the remedy a rejected credential needs, picked by the provider's auth type.
func authHint(p *providers.Provider) string {
	a := p.Auth
	switch {
	// login refuses a pat row without the switch
	case p.Preset == providers.PresetDatabricks && a.Type == providers.AuthPAT:
		return "run `" + providers.LoginCommand(p.Name) + " --auth-type oauth`"
	case p.Preset == providers.PresetDatabricks || a.Type == providers.AuthOAuth || a.Type == providers.AuthM2M:
		return "run `" + providers.LoginCommand(p.Name) + "`"
	case a.Command != "":
		return "check the provider's auth.command"
	case (a.Type == providers.AuthKey || a.Type == providers.AuthPAT) && a.Env != "":
		return "run `claude-code vault set secrets " + a.Env + "`"
	}
	return "run `claude-code vault ls providers " + p.Name + "`"
}

func (r *Router) health(w http.ResponseWriter) {
	w.Header().Set(proxy.PIDHeader, strconv.Itoa(os.Getpid())) // lets a new router identify and replace this one
	w.Header().Set(proxy.HeaderBuild, textutil.BuildVersion())
	w.Header().Set(proxy.HeaderConfig, proxy.ConfigID())
	w.Header().Set(proxy.HeaderDispatchTag, "1")
	w.Header().Set(proxy.HeaderSessions, strconv.Itoa(r.sessions.count()))
	w.Header().Set(proxy.HeaderInflight, strconv.FormatInt(r.inflight.Load(), 10))
	if c := proxy.CacheSummary(); c != "" {
		w.Header().Set(proxy.HeaderCache, c)
	}
	if r.draining.Load() { // a drained proxy is no endpoint: health callers see it as down
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "draining\n")
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

func exhausted(w http.ResponseWriter, ladder []providers.Target, lastErr error) (string, string, int) {
	if len(ladder) == 0 { // confineLadder can empty the ladder when no fallback is in the session's profile
		writeError(w, http.StatusForbidden, "proxy: no provider in this session's scope is usable")
		return "", "", 0
	}
	t := ladder[len(ladder)-1]
	writeSendError(w, t.Provider, lastErr)
	return t.Provider.Name, t.Model, len(ladder)
}

// unserved reports a Databricks 400/404 saying the endpoint is missing or passthrough is unsupported for the model.
func unserved(resp *http.Response, p *providers.Provider) bool {
	if p.Preset != providers.PresetDatabricks || resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
		return false
	}
	body := strings.ToLower(string(peekBody(resp, 8<<10)))
	return strings.Contains(body, "does not exist") || strings.Contains(body, "passthrough is not supported")
}

// unservedMessage names the requested id, the wire id tried, the served Claude endpoints and any serving routes.
func unservedMessage(p *providers.Provider, requested, wire string, now time.Time) string {
	msg := fmt.Sprintf("proxy: %s does not serve model %q (tried endpoint %s)", p.Name, requested, wire)
	if s, ok := served.Load(p.Name); ok && s.Fresh(now) {
		var claude []string
		for _, m := range s.Models {
			if strings.HasPrefix(m.ID, models.DatabricksPrefix+"claude-") {
				claude = append(claude, m.ID)
			}
		}
		if len(claude) > 0 {
			msg += "; served Claude endpoints: " + strings.Join(claude, ", ")
		}
	}
	if routes := servingRoutes(requested, p.Name, now); len(routes) > 0 {
		msg += "; served on " + strings.Join(routes, ", ")
	}
	return msg
}

// servingRoutes lists fresh <provider>·<profile> registry rows serving model, excluding failed profile exclude.
func servingRoutes(model, exclude string, now time.Time) []string {
	reg, err := providers.Load()
	if err != nil {
		return nil
	}
	clean := models.Strip1M(strings.TrimSpace(model))
	if clean == "" {
		return nil
	}
	var out []string
	for _, name := range reg.Names() {
		if name == exclude {
			continue
		}
		p := reg.Row(name)
		if p != nil && rowServesModel(p, clean, now) {
			out = append(out, p.Account())
		}
	}
	return out
}

func rowServesModel(p *providers.Provider, model string, now time.Time) bool {
	wire := p.WireModel(model)
	if s, ok := served.Load(p.Name); ok {
		return s.Fresh(now) && listingServes(s.Models, model, wire)
	}
	if p.Preset == providers.PresetDatabricks {
		return false
	}
	for alias, id := range p.Models {
		if strings.EqualFold(alias, model) || id == model || id == wire || models.SameModel(id, model) {
			return true
		}
	}
	return false
}

func listingServes(list []served.ServedModel, model, wire string) bool {
	for _, m := range list {
		if m.IsReady() && (m.ID == model || m.ID == wire || models.SameModel(m.ID, model)) {
			return true
		}
	}
	return false
}

// spendCapHit is the 402 text once the session or day USD cap is spent; false when none is or the ledger is unreadable.
func (r *Router) spendCapHit(in *http.Request, c providers.SpendCap) (string, bool) {
	session := in.Header.Get("X-Claude-Code-Session-Id")
	if !c.On() || (c.DayUSD == nil && session == "") {
		return "", false
	}
	sess, day, err := tokenledger.SpendTotals(session, r.now())
	if err != nil {
		fmt.Fprintf(r.log, "proxy: spend cap unchecked: %v\n", err) // fails open; doctor reports it
		return "", false
	}
	var hit, field string
	switch {
	case c.SessionUSD != nil && sess >= *c.SessionUSD:
		hit, field = fmt.Sprintf("session spend %s reached the sessionUSD cap %s", providers.FormatUSD(sess), providers.FormatUSD(*c.SessionUSD)), "sessionUSD"
	case c.DayUSD != nil && day >= *c.DayUSD:
		hit, field = fmt.Sprintf("today's spend %s reached the dayUSD cap %s", providers.FormatUSD(day), providers.FormatUSD(*c.DayUSD)), "dayUSD"
	default:
		return "", false
	}
	return "proxy: " + hit + " (" + proxy.RefusalSpendCap + "; raise it with claude-code configure routing spendCap." + field + "=<usd>)", true
}

func writeSpendCap(w http.ResponseWriter, msg string) {
	w.Header().Set(proxy.RefusalHeader, proxy.RefusalSpendCap)
	writeError(w, http.StatusPaymentRequired, msg)
}

// spendCapRefused answers a metered call with 402 once a cap is spent; true when it answered.
func (r *Router) spendCapRefused(w http.ResponseWriter, in *http.Request, c providers.SpendCap, p *providers.Provider) bool {
	if !metered(p) {
		return false
	}
	msg, hit := r.spendCapHit(in, c)
	if hit {
		writeSpendCap(w, msg)
	}
	return hit
}

// capLadder drops metered rows once a cap is spent; false means none was left and the 402 is written.
func (r *Router) capLadder(w http.ResponseWriter, in *http.Request, l attemptLadder, count bool) (attemptLadder, bool) {
	if count {
		return l, true
	}
	msg, hit := r.spendCapHit(in, l.spendCap)
	if !hit {
		return l, true
	}
	var kept []providers.Target
	cooling := 0
	for i, t := range l.rows {
		if metered(t.Provider) {
			continue
		}
		kept = append(kept, t)
		if i < l.coolingFrom {
			cooling++
		}
	}
	if len(kept) == 0 {
		writeSpendCap(w, msg)
		return l, false
	}
	l.rows, l.coolingFrom = kept, cooling
	return l, true
}
