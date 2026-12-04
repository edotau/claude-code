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

// pairHealth is how often a supervisor checks its server's GET /api/info; pairBackoff spaces respawns after a failure.
const (
	pairHealth  = 30 * time.Second
	pairBackoff = 2 * time.Second
)

// holderPoll is how often a session's follower checks the leasing process is still alive.
const holderPoll = 2 * time.Second

// slot is one of the pair: its supervisor owns srv (nil while down); seats are its live sessions.
type slot struct {
	id, tag, asks, key string
	srv                *serveProc
	seats              int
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

// Pool is the daemon's pair of warm opencode servers, started on the first lease; all memory, ended on Close.
type Pool struct {
	deps     PoolDeps
	life     context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	start    sync.Once
	mu       sync.Mutex
	want     *pairSpec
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
	if !filepath.IsAbs(in.Bin) || !filepath.IsAbs(in.Dir) {
		return proxy.LeaseReply{}, errors.New("opencode lease: bin and dir must be absolute")
	}
	start, err := proc.StartTime(in.Holder)
	if err != nil {
		return proxy.LeaseReply{}, fmt.Errorf("opencode lease: holder %d: %w", in.Holder, err)
	}
	spec, model, err := specFor(in.Bin, in.Env)
	if err != nil {
		return proxy.LeaseReply{}, err
	}
	if in.Allows == nil || model.profile == "" || !in.Allows(model.profile) {
		return proxy.LeaseReply{}, fmt.Errorf("opencode lease: profile %q is outside the dispatch's route fence", model.profile)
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
	p.follow(sess)
	srv := sess.srv
	return proxy.LeaseReply{ID: sess.id, Session: sess.id, Base: srv.base, Password: srv.password, ProofPath: sess.proof,
		Nonce: nonce, Warm: true}, nil
}

// setWant makes spec the pair's config; a new key marks both servers stale, each replaced once its sessions end.
func (p *Pool) setWant(spec pairSpec) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.want != nil && p.want.key == spec.key {
		return
	}
	p.want = &spec
	for _, s := range p.slots {
		poke(s)
	}
}

// seat takes a session seat on the next current server round-robin, waiting up to pluginGateTimeout for one.
func (p *Pool) seat(ctx context.Context, key string) (*session, error) {
	deadline := time.Now().Add(pluginGateTimeout)
	for {
		if sess := p.trySeat(key); sess != nil {
			return sess, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("opencode lease: no warm server ready")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.life.Done():
			return nil, errors.New("opencode lease: daemon stopping")
		case <-time.After(pluginProofPoll):
		}
	}
}

// trySeat seats a session on the first server after the last pick that runs key and has a free seat; nil when none.
func (p *Pool) trySeat(key string) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range pairSize {
		s := p.slots[(p.next+i)%pairSize]
		if s.srv != nil && s.key == key && s.seats < agent.DefaultMaxDispatchChildren {
			s.seats++
			p.next = (p.next + i + 1) % pairSize
			return &session{slot: s, srv: s.srv, tag: s.tag, asks: s.asks}
		}
	}
	return nil
}

// unseat frees one of s's seats and wakes its supervisor (a stale idle server is replaced).
func (p *Pool) unseat(s *slot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.seats--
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
	if err := loadLocation(ctx, srv.base, srv.password, in.Dir); err != nil {
		return "", err
	}
	nonce, err := randHex(16)
	if err != nil {
		return "", err
	}
	body := map[string]any{"model": map[string]any{"providerID": model.provider, "id": model.id},
		"location": map[string]any{"directory": in.Dir}, "title": "opencode: " + cmp.Or(sess.dispatch, "leased session"),
		"metadata": map[string]any{"harness": map[string]any{"nonce": nonce, "env": dispatchEnv(in.Env)}}}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := serveJSON(ctx, http.MethodPost, srv.base+"/api/session", srv.password, body, &created); err != nil {
		return "", err
	}
	if sess.id = created.Data.ID; !sessionIDRe.MatchString(sess.id) {
		return "", fmt.Errorf("opencode lease: unexpected session id %q", sess.id)
	}
	vars := map[string]string{}
	for _, kv := range in.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	err = serveJSON(ctx, http.MethodPut, srv.base+"/api/session/"+sess.id+"/environment", srv.password,
		map[string]any{"variables": vars}, nil)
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

// follow runs sess's goroutine: it ends the session on holder exit, deletion, release or daemon stop.
func (p *Pool) follow(sess *session) {
	ctx, cancel := context.WithCancel(p.life)
	sess.cancel = cancel
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.mu.Unlock()
	events := make(chan string, 8)
	p.goLive(func() { followEvents(ctx, sess.srv, sess.id, events) })
	p.goLive(func() {
		t := time.NewTicker(holderPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-events:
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
	})
}

// goLive runs fn on its own goroutine counted by Close's wait; after Close it does not run.
func (p *Pool) goLive(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.life.Err() != nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		fn()
	}()
}

// followEvents sends session sid's event types from serve's /api/event stream until ctx ends or the stream closes.
func followEvents(ctx context.Context, srv *serveProc, sid string, out chan<- string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.base+"/api/event", nil)
	if err != nil {
		return
	}
	req.SetBasicAuth("opencode", srv.password)
	resp, err := loopbackClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: "))
		if !ok {
			continue
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				SessionID string `json:"sessionID"`
			} `json:"data"`
		}
		if json.Unmarshal(data, &ev) != nil || ev.Data.SessionID != sid {
			continue
		}
		select {
		case out <- ev.Type:
		case <-ctx.Done():
			return
		}
	}
}

// Release ends lease id, its session; drop (a failed run) also has the supervisor health-check its server now.
func (p *Pool) Release(id string, drop bool) bool {
	p.mu.Lock()
	sess := p.sessions[id]
	p.mu.Unlock()
	if sess != nil && drop {
		defer poke(sess.slot)
	}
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
