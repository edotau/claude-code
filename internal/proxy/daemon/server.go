// Package daemon is the loopback proxy listener: wire endpoints, /healthz, mask.sock and the proxy.json lifecycle.
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/ladder"
	"github.com/edotau/claude-code/internal/proxy/team"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

const (
	// DefaultAddr is the shared daemon's loopback address; a busy port falls back to a free loopback port.
	DefaultAddr        = "127.0.0.1:18765"
	defaultMaxBody     = 32 << 20
	drainTimeout       = 2 * time.Minute
	retireDrainTimeout = 30 * time.Minute // background stream drain after FD handoff; exits at once when inflight is 0
	retireIdleGrace    = 2 * time.Second  // keep-alive conns get one Connection: close reply before idle ones are closed
)

// PlanInput is what the planner sees of one call; the body is not passed.
type PlanInput struct {
	Agent         route.AgentID
	Wire          route.Wire
	Model         route.ModelID
	Profile       route.ProfileID
	TargetProfile route.ProfileID
	Surface       route.Surface
	Claims        auth.SessionClaims
	Dispatch      ids.DispatchID
	Team          team.Team
}

// Planner turns a call into its try ladder; the CLI injects one built on routing/pick.
type Planner interface {
	Plan(ctx context.Context, in PlanInput) (route.RoutePlan, error)
}

// retryPacer names the soonest hold end among held hops; *ladder.Walker satisfies it.
type retryPacer interface {
	RetryAfter(hops []route.Hop, ce *upstream.CallError) time.Duration
}

// Walker serves one call; *ladder.Walker satisfies it.
type Walker interface {
	Serve(ctx context.Context, call ladder.Call, rw http.ResponseWriter) ladder.Result
}

// Sessions validates client tokens; *session.Store satisfies it.
type Sessions interface {
	Validate(token string) (auth.SessionClaims, error)
	Count() int
}

// Config wires a Server; Walker, Planner and Sessions are required.
type Config struct {
	Addr             string
	Listener         net.Listener // pre-adopted inherited loopback listener; nil binds Addr on Listen
	StateDir         string
	Walker           Walker
	Planner          Planner
	Pin              func(context.Context) context.Context // one overlay snapshot per call for Planner and Walker
	Sessions         Sessions
	Teams            *team.Teams
	ReloadTeams      func() (*team.Teams, error) // optional mtime-triggered reloader for proxy-teams overlay
	ReloadWatchPath  string                      // file path watched for mtime changes (e.g. vault-v1.db)
	Leases           servers.LeaseManager        // C13: the opencode pool, injected; nil when none
	Workers          WorkerRunner                // persistent RPC worker pool (pi), injected; nil when none
	Dispatches       DispatchManager             // daemon-owned detached dispatches, injected; nil when none
	GraphSync        GraphSyncFunc               // debounced background codegraph+memory sync, injected; nil when none
	GraphDebounce    time.Duration               // quiet window before running a queued graph sync; default 3s
	JevUpstream      string                      // optional Open-Jev base URL forwarded on loopback /v1/systemone
	Mask             *MaskServer
	SpawnReplacement func(ctx context.Context, listenerFile *os.File) (int, error)
	ExeHash          string
	BuildStamp       string
	MaxBody          int64
	Logf             func(format string, args ...any)
}

// Server is one running daemon.
type Server struct {
	cfg          Config
	started      time.Time
	ln           net.Listener
	http         *http.Server
	graph        *graphScheduler
	jev          *jevForwarder
	teamsRel     *teamReloader
	inflight     atomic.Int64
	status       atomic.Value // servers.ServerStatus
	handoffMu    sync.Mutex
	handedOffPID int
	admit        admission
	retiring     atomic.Bool
	retireCh     chan struct{}
	retireOnce   sync.Once
	once         sync.Once
}

