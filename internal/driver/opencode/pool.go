package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	defaultPoolSize = 2
	healthEvery     = 30 * time.Second // GET /api/info spacing; two misses in a row replace the server
	holderEvery     = 2 * time.Second  // how often a lease's holder process is checked for life
	healthStrikes   = 2
	idleAfter       = 15 * time.Minute // warm servers stop after this long with no leased session
	backoffBase     = 5 * time.Second  // first pause before another warm spawn after a failed start; doubles
	backoffMax      = 2 * time.Minute
)

// carriedNames and carriedPrefixes are the environment a warm server runs with; the rest goes to each session.
var (
	carriedNames    = []string{"HOME", "PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG"}
	carriedPrefixes = []string{"OPENCODE_", "XDG_"}
	// Session environment delivery lets callers share servers despite different shell settings.
	specNames = []string{"HOME", "USER"}
)

// Pool keeps warm `opencode serve` processes and leases one session per seat; it implements servers.LeaseManager.
type Pool struct {
	bin     string
	size    int
	mu      sync.Mutex
	slots   []*slot
	leases  map[string]*held    // by lease tag
	busy    bool                // a warm server is spawning; one spawns at a time
	lastErr error               // latest background failure, reported by LastError
	warmed  map[string][]string // spawn env Warm used per spec key; every refill of that key reuses it
	lastUse time.Time           // latest lease or release; the idle stop counts from here
	asleep  bool                // the idle stop emptied the pool; the next lease or Warm refills it
	failed  int                 // warm spawns that failed or never passed a health check in a row; sets the backoff
	retryAt time.Time           // no warm spawn starts before this; leases in the meantime take the cold path
	life    context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	logger  *logx.Logger
	recDir  string         // coworker record directory; empty disables records
	holder  servers.Holder // this process, named as the holder of every record
}

// slot is one warm server; it seats one session at a time.
type slot struct {
	tag     string
	key     string // digest of the bin and server-specific environment it serves
	spec    warmSpec
	srv     *server
	status  servers.ServerStatus
	seated  bool
	misses  int
	healthy bool // passed a health check; only then does the spawn backoff clear
}

// held is one granted lease and the server it lives on; slot is nil for a cold per-run server.
type held struct {
	rec  servers.Lease
	srv  *server
	slot *slot
}

var _ servers.LeaseManager = (*Pool)(nil)

var errClosed = errors.New("opencode pool: closed")

// NewPool returns an idle pool for bin; size <= 0 means the default of two warm servers.
func NewPool(bin string, size int) *Pool {
	if size <= 0 {
		size = defaultPoolSize
	}
	life, cancel := context.WithCancel(context.Background())
	p := &Pool{
		bin: bin, size: size, leases: map[string]*held{}, warmed: map[string][]string{},
		life: life, cancel: cancel, logger: logx.Default().Component("opencode.pool"),
	}
	p.wg.Go(p.supervise)
	return p
}

// WithLogger sets the structured logger used for lease lifecycle events and returns p.
func (p *Pool) WithLogger(l *logx.Logger) *Pool {
	if p != nil && l != nil {
		p.mu.Lock()
		p.logger = l
		p.mu.Unlock()
	}
	return p
}

// WithRecords writes a coworker record under dir for every server the pool spawns; empty dir keeps records off.
func (p *Pool) WithRecords(dir string) *Pool {
	if p == nil {
		return p
	}
	h := servers.Holder{PID: os.Getpid()}
	if dir != "" {
		if token, err := proc.StartTime(h.PID); err == nil {
			h.Start = token
		}
	}
	p.mu.Lock()
	p.recDir, p.holder = dir, h
	p.mu.Unlock()
	return p
}

// Warm starts filling the pool for env in the background, one server at a time.
func (p *Pool) Warm(env []string, dir string) {
	p.wake()
	warmEnv := carried(env)
	for _, kv := range env {
		if strings.HasPrefix(kv, "OPENCODE_CONFIG_CONTENT=") || strings.HasPrefix(kv, dispatchTokenEnv+"=") {
			warmEnv = append(warmEnv, kv)
		}
	}
	key := specKey(p.bin, env)
	p.mu.Lock()
	p.warmed[key] = warmEnv
	p.mu.Unlock()
	p.fill(key, dir)
}

// Lease returns a session on a free warm server, else on a cold per-run server; a warm problem never fails it.
func (p *Pool) Lease(ctx context.Context, req servers.LeaseRequest) (servers.LeaseGrant, error) {
	var opts sessionOpts
	if len(req.Session) > 0 {
		if err := json.Unmarshal(req.Session, &opts); err != nil {
			return servers.LeaseGrant{}, fmt.Errorf("opencode pool: session options: %w", err)
		}
	}
	return p.lease(ctx, req, opts)
}

