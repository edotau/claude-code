package opencode

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
)

// LeaseInput is one session ask: the caller's env is the session's shell env; Allows is its route tokens' fence.
type LeaseInput struct {
	Bin, Dir string
	Env      []string
	Holder   int                       // the leasing process; its exit ends the session
	Allows   func(profile string) bool // the profile is in every caller token's set and fence
}

// PoolDeps is what the daemon lends its pair: its router base and one token minted for every Databricks profile.
type PoolDeps struct {
	Base func() string
	Mint func(profiles []string) (string, error)
}

// pairSize is the warm servers the daemon keeps; each serves every Databricks profile.
const pairSize = 2

// pairHealth spaces GET /api/info checks; pairBackoff starts the respawn backoff (doubling up to pairMaxBackoff).
const (
	pairHealth       = 30 * time.Second
	pairBackoff      = 2 * time.Second
	pairMaxBackoff   = 60 * time.Second
	maxPairLocations = 64
)

// holderPoll is how often a session's follower checks the leasing process is still alive.
const holderPoll = 2 * time.Second

// slot is one of the pair: its supervisor owns srv (nil while down); seats are its live sessions.
type slot struct {
	id, tag, asks, key string
	srv                *serveProc
	seats              int
	dirs               map[string]bool
	idleSince          time.Time
	spawning           bool
	kick               chan struct{}
}

// session is one leased opencode session; its follower ends it on release, holder exit or deletion.
type session struct {
	id, dispatch, proof string
	slot                *slot
	srv                 *serveProc
	tag, asks           string // the slot's tag and asks dir when the session opened (a respawn moves the slot's)
	holder              int
	holderStart         string
	cancel              context.CancelFunc
}

// Pool is the daemon's pair of warm opencode servers, started on demand; all memory, ended on IdleLimit or Close.
type Pool struct {
	deps     PoolDeps
	life     context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	start    sync.Once
	mu       sync.Mutex
	want     *pairSpec
	waiting  int
	spawnErr error
	slots    [pairSize]*slot
	next     int
	sessions map[string]*session
}

// NewPool is an idle pair; its supervisors start on the first lease and stop on Close.
func NewPool(deps PoolDeps) *Pool {
	life, cancel := context.WithCancel(context.Background())
	p := &Pool{deps: deps, life: life, cancel: cancel, sessions: map[string]*session{}}
	for i := range p.slots {
		p.slots[i] = &slot{kick: make(chan struct{}, 1)}
	}
	return p
}

// Lease opens a proven session for in on a warm server; any error sends the caller to its cold gate.
func (p *Pool) Lease(ctx context.Context, in LeaseInput) (proxy.LeaseReply, error) {
	ctx, cancel := context.WithTimeout(ctx, pluginGateTimeout)
	defer cancel()
	spec, model, start, err := validateLease(in)
	if err != nil {
		return proxy.LeaseReply{}, err
	}
	p.setWant(spec)
	p.start.Do(func() {
		for _, s := range p.slots {
			p.goLive(func() { p.supervise(s) })
		}
	})
	sess, err := p.seat(ctx, spec.key)
	if err != nil {
		return proxy.LeaseReply{}, err
	}
	sess.holder, sess.holderStart, sess.dispatch = in.Holder, start, envValue(in.Env, proc.DispatchIDEnv)
	nonce, err := p.open(ctx, sess, in, model)
	if err != nil {
		p.unseat(sess.slot)
		return proxy.LeaseReply{}, agent.ChildErr(ctx, "opencode lease", err, sess.srv.tail)
	}
	if !p.follow(sess) {
		deleteSession(sess.srv, sess.id)
		_ = os.Remove(sess.proof)
		_ = os.Remove(filepath.Join(sess.asks, sess.id+".ask"))
		return proxy.LeaseReply{}, agent.ChildErr(ctx, "opencode lease", errors.New("server stopped during lease open"), sess.srv.tail)
	}
	srv := sess.srv
	return proxy.LeaseReply{ID: sess.id, Session: sess.id, Base: srv.base, Password: srv.password, ProofPath: sess.proof,
		Nonce: nonce, Warm: true}, nil
}

func validateLease(in LeaseInput) (pairSpec, pairModel, string, error) {
	if !filepath.IsAbs(in.Bin) || !filepath.IsAbs(in.Dir) {
		return pairSpec{}, pairModel{}, "", errors.New("opencode lease: bin and dir must be absolute")
	}
	start, err := proc.StartTime(in.Holder)
	if err != nil {
		return pairSpec{}, pairModel{}, "", fmt.Errorf("opencode lease: holder %d: %w", in.Holder, err)
	}
	spec, model, err := specFor(in.Bin, in.Env)
	if err != nil {
		return pairSpec{}, pairModel{}, "", err
	}
	if in.Allows == nil || model.profile == "" || !in.Allows(model.profile) {
		return pairSpec{}, pairModel{}, "", fmt.Errorf("opencode lease: profile %q is outside the dispatch's route fence", model.profile)
	}
	return spec, model, start, nil
}