// New validates cfg; it binds nothing until Listen.
func New(cfg Config) (*Server, error) {
	if cfg.Walker == nil || cfg.Planner == nil || cfg.Sessions == nil {
		return nil, errors.New("daemon: server needs a walker, a planner and sessions")
	}
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = defaultMaxBody
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	s := &Server{cfg: cfg, retireCh: make(chan struct{})}
	if cfg.Mask != nil {
		cfg.Mask.SetHandoff(s.gatedHandoff, s.Retire, func() { s.recoverEndpoints(context.Background()) })
	}
	if cfg.GraphSync != nil {
		s.graph = newGraphScheduler(cfg.GraphSync, cfg.GraphDebounce, cfg.Logf)
	}
	if cfg.JevUpstream != "" {
		s.jev = newJevForwarder(cfg.JevUpstream, cfg.StateDir, cfg.Logf)
	}
	if cfg.Teams != nil || cfg.ReloadTeams != nil {
		s.teamsRel = newTeamReloader(cfg.Teams, cfg.ReloadWatchPath, 0, cfg.ReloadTeams, cfg.Logf)
	}
	s.status.Store(servers.ServerSpawning)
	return s, nil
}

// Listen adopts cfg.Listener (or InheritListenerFDEnv), else binds the configured loopback address (or a free port).
func (s *Server) Listen(ctx context.Context) error {
	if s.cfg.Listener != nil {
		s.ln = s.cfg.Listener
		return nil
	}
	if inherited, err := ClaimInheritedListener(); err != nil {
		return err
	} else if inherited != nil {
		s.ln = inherited
		return nil
	}
	host, _, err := net.SplitHostPort(s.cfg.Addr)
	if err != nil || (host != "127.0.0.1" && host != "::1" && host != "localhost") {
		return fmt.Errorf("daemon: %q is not a loopback address", s.cfg.Addr)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		s.cfg.Logf("proxy: %s busy (%v); using a free loopback port", s.cfg.Addr, err)
		ln, err = lc.Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	}
	if err != nil {
		return fmt.Errorf("daemon: listen: %w", err)
	}
	s.ln = ln
	return nil
}

// AdoptInheritedListener claims InheritListenerFDEnv and keeps it only when it is bound to addr (or addr is empty):
// the caller's address wins over a stale or foreign inherited FD, which is closed so the daemon binds addr itself.
func AdoptInheritedListener(addr string, logf func(format string, args ...any)) net.Listener {
	ln, err := ClaimInheritedListener()
	if err != nil {
		logf("ignoring inherited listener: %v", err)
		return nil
	}
	if ln == nil || addr == "" || sameLoopbackAddr(ln.Addr().String(), addr) {
		return ln
	}
	logf("inherited listener %s is not %s; binding %s", ln.Addr(), addr, addr)
	_ = ln.Close()
	return nil
}