func (p *Pool) lease(ctx context.Context, req servers.LeaseRequest, opts sessionOpts) (servers.LeaseGrant, error) {
	if err := p.enter(); err != nil {
		return servers.LeaseGrant{}, err
	}
	defer p.wg.Done()
	p.wake()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(p.life, cancel)() // Close ends an acquisition still spawning or creating
	if req.Bin != "" && !sameBin(req.Bin, p.bin) {
		opts.Cold = true // another binary is never served by this pool's warm servers
	}
	var warmErr error
	if !opts.Cold {
		grant, err := p.leaseWarm(ctx, req, opts)
		if err == nil {
			return grant, nil
		}
		warmErr = err
	}
	grant, err := p.leaseCold(ctx, req, opts)
	if err != nil {
		return servers.LeaseGrant{}, errors.Join(err, warmErr)
	}
	return grant, nil
}

// enter counts an acquisition in the pool's wait group, so Close waits for it; a closed pool grants nothing.
func (p *Pool) enter() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.life.Err() != nil {
		return errClosed
	}
	p.wg.Add(1)
	return nil
}

func (p *Pool) leaseWarm(ctx context.Context, req servers.LeaseRequest, opts sessionOpts) (servers.LeaseGrant, error) {
	key := specKey(p.bin, req.Env)
	defer p.fill(key, req.Dir)
	s := p.seat(key)
	if s == nil {
		return servers.LeaseGrant{}, errors.Join(errors.New("opencode pool: no free warm server"), p.LastError())
	}
	sid, err := s.srv.createSession(ctx, req.Dir, req.Env, opts)
	if errors.Is(err, errTeardown) {
		return servers.LeaseGrant{}, errors.Join(err, p.retire(s))
	}
	if err != nil {
		p.unseat(s)
		return servers.LeaseGrant{}, err
	}
	return p.grant(req, sid, s.srv, s)
}

func (p *Pool) leaseCold(ctx context.Context, req servers.LeaseRequest, opts sessionOpts) (servers.LeaseGrant, error) {
	if err := ctx.Err(); err != nil {
		return servers.LeaseGrant{}, err // a lease cut short by Close never spawns a cold server
	}
	bin := p.bin
	if req.Bin != "" {
		bin = req.Bin
	}
	tag, err := randHex(4)
	if err != nil {
		return servers.LeaseGrant{}, err
	}
	srv, err := p.spawn(ctx, bin, req.Dir, req.Env, "cold-"+tag)
	if err != nil {
		return servers.LeaseGrant{}, err
	}
	sid, err := srv.createSession(ctx, req.Dir, req.Env, opts)
	if err != nil {
		return servers.LeaseGrant{}, errors.Join(err, srv.stop())
	}
	return p.grant(req, sid, srv, nil)
}

func (p *Pool) grant(req servers.LeaseRequest, sid string, srv *server, s *slot) (servers.LeaseGrant, error) {
	tag, err := randHex(6)
	if err != nil {
		return servers.LeaseGrant{}, errors.Join(err, p.drop(&held{srv: srv, slot: s, rec: servers.Lease{ID: sid}}))
	}
	h := &held{srv: srv, slot: s, rec: servers.Lease{ID: sid, Lease: "lease-" + tag, Dispatch: req.Dispatch,
		Owner: req.Owner, Try: req.Try, AgentType: req.AgentType, Profile: req.Profile, Holder: req.Holder, Status: servers.LeaseLeased}}
	h.rec.Path = servers.PathCold
	if s != nil {
		h.rec.Slot, h.rec.Path = s.tag, servers.PathLeased
	}
	p.mu.Lock()
	logger := p.logger
	if p.life.Err() != nil {
		p.mu.Unlock() // Close already took the leases; this one would outlive the pool
		return servers.LeaseGrant{}, errors.Join(errClosed, p.free(h))
	}
	p.leases[h.rec.Lease] = h
	p.mu.Unlock()
	lease := h.rec
	p.record(srv, &lease)
	logger.DispatchAttrs(logx.Dispatch{AgentType: req.AgentType, Agent: "opencode", Runner: "serve", ID: string(req.Dispatch)}).
		Debug("opencode lease granted", "lease", h.rec.Lease, "warm", s != nil, "slot", h.rec.Slot)
	return servers.LeaseGrant{Lease: h.rec, Base: srv.base, Password: srv.password, Warm: s != nil}, nil
}

// seat takes the first free, up warm server for key.
func (p *Pool) seat(key string) *slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.slots {
		if s.key == key && s.status == servers.ServerUp && !s.seated && s.srv.alive() {
			s.seated = true
			return s
		}
	}
	return nil
}

func (p *Pool) unseat(s *slot) {
	p.mu.Lock()
	s.seated = false
	p.mu.Unlock()
}