// setWant makes spec the pair's config; a new key logs the diff and marks both servers stale, replaced once idle.
func (p *Pool) setWant(spec pairSpec) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.want != nil && p.want.key == spec.key {
		return
	}
	if p.want != nil {
		fmt.Fprintf(os.Stderr, "proxy: opencode pair: config key changed (%s); replacing idle servers\n", diffSpec(*p.want, spec))
	}
	p.want, p.spawnErr = &spec, nil
	p.pokeAll()
}

func (p *Pool) pokeAll() {
	for _, s := range p.slots {
		poke(s)
	}
}

func (p *Pool) addWaiting(delta int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waiting += delta
	if delta > 0 {
		p.spawnErr = nil
	}
	p.pokeAll()
}

// seat takes a session seat on the next current server round-robin, waiting on ctx for one or a spawn failure.
func (p *Pool) seat(ctx context.Context, key string) (*session, error) {
	p.addWaiting(1)
	defer p.addWaiting(-1)
	for {
		if sess := p.trySeat(key); sess != nil {
			return sess, nil
		}
		err, ready := p.seatFail()
		if ready {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, cmp.Or(err, errors.New("opencode lease: no warm server ready"))
		case <-p.life.Done():
			return nil, errors.New("opencode lease: daemon stopping")
		case <-time.After(pluginProofPoll):
		}
	}
}

func (p *Pool) seatFail() (error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.spawnErr, p.spawnErr != nil && !p.anySpawning()
}

// trySeat seats a session on the first server after the last pick that runs key and has a free seat; nil when none.
func (p *Pool) trySeat(key string) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range pairSize {
		s := p.slots[(p.next+i)%pairSize]
		if s.srv == nil || s.key != key || s.seats >= agent.DefaultMaxDispatchChildren {
			continue
		}
		if s.seats == 0 && len(s.dirs) >= maxPairLocations {
			poke(s) // retire the idle server past its location cap before seating again
			continue
		}
		s.seats++
		s.idleSince = time.Time{}
		p.next = (p.next + i + 1) % pairSize
		return &session{slot: s, srv: s.srv, tag: s.tag, asks: s.asks}
	}
	return nil
}

// unseat frees one of s's seats and wakes its supervisor (a stale or location-capped idle server is replaced).
func (p *Pool) unseat(s *slot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.seats--
	if s.seats <= 0 {
		s.idleSince = time.Now()
	}
	poke(s)
}

func poke(s *slot) {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// open loads sess's location, creates the session with its nonce and dispatch env, sets its shell env and proves it.
func (p *Pool) open(ctx context.Context, sess *session, in LeaseInput, model pairModel) (string, error) {
	srv := sess.srv
	if err := p.loadSlotDir(ctx, sess.slot, srv, in.Dir); err != nil {
		return "", err
	}
	nonce, err := randHex(16)
	if err != nil {
		return "", err
	}
	sid, err := createSession(ctx, srv, sess.dispatch, in, model, nonce)
	if err != nil {
		return "", err
	}
	sess.id = sid
	err = serveJSON(ctx, http.MethodPut, srv.base+"/api/session/"+sess.id+"/environment", srv.password,
		map[string]any{"variables": sessionVars(in.Env)}, nil)
	if err == nil {
		err = prove(ctx, sess)
	}
	if err != nil {
		deleteSession(srv, sess.id)
		_ = os.Remove(filepath.Join(sess.asks, sess.id+".ask"))
		_ = os.Remove(filepath.Join(sess.asks, sess.id+".proof"))
	}
	return nonce, err
}

func (p *Pool) loadSlotDir(ctx context.Context, s *slot, srv *serveProc, dir string) error {
	if err := loadLocation(ctx, srv.base, srv.password, dir); err != nil {
		return err
	}
	p.mu.Lock()
	if s.srv == srv && s.dirs != nil {
		s.dirs[dir] = true
	}
	p.mu.Unlock()
	return nil
}

func createSession(ctx context.Context, srv *serveProc, dispatch string, in LeaseInput, model pairModel, nonce string) (string, error) {
	body := map[string]any{"model": map[string]any{"providerID": model.provider, "id": model.id},
		"location": map[string]any{"directory": in.Dir}, "title": "opencode: " + cmp.Or(dispatch, "leased session"),
		"metadata": map[string]any{"harness": map[string]any{"nonce": nonce, "env": dispatchEnv(in.Env)}}}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := serveJSON(ctx, http.MethodPost, srv.base+"/api/session", srv.password, body, &created); err != nil {
		return "", err
	}
	if !sessionIDRe.MatchString(created.Data.ID) {
		return "", fmt.Errorf("opencode lease: unexpected session id %q", created.Data.ID)
	}
	return created.Data.ID, nil
}

// sessionVars overrides the serve's Basic-auth password, config and multi-profile token with the caller's own values.
func sessionVars(env []string) map[string]string {
	vars := map[string]string{opencodeServerPasswordEnv: "", openCodeKeyEnv: "", opencodeConfigEnv: ""}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != opencodeServerPasswordEnv && k != opencodeConfigEnv {
			vars[k] = v
		}
	}
	return vars
}