// ListenerFileAddr reads the bound address of a listener FD through a throwaway duplicate.
func ListenerFileAddr(f *os.File) (string, error) {
	ln, err := net.FileListener(f)
	if err != nil {
		return "", fmt.Errorf("daemon: read listener address: %w", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String(), nil
}

// sameLoopbackAddr compares a bound address with a requested one; a requested localhost matches any loopback IP.
func sameLoopbackAddr(bound, want string) bool {
	bHost, bPort, bErr := net.SplitHostPort(bound)
	wHost, wPort, wErr := net.SplitHostPort(want)
	if bErr != nil || wErr != nil || bPort != wPort {
		return false
	}
	bIP := net.ParseIP(bHost)
	if strings.EqualFold(wHost, "localhost") {
		return bIP != nil && bIP.IsLoopback()
	}
	return bIP != nil && bIP.Equal(net.ParseIP(wHost))
}

// Addr is the bound host:port; empty before Listen.
func (s *Server) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Serve writes proxy.json, serves until ctx ends, lets active streams finish, then removes the record.
func (s *Server) Serve(ctx context.Context) error {
	if s.ln == nil {
		if err := s.Listen(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		_ = s.ln.Close()
		return err
	}
	s.started = time.Now().UTC()
	s.http = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second}
	if err := s.startMask(ctx); err != nil {
		_ = s.ln.Close()
		return err
	}
	// Mark ServerUp before accepting on s.ln so an inherited shared listener never answers 503 during mask startup.
	s.status.Store(servers.ServerUp)
	errc := make(chan error, 1)
	go func() { errc <- s.http.Serve(s.ln) }()
	if err := s.writeState(); err != nil {
		s.cfg.Logf("proxy: write state: %v", err)
	}
	select {
	case <-ctx.Done():
		return s.shutdown(drainTimeout, false)
	case <-s.retireCh:
		return s.shutdown(retireDrainTimeout, true)
	case err := <-errc:
		s.admit.release(false)
		s.cleanup()
		return err
	}
}

func (s *Server) startMask(ctx context.Context) error {
	if s.cfg.Mask == nil {
		return nil
	}
	if err := s.cfg.Mask.Listen(ctx); err != nil {
		return fmt.Errorf("daemon: mask.sock: %w", err)
	}
	go func() {
		if err := s.cfg.Mask.Serve(); err != nil {
			s.cfg.Logf("proxy: mask.sock stopped: %v", err)
		}
	}()
	return nil
}

// shutdown drains the HTTP server; a retired daemon first hands the shared listen queue and held admissions over.
func (s *Server) shutdown(timeout time.Duration, retired bool) error {
	if retired {
		// Status stays up: /healthz on an old conn is forwarded from here on, and one read just before must not say 503.
		_ = s.ln.Close() // only this process's FD; the successor's copy keeps the socket listening
		s.retiring.Store(true)
		s.admit.release(true)
		time.Sleep(retireIdleGrace)
	} else {
		s.status.Store(servers.ServerRetiring)
		s.admit.release(false)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := s.http.Shutdown(ctx)
	s.cleanup()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// gatedHandoff holds new lease and dispatch starts while a successor boots, so a retiring daemon grants none; an
// if-idle request counts work only after the hold, so no lease or dispatch can start between the count and the handoff.
func (s *Server) gatedHandoff(ctx context.Context, req HandoffRequest) (int, error) {
	s.admit.hold()
	if req.IfIdle {
		if busy := s.handoffBusy(ctx); !busy.Idle() {
			s.admit.release(false)
			return 0, &BusyError{Busy: busy}
		}
	}
	pid, err := s.Handoff(ctx)
	if err != nil {
		s.admit.release(false)
	}
	return pid, err // on success shutdown releases the hold once this daemon stops accepting
}

// handoffBusy counts the calls, leases and dispatches a handoff would cut off right now.
func (s *Server) handoffBusy(ctx context.Context) HandoffBusy {
	b := HandoffBusy{Inflight: s.inflight.Load(), Leases: max(0, s.leaseCount(ctx))} // a failed probe (-1) is not busy
	if s.cfg.Dispatches != nil {
		b.Dispatches = s.cfg.Dispatches.Active()
	}
	return b
}

// isAdmission names the requests that create daemon-owned state a retiring daemon would take with it.
func isAdmission(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == leasePathPrefix || r.URL.Path == dispatchPathPrefix)
}

// admitOrForward serves an admission here, or forwards it to the successor; false means the caller went away.
func (s *Server) admitOrForward(w http.ResponseWriter, r *http.Request) bool {
	forward, err := s.admit.wait(r.Context())
	if err != nil {
		return false
	}
	if !forward {
		return true
	}
	s.forwardToSuccessor(w, r)
	return false
}

// forwardToSuccessor relays a request from an old conn; this FD is closed, so a dial reaches only the successor.
func (s *Server) forwardToSuccessor(w http.ResponseWriter, r *http.Request) {
	target := &url.URL{Scheme: "http", Host: s.Addr()}
	rp := &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.SetURL(target); pr.Out.Host = pr.In.Host },
		Transport: httpx.NewLoopbackClient(0).Transport,
	}
	rp.ServeHTTP(w, r)
}

// admission is the hold on lease and dispatch starts during a handoff; forward is set once the successor took over.
type admission struct {
	mu      sync.Mutex
	held    chan struct{} // non-nil while held; closed on release
	forward bool
}

func (a *admission) hold() {
	a.mu.Lock()
	if a.held == nil && !a.forward {
		a.held = make(chan struct{})
	}
	a.mu.Unlock()
}

func (a *admission) release(forward bool) {
	a.mu.Lock()
	if a.held != nil {
		a.forward = forward
		close(a.held)
		a.held = nil
	}
	a.mu.Unlock()
}

func (a *admission) wait(ctx context.Context) (bool, error) {
	a.mu.Lock()
	held, forward := a.held, a.forward
	a.mu.Unlock()
	if held == nil {
		return forward, nil
	}
	select {
	case <-held:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.forward, nil
}

func (s *Server) cleanup() {
	s.once.Do(func() {
		s.status.Store(servers.ServerDown)
		s.graph.Stop()
		if s.cfg.Mask != nil {
			_ = s.cfg.Mask.Close()
		}
		if s.cfg.StateDir != "" {
			removeState(s.cfg.StateDir)
		}
	})
}

// Handler admits loopback Host headers, then routes /healthz and the wire endpoints, optionally tagged (splitDispatch).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.admitRequest(w, r) {
			return
		}
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			s.serveHealth(w, r)
			return
		}
		if r.URL.Path == leasePathPrefix || strings.HasPrefix(r.URL.Path, leasePathPrefix+"/") {
			s.serveLeases(w, r)
			return
		}
		if r.URL.Path == workerPathPrefix || strings.HasPrefix(r.URL.Path, workerPathPrefix+"/") {
			s.serveWorkers(w, r)
			return
		}
		if r.URL.Path == dispatchPathPrefix || strings.HasPrefix(r.URL.Path, dispatchPathPrefix+"/") {
			s.serveDispatches(w, r)
			return
		}
		if r.URL.Path == graphSyncPath {
			s.serveGraphSync(w, r)
			return
		}
		if s.jev != nil && (r.URL.Path == jevSystemOnePath || (r.URL.Path == jevHealthPath && r.Method == http.MethodGet)) {
			s.jev.serve(w, r)
			return
		}
		profile, surface, dispatch, slot, rest := splitPathTagsSurface(r.URL.Path)
		wire, model, stream, ok := wireOf(rest)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveCall(w, r, callShape{
			wire: wire, model: model, stream: stream, profile: profile, surface: surface, dispatch: dispatch, slot: slot,
		})
	})
}