// Release ends a lease; drop deletes its session. A cold server is stopped with its lease.
func (p *Pool) Release(_ context.Context, lease string, drop bool) error {
	p.mu.Lock()
	h := p.leases[lease]
	delete(p.leases, lease)
	p.lastUse = time.Now()
	p.mu.Unlock()
	if h == nil {
		return fmt.Errorf("opencode pool: no lease %q", lease)
	}
	if drop {
		return p.drop(h)
	}
	return p.free(h)
}

// drop deletes the session, then frees its seat; a warm server whose deletion failed is retired, never reseated.
func (p *Pool) drop(h *held) error {
	var err error
	if h.srv.alive() {
		err = h.srv.deleteSession(h.rec.ID)
	}
	if err != nil && h.slot != nil {
		return errors.Join(fmt.Errorf("%w: %w", errTeardown, err), p.retire(h.slot))
	}
	return errors.Join(err, p.free(h))
}

// retire takes a seated warm server out of the pool, stops its process group, then refills the pool.
func (p *Pool) retire(s *slot) error {
	p.mu.Lock()
	s.status = servers.ServerRetiring
	p.slots = slices.DeleteFunc(p.slots, func(x *slot) bool { return x == s })
	p.mu.Unlock()
	err := s.srv.stop()
	p.note(errors.Join(fmt.Errorf("opencode pool: retired %s after a failed session teardown", s.tag), err))
	p.fill(s.spec.key, s.spec.dir)
	return err
}

// free returns a warm seat to the pool or stops a cold server.
func (p *Pool) free(h *held) error {
	if h.slot == nil {
		return h.srv.stop()
	}
	p.unseat(h.slot)
	p.record(h.srv, nil)
	return nil
}

// Leases lists the leases held now.
func (p *Pool) Leases(context.Context) ([]servers.Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]servers.Lease, 0, len(p.leases))
	for _, h := range p.leases {
		out = append(out, h.rec)
	}
	slices.SortFunc(out, func(a, b servers.Lease) int { return strings.Compare(a.Lease, b.Lease) })
	return out, nil
}

// Servers describes each warm server; a password is never part of it.
func (p *Pool) Servers() []servers.ServerRuntime {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]servers.ServerRuntime, 0, len(p.slots))
	for _, s := range p.slots {
		seats := 0
		if s.seated {
			seats = 1
		}
		out = append(out, servers.ServerRuntime{ID: servers.ProcCoworker.Instance(s.tag), Kind: servers.ProcCoworker,
			PID: s.srv.pid, Start: s.srv.start, Started: s.srv.started, Status: s.status, Seats: seats, SpecKey: s.key,
			Endpoints: []servers.Endpoint{s.srv.endpoint()}})
	}
	return out
}

// Close stops every warm server and every cold server still leased.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.cancel()
	slots, leases := p.slots, p.leases
	p.slots, p.leases = nil, map[string]*held{}
	p.mu.Unlock()
	p.wg.Wait()
	var errs []error
	for _, s := range slots {
		errs = append(errs, s.srv.stop())
	}
	for _, h := range leases {
		if h.slot == nil {
			errs = append(errs, h.srv.stop())
		}
	}
	return errors.Join(errs...)
}

// specKey isolates server identity because session-only settings do not prevent sharing a warm server.
func specKey(bin string, env []string) string {
	entries := slices.DeleteFunc(carried(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return !slices.Contains(specNames, name) && !slices.ContainsFunc(carriedPrefixes, func(pre string) bool {
			return strings.HasPrefix(name, pre)
		})
	})
	slices.Sort(entries)
	sum := sha256.Sum256([]byte(bin + "\x00" + strings.Join(entries, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// sessionOnlyOpencodeVars are per-session env names sent via PUT /api/session/:id/environment, never warm-server spec.
var sessionOnlyOpencodeVars = []string{
	passwordEnv, dispatchTokenEnv, "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT",
}

// dispatchTokenEnv is launch.DispatchTokenEnv, the name the routed provider reads its key from.
const dispatchTokenEnv = "CLAUDE_CODE_DISPATCH_TOKEN"

func sameBin(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := exec.LookPath(a)
	rb, errB := exec.LookPath(b)
	if errA != nil || errB != nil {
		return false
	}
	if ea, err := filepath.EvalSymlinks(ra); err == nil {
		ra = ea
	}
	if eb, err := filepath.EvalSymlinks(rb); err == nil {
		rb = eb
	}
	return filepath.Clean(ra) == filepath.Clean(rb)
}

// carried is the part of env a warm server is started with; credentials outside it reach sessions only.
func carried(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(sessionOnlyOpencodeVars, name) {
			continue
		}
		if slices.Contains(carriedNames, name) || slices.ContainsFunc(carriedPrefixes, func(pre string) bool {
			return strings.HasPrefix(name, pre)
		}) {
			out = append(out, kv)
		}
	}
	return out
}

// holderAlive reports a live holder; a holder without a pid and start token is never judged dead.
func holderAlive(h servers.Holder) bool {
	return h.PID <= 0 || h.Start == "" || proc.Alive(h.PID, h.Start)
}