// sessionIDRe is the shape of an opencode session id; anything else never names an asks file.
var sessionIDRe = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)

// prove drops sess's proof ask where its location's plugin answers with the session's nonce; the caller verifies it.
func prove(ctx context.Context, sess *session) error {
	sess.proof = filepath.Join(sess.asks, sess.id+".proof")
	if err := askProof(filepath.Join(sess.asks, sess.id+".ask")); err != nil {
		return err
	}
	if err := pollProof(ctx, sess.proof, sess.srv.loadFail); err != nil {
		return err
	}
	if _, err := os.Stat(sess.proof); err != nil {
		return errors.New("opencode lease: the guard plugin did not answer the session's proof ask")
	}
	return nil
}

// askProof writes one session's empty proof ask (0600); the plugin answering it removes it.
func askProof(path string) error {
	return paths.AtomicWrite(path, nil, 0o600)
}

// follow registers sess when its slot still runs sess.srv and starts its follower; false when the slot was dropped.
func (p *Pool) follow(sess *session) bool {
	p.mu.Lock()
	if sess.slot.srv != sess.srv || p.life.Err() != nil {
		sess.slot.seats--
		if sess.slot.seats <= 0 {
			sess.slot.idleSince = time.Now()
		}
		poke(sess.slot)
		p.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(p.life)
	sess.cancel = cancel
	p.sessions[sess.id] = sess
	p.mu.Unlock()
	events := make(chan string, 8)
	p.goLive(func() { followEvents(ctx, sess.srv, sess.id, events) })
	p.goLive(func() { p.watchSession(ctx, sess, events) })
	return true
}

func (p *Pool) watchSession(ctx context.Context, sess *session, events <-chan string) {
	t := time.NewTicker(holderPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev == "session.deleted" {
				p.end(sess.id, false)
				return
			}
		case <-t.C:
		}
		if !holderLive(sess.holder, sess.holderStart) {
			p.end(sess.id, true)
			return
		}
	}
}

// goLive runs fn on its own goroutine counted by Close's wait; after Close it does not run.
func (p *Pool) goLive(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.life.Err() != nil {
		return
	}
	p.wg.Go(fn)
}

// followEvents streams session sid's events from serve, reconnecting with pairBackoff until ctx, srv or sid ends.
func followEvents(ctx context.Context, srv *serveProc, sid string, out chan<- string) {
	defer close(out)
	for {
		if streamEvents(ctx, srv, sid, out) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-srv.exited:
			return
		case <-time.After(pairBackoff):
		}
	}
}

func streamEvents(ctx context.Context, srv *serveProc, sid string, out chan<- string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.base+"/api/event", nil)
	if err != nil {
		return false
	}
	req.SetBasicAuth("opencode", srv.password)
	resp, err := loopbackClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		ev := sessionEvent(sc.Bytes(), sid)
		if ev == "" {
			continue
		}
		select {
		case out <- ev:
			if ev == "session.deleted" {
				return true
			}
		case <-ctx.Done():
			return true
		}
	}
	return false
}

func sessionEvent(line []byte, sid string) string {
	data, ok := bytes.CutPrefix(line, []byte("data: "))
	if !ok {
		return ""
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			SessionID string `json:"sessionID"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Data.SessionID != sid {
		return ""
	}
	return ev.Type
}

// Release ends lease id and deletes its session on its server; a failed run does not restart or check the server.
func (p *Pool) Release(id string, _ bool) bool {
	return p.end(id, true)
}

// end forgets session id, frees its seat and stops its follower; remove also deletes it on its server.
func (p *Pool) end(id string, remove bool) bool {
	p.mu.Lock()
	sess := p.sessions[id]
	if sess == nil {
		p.mu.Unlock()
		return false
	}
	delete(p.sessions, id)
	sess.slot.seats--
	if sess.slot.seats <= 0 {
		sess.slot.idleSince = time.Now()
	}
	poke(sess.slot)
	p.mu.Unlock()
	sess.cancel()
	_ = os.Remove(sess.proof)
	_ = os.Remove(filepath.Join(sess.asks, id+".ask"))
	if remove && p.life.Err() == nil {
		deleteSession(sess.srv, id)
	}
	return true
}

// deleteSession removes a session from serve, best effort within a short bound.
func deleteSession(srv *serveProc, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = serveCall(ctx, http.MethodDelete, srv.base+"/api/session/"+url.PathEscape(id), srv.password)
}

// DispatchOf is the dispatch session sid serves on the pair server tagged tag, "" when none.
func (p *Pool) DispatchOf(tag, sid string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sess := p.sessions[sid]; sess != nil && sess.tag == tag {
		return sess.dispatch
	}
	return ""
}

// Close cancels the pair's root context and waits for every supervisor and follower; both servers die with it.
func (p *Pool) Close() {
	p.mu.Lock() // goLive adds under mu, so no Add races the Wait below
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("opencode lease: %w", err)
	}
	return hex.EncodeToString(b), nil
}