// admitRequest refuses non-loopback and cross-origin requests and applies the retirement rules; false means answered.
func (s *Server) admitRequest(w http.ResponseWriter, r *http.Request) bool {
	if !httpx.IsLoopbackHost(r.Host) {
		http.Error(w, "loopback host required", http.StatusForbidden)
		return false
	}
	if isCrossOriginBrowserRequest(r) {
		http.Error(w, "cross-origin browser request forbidden", http.StatusForbidden)
		return false
	}
	if s.retiring.Load() {
		w.Header().Set("Connection", "close") // a reused keep-alive conn reconnects to the successor next time
		if r.URL.Path == "/healthz" {
			s.forwardToSuccessor(w, r) // the address is served by the successor; this daemon's own 503 would mislead
			return false
		}
	}
	return !isAdmission(r) || s.admitOrForward(w, r)
}

type callShape struct {
	wire     route.Wire
	model    route.ModelID
	stream   bool
	profile  route.ProfileID
	surface  route.Surface
	dispatch ids.DispatchID
	slot     string
}

// splitPathTags extracts optional /p/<profile>, /d/<tag>, and /s/<slot> prefixes before the wire endpoint path.
func splitPathTags(path string) (route.ProfileID, ids.DispatchID, string, string) {
	profile, _, dispatch, slot, rest := splitPathTagsSurface(path)
	return profile, dispatch, slot, rest
}

// splitPathTagsSurface also extracts the /g gateway surface tag (/p/<profile>/g/... or /g/...).
func splitPathTagsSurface(path string) (route.ProfileID, route.Surface, ids.DispatchID, string, string) {
	var profile route.ProfileID
	var surface route.Surface
	if p, tail, ok := cutSegment(path, "/p/"); ok {
		profile, path = route.ProfileID(p), tail
	}
	if tail, ok := strings.CutPrefix(path, "/g/"); ok && tail != "" {
		surface, path = route.SurfaceGateway, "/"+tail
	}
	var dispatch ids.DispatchID
	if d, tail, ok := cutSegment(path, "/d/"); ok {
		dispatch, path = ids.DispatchID(d), tail
	}
	var slot string
	if s, tail, ok := cutSegment(path, "/s/"); ok {
		slot, path = s, tail
	}
	if surface == "" {
		if tail, ok := strings.CutPrefix(path, "/g/"); ok && tail != "" {
			surface, path = route.SurfaceGateway, "/"+tail
		}
	}
	return profile, surface, dispatch, slot, path
}

