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
)

// PlanInput is what the planner sees of one call; the body is not passed.
type PlanInput struct {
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
		cfg.Mask.SetHandoff(s.Handoff, s.Retire, func() { s.recoverEndpoints(context.Background()) })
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
	drain := drainTimeout
	select {
	case <-ctx.Done():
	case <-s.retireCh:
		drain = retireDrainTimeout
	case err := <-errc:
		s.cleanup()
		return err
	}
	return s.shutdown(drain)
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

func (s *Server) shutdown(timeout time.Duration) error {
	s.status.Store(servers.ServerRetiring)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := s.http.Shutdown(ctx)
	s.cleanup()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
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
		if !httpx.IsLoopbackHost(r.Host) {
			http.Error(w, "loopback host required", http.StatusForbidden)
			return
		}
		if isCrossOriginBrowserRequest(r) {
			http.Error(w, "cross-origin browser request forbidden", http.StatusForbidden)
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

func (s *Server) serveCall(w http.ResponseWriter, r *http.Request, shape callShape) {
	if s.status.Load() != servers.ServerUp {
		ladder.WriteWireError(w, shape.wire, http.StatusServiceUnavailable, "overloaded_error", "proxy is draining")
		return
	}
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
	plan, err := s.cfg.Planner.Plan(r.Context(), in)
	if err != nil && s.writeUnserved(r.Context(), w, shape, in, err) {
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
	res := s.cfg.Walker.Serve(r.Context(), call, w)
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
	if dispatch == "" && shape.slot != "" && s.cfg.Leases != nil {
		if l, ok := s.leaseForSlot(r.Context(), shape.slot); ok && l.Dispatch.IsValid() {
			dispatch, try, agent = l.Dispatch, l.Try, route.AgentOpencode
			if agentType == "" {
				agentType = l.AgentType
			}
		}
	}
	targetProfile := route.ProfileID(strings.TrimSpace(r.Header.Get(servers.HeaderTargetProfile)))
	surface := shape.surface
	if surface == "" && strings.HasPrefix(string(model), "system.ai.") {
		surface = route.SurfaceGateway
	}
	in := PlanInput{
		Wire: shape.wire, Model: model, Profile: shape.profile, TargetProfile: targetProfile,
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