// cutSegment splits <prefix><value>/<tail> into value and /<tail>; an empty value or missing tail is no match.
func cutSegment(path, prefix string) (value, tail string, ok bool) {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", "", false
	}
	value, tail, found := strings.Cut(rest, "/")
	if !found || value == "" {
		return "", "", false
	}
	return value, "/" + tail, true
}

// wireOf maps a path to its wire; Gemini carries model and streaming in the path.
func wireOf(path string) (route.Wire, route.ModelID, bool, bool) {
	switch path {
	case "/v1/messages", "/messages":
		return route.WireAnthropic, "", false, true
	case "/v1/chat/completions", "/chat/completions":
		return route.WireOpenAI, "", false, true
	case "/v1/responses", "/responses", "/codex/v1/responses":
		return route.WireResponses, "", false, true
	}
	return geminiWireOf(path)
}

func geminiWireOf(path string) (route.Wire, route.ModelID, bool, bool) {
	var rest string
	var ok bool
	for _, prefix := range []string{"/v1beta/models/", "/v1/models/", "/models/"} {
		if rest, ok = strings.CutPrefix(path, prefix); ok {
			break
		}
	}
	if !ok {
		return "", "", false, false
	}
	model, method, found := strings.Cut(rest, ":")
	model = string(route.ModelID(model).Normalize())
	if !found || model == "" || strings.Contains(model, "/") {
		return "", "", false, false
	}
	switch method {
	case "generateContent":
		return route.WireGemini, route.ModelID(model), false, true
	case "streamGenerateContent":
		return route.WireGemini, route.ModelID(model), true, true
	}
	return "", "", false, false
}

// serveCall serves every call this server read, retiring or not: the successor owns only conns accepted after retire.
func (s *Server) serveCall(w http.ResponseWriter, r *http.Request, shape callShape) {
	s.inflight.Add(1)
	defer s.inflight.Add(-1)
	claims, err := s.cfg.Sessions.Validate(clientToken(r))
	if err != nil {
		ladder.WriteWireError(w, shape.wire, http.StatusUnauthorized, "authentication_error", "invalid or missing session token")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.cfg.MaxBody+1))
	if err != nil || int64(len(body)) > s.cfg.MaxBody {
		ladder.WriteWireError(w, shape.wire, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body unreadable or too large")
		return
	}
	call, in := s.callOf(r, shape, claims, body)
	ctx := r.Context()
	if s.cfg.Pin != nil {
		ctx = s.cfg.Pin(ctx)
	}
	plan, err := s.cfg.Planner.Plan(ctx, in)
	if err != nil && s.writeUnserved(ctx, w, shape, in, err) {
		return
	}
	if err != nil {
		if pacer, ok := s.cfg.Walker.(retryPacer); ok {
			ladder.SetRetryAfter(w, pacer.RetryAfter(ladder.HeldRoutes(plan), nil))
		}
		ladder.WriteWireError(w, shape.wire, http.StatusServiceUnavailable, "overloaded_error", "no route: "+err.Error())
		return
	}
	call.Plan = plan
	res := s.cfg.Walker.Serve(ctx, call, w)
	if t := s.teams(); t != nil {
		t.Charge(in.Team.Name, res.Usage.TotalTokens())
	}
}

func (s *Server) teams() *team.Teams {
	if s.teamsRel != nil {
		return s.teamsRel.Get()
	}
	return s.cfg.Teams
}

// traceOf names the call's dispatch, try and agent: the path tag, else the token's claims, else a warm worker's header.
func traceOf(r *http.Request, shape callShape, claims auth.SessionClaims) (ids.DispatchID, int, route.AgentID) {
	if shape.dispatch != "" && string(shape.dispatch) != claims.Dispatch {
		return shape.dispatch, 0, claims.Agent // a tag naming another dispatch says nothing about this token's try
	}
	if claims.Dispatch != "" {
		return ids.DispatchID(claims.Dispatch), claims.Try, claims.Agent
	}
	id := ids.DispatchID(r.Header.Get(servers.HeaderDispatch))
	if !id.IsValid() {
		return "", 0, claims.Agent
	}
	try, _ := strconv.Atoi(r.Header.Get(servers.HeaderTry))
	agent := route.AgentID(id.Agent()) // the worker's shared token names the pool's agent, the dispatch id its own
	if !agent.Valid() {
		if hdr := route.AgentID(strings.ToLower(strings.TrimSpace(r.Header.Get(servers.HeaderAgentType)))); hdr.Valid() {
			agent = hdr
		} else {
			agent = claims.Agent
		}
	}
	return id, max(try, 0), agent
}

func (s *Server) callOf(r *http.Request, shape callShape, claims auth.SessionClaims, body []byte) (ladder.Call, PlanInput) {
	model, stream := shape.model, shape.stream
	if shape.wire != route.WireGemini {
		peekModel, peekStream := dialect.PeekModelStream(body)
		model, stream = route.ModelID(peekModel), peekStream
	}
	model = model.Normalize()
	dispatch, try, agent := traceOf(r, shape, claims)
	agentType := ""
	if claims.Dispatch == "" && dispatch != "" { // the same warm-worker headers that named the dispatch
		agentType = strings.TrimSpace(r.Header.Get(servers.HeaderAgentType))
	}
	profile := shape.profile
	if shape.slot != "" && s.cfg.Leases != nil && (dispatch == "" || profile == "") {
		if l, ok := s.leaseForSlot(r.Context(), shape.slot); ok {
			if dispatch == "" && l.Dispatch.IsValid() {
				dispatch, try, agent = l.Dispatch, l.Try, route.AgentOpencode
				if agentType == "" {
					agentType = l.AgentType
				}
			}
			if profile == "" && l.Profile != "" {
				profile = route.ProfileID(l.Profile)
			}
		}
	}
	targetProfile := route.ProfileID(strings.TrimSpace(r.Header.Get(servers.HeaderTargetProfile)))
	surface := shape.surface
	if surface == "" && strings.HasPrefix(string(model), "system.ai.") {
		surface = route.SurfaceGateway
	}
	in := PlanInput{
		Agent: agent, Wire: shape.wire, Model: model, Profile: profile, TargetProfile: targetProfile,
		Surface: surface, Claims: claims, Dispatch: dispatch,
	}
	if t := s.teams(); t != nil {
		kind := team.Of(team.Facts{Interactive: dispatch == ""})
		in.Team = t.For(kind)
	}
	call := ladder.Call{
		ID: newCallID(), Wire: shape.wire, Body: body, Header: r.Header.Clone(), Stream: stream,
		Agent: agent, Dispatch: dispatch, Try: try, Session: claims.Nonce, AgentType: agentType,
	}
	return call, in
}

func (s *Server) leaseForSlot(ctx context.Context, slot string) (servers.Lease, bool) {
	leases, err := s.cfg.Leases.Leases(ctx)
	if err != nil {
		return servers.Lease{}, false
	}
	for _, l := range leases {
		if l.Slot == slot {
			return l, true
		}
	}
	return servers.Lease{}, false
}

// isCrossOriginBrowserRequest rejects browser cross-origin and CSRF probes against the loopback daemon.
func isCrossOriginBrowserRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	return err != nil || !httpx.IsLoopbackHost(u.Host)
}

// clientToken reads the cct_ token from Authorization, x-api-key, x-goog-api-key or Gemini's key query.
func clientToken(r *http.Request) string {
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	for _, name := range []string{"x-api-key", "x-goog-api-key"} {
		if v := r.Header.Get(name); v != "" {
			return strings.TrimSpace(v)
		}
	}
	return r.URL.Query().Get("key")
}

// newCallID is call-<stamp>-<6hex>, sortable by time like DispatchID.
func newCallID() string {
	buf := make([]byte, 3)
	_, _ = rand.Read(buf)
	return "call-" + time.Now().UTC().Format("20060102T150405.000") + "-" + hex.EncodeToString(buf)
}
