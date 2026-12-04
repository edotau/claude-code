package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy"
)

// LeaseInput is one lease ask as the daemon resolved it: Env carries the daemon's route token, KeyEnv a stand-in.
type LeaseInput struct {
	Bin, Dir string
	Env      []string // the full serve env (caller's, route token re-minted by the daemon)
	KeyEnv   []string // Env with every route token replaced by its binding, so the key is stable across callers
	Holder   int      // the leasing process; a busy server whose holder exited is reaped
}

// warm is one daemon-owned gated serve; busy while leased, its proof path fixed and its nonce fresh per lease.
type warm struct {
	key, id, tag string
	srv          *serveProc
	proof, lease string // the proof the plugin writes and the lease file it reads on every (re)load
	dir          string
	busy         bool
	holder       int
	holderStart  string
	dispatch     string
	last         time.Time
}

// Pool is the daemon's warm opencode servers, one lease at a time per server; all memory, killed on Close.
type Pool struct {
	mu       sync.Mutex
	life     context.Context
	cancel   context.CancelFunc
	servers  []*warm
	spawning int
	reaper   sync.Once
}

// maxWarm bounds the warm servers, as the live-session cap bounds idle node processes (agent maxLiveSessions).
const maxWarm = 4

// warmReap is how often the pool drops idle-past-IdleLimit servers and busy ones whose holder exited.
const warmReap = time.Minute

// NewPool is an empty pool whose servers live until Close.
func NewPool() *Pool {
	life, cancel := context.WithCancel(context.Background())
	return &Pool{life: life, cancel: cancel}
}

// Lease hands out an idle server for in's key, re-proved with a fresh nonce, or spawns one; Warm reports reuse.
func (p *Pool) Lease(ctx context.Context, in LeaseInput) (proxy.LeaseReply, error) {
	p.reaper.Do(func() { go p.reap() })
	key := leaseKey(in)
	env := leaseEnv(in.Env)
	start, err := proc.StartTime(in.Holder)
	if err != nil {
		return proxy.LeaseReply{}, fmt.Errorf("opencode lease: holder %d: %w", in.Holder, err)
	}
	if w := p.take(key, in.Holder, start, env); w != nil {
		if rep, err := p.prove(ctx, w, env, true); err == nil {
			return rep, nil
		}
		p.Release(w.id, true) // a dead or unproven server is dropped, never handed out
	}
	if err := p.reserve(); err != nil {
		return proxy.LeaseReply{}, err
	}
	w, err := p.spawn(ctx, in, key, env)
	p.mu.Lock()
	p.spawning--
	if err == nil {
		w.busy, w.holder, w.holderStart = true, in.Holder, start
		p.servers = append(p.servers, w)
	}
	p.mu.Unlock()
	if err != nil {
		return proxy.LeaseReply{}, err
	}
	rep, err := p.prove(ctx, w, env, false)
	if err != nil {
		p.Release(w.id, true)
	}
	return rep, err
}

// take marks the first idle live server for key busy for holder; nil when none.
func (p *Pool) take(key string, holder int, start string, env map[string]string) *warm {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.servers {
		if w.key == key && !w.busy && !exited(w) {
			w.busy, w.holder, w.holderStart, w.dispatch = true, holder, start, env[proc.DispatchIDEnv]
			return w
		}
	}
	return nil
}

// reserve claims a spawn slot, first evicting the longest-idle server at maxWarm; all busy is an error.
func (p *Pool) reserve() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.servers)+p.spawning >= maxWarm {
		var oldest *warm
		for _, w := range p.servers {
			if !w.busy && (oldest == nil || w.last.Before(oldest.last)) {
				oldest = w
			}
		}
		if oldest == nil {
			return fmt.Errorf("opencode lease: all %d warm servers are leased", maxWarm)
		}
		p.dropLocked(oldest)
	}
	p.spawning++
	return nil
}

// spawn starts a gated serve for in on the pool's life; its plugin entry reads the lease file instead of a nonce.
func (p *Pool) spawn(ctx context.Context, in LeaseInput, key string, env map[string]string) (*warm, error) {
	if !filepath.IsAbs(in.Bin) || !filepath.IsAbs(in.Dir) {
		return nil, errors.New("opencode lease: bin and dir must be absolute")
	}
	id, err := randHex(12)
	if err != nil {
		return nil, err
	}
	state := filepath.Join(paths.StateDir(), "opencode")
	w := &warm{key: key, id: id, tag: proxy.LeaseTagPrefix + id, dir: in.Dir, dispatch: env[proc.DispatchIDEnv],
		proof: filepath.Join(state, "proof-lease-"+id), lease: filepath.Join(state, "lease-"+id+".json")}
	spawnEnv, err := w.serveEnv(in.Env, env[proc.DispatchIDEnv])
	if err != nil {
		return nil, err
	}
	srv, err := startServe(ctx, p.life, spawnEnv, func(sctx context.Context, argv, env []string) (*exec.Cmd, *retry.TailBuffer) {
		cmd := exec.CommandContext(sctx, in.Bin, argv...)
		proc.OwnGroup(cmd)
		cmd.Env, cmd.Dir, cmd.WaitDelay = env, in.Dir, 5*time.Second
		tail := &retry.TailBuffer{}
		cmd.Stderr = tail
		return cmd, tail
	})
	if err != nil {
		return nil, err
	}
	w.srv = srv
	return w, nil
}

// serveEnv is env with the proof entry swapped for the lease form and the /d/<dispatch> tag for this server's tag.
func (w *warm) serveEnv(env []string, dispatch string) ([]string, error) {
	if dispatch != "" {
		env = replaceAll(env, proxy.DispatchPrefix+dispatch+"/", proxy.DispatchPrefix+w.tag+"/")
	}
	return mutateOpencodeConfigEnv(env, false, func(cfg map[string]any) {
		eachProof(cfg, func(opts map[string]any) {
			opts["proof"] = map[string]any{"path": w.proof, "lease": w.lease}
		})
	})
}

// prove writes a fresh lease file, (re)loads the location and waits for the plugin's proof; the caller verifies it.
func (p *Pool) prove(ctx context.Context, w *warm, env map[string]string, reuse bool) (proxy.LeaseReply, error) {
	s := w.srv
	if reuse {
		if err := serveCall(ctx, http.MethodGet, s.base+"/api/info", s.password); err != nil {
			return proxy.LeaseReply{}, err
		}
	}
	nonce, err := randHex(16)
	if err != nil {
		return proxy.LeaseReply{}, err
	}
	_ = os.Remove(w.proof)
	if err := writeLeaseFile(w.lease, nonce, env); err != nil {
		return proxy.LeaseReply{}, err
	}
	if reuse { // rebuilds the loaded location, so plugin setup re-runs and re-reads the lease file
		err = serveCall(ctx, http.MethodPost, s.base+"/api/location/reload", s.password)
	}
	if err == nil {
		err = loadLocation(ctx, s.base, s.password, w.dir) // a location opencode disposed of loads afresh
	}
	if err == nil {
		err = pollProof(ctx, w.proof, s.loadFail)
	}
	if err != nil {
		return proxy.LeaseReply{}, agent.ChildErr(ctx, "opencode lease", err, s.tail)
	}
	return proxy.LeaseReply{ID: w.id, Base: s.base, Password: s.password, ProofPath: w.proof, Nonce: nonce, Warm: reuse}, nil
}

// leaseFile is what the V2 plugin's setup reads on a warm server: this lease's nonce and dispatch env.
type leaseFile struct {
	Nonce string            `json:"nonce"`
	Env   map[string]string `json:"env"`
}

// writeLeaseFile writes one lease's challenge (0600); prove removes it once the proof is in or the lease failed.
func writeLeaseFile(path, nonce string, env map[string]string) error {
	b, err := json.Marshal(leaseFile{Nonce: nonce, Env: env})
	if err != nil {
		return err
	}
	return paths.AtomicWrite(path, b, 0o600)
}

// Release ends lease id; drop (or a dead server) kills it, else it idles for the next lease of its key.
func (p *Pool) Release(id string, drop bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.servers {
		if w.id != id {
			continue
		}
		if drop || exited(w) {
			p.dropLocked(w)
		} else {
			w.busy, w.dispatch, w.last = false, "", time.Now()
			_ = os.Remove(w.lease)
		}
		return true
	}
	return false
}

// DispatchOf is the dispatch id leased server tag currently serves, "" when tag is no busy lease.
func (p *Pool) DispatchOf(tag string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.servers {
		if w.tag == tag && w.busy {
			return w.dispatch
		}
	}
	return ""
}

// Close kills every server; the daemon calls it on stop and restart.
func (p *Pool) Close() {
	p.cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range slices.Clone(p.servers) {
		p.dropLocked(w)
	}
}

// dropLocked kills w and forgets it; mu held (the kill waits for serve's exit, bounded by WaitDelay).
func (p *Pool) dropLocked(w *warm) {
	p.servers = slices.DeleteFunc(p.servers, func(x *warm) bool { return x == w })
	w.srv.stop()
	_ = os.Remove(w.proof)
	_ = os.Remove(w.lease)
}

// reap drops servers idle past agent.IdleLimit, exited ones and busy ones whose holder process is gone.
func (p *Pool) reap() {
	t := time.NewTicker(warmReap)
	defer t.Stop()
	for {
		select {
		case <-p.life.Done():
			return
		case <-t.C:
		}
		p.mu.Lock()
		for _, w := range slices.Clone(p.servers) {
			if exited(w) || (!w.busy && time.Since(w.last) > agent.IdleLimit) || (w.busy && !holderLive(w)) {
				p.dropLocked(w)
			}
		}
		p.mu.Unlock()
	}
}

func holderLive(w *warm) bool {
	start, err := proc.StartTime(w.holder)
	return !errors.Is(err, proc.ErrNoProcess) && (err != nil || start == w.holderStart)
}

func exited(w *warm) bool {
	select {
	case <-w.srv.exited:
		return true
	default:
		return false
	}
}

// leaseKey is sha256 of the binary (path, size, mtime), the dir and KeyEnv minus the proof, dispatch env and tag.
func leaseKey(in LeaseInput) string {
	stamp := ""
	if fi, err := os.Stat(in.Bin); err == nil {
		stamp = strconv.FormatInt(fi.Size(), 10) + "@" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
	}
	env := leaseEnv(in.KeyEnv)
	keyEnv := slices.DeleteFunc(slices.Clone(in.KeyEnv), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, perLease := env[name]
		return perLease || name == "PWD"
	})
	if d := env[proc.DispatchIDEnv]; d != "" {
		keyEnv = replaceAll(keyEnv, proxy.DispatchPrefix+d+"/", proxy.DispatchPrefix+"-/")
	}
	keyEnv, _ = mutateOpencodeConfigEnv(keyEnv, true, func(cfg map[string]any) {
		eachProof(cfg, func(opts map[string]any) { delete(opts, "proof") })
	})
	slices.Sort(keyEnv)
	return textutil.SHA256Hex([]byte(strings.Join(append([]string{in.Bin, stamp, in.Dir}, keyEnv...), "\x00")))
}

// leaseEnv is env's per-lease dispatch identity: a warm server's plugin sets it on serve's env every lease.
func leaseEnv(env []string) map[string]string {
	out := map[string]string{proc.DispatchIDEnv: "", proc.DispatchDepthEnv: ""}
	for _, kv := range env {
		if name, v, ok := strings.Cut(kv, "="); ok {
			if _, want := out[name]; want {
				out[name] = v
			}
		}
	}
	return out
}

// eachProof calls fn with the options of every plugin entry that carries a proof.
func eachProof(cfg map[string]any, fn func(opts map[string]any)) {
	list, _ := cfg["plugins"].([]any)
	for _, it := range list {
		entry, _ := it.(map[string]any)
		if opts, _ := entry["options"].(map[string]any); opts != nil && opts["proof"] != nil {
			fn(opts)
		}
	}
}

func replaceAll(env []string, old, repl string) []string {
	out := slices.Clone(env)
	for i, kv := range out {
		out[i] = strings.ReplaceAll(kv, old, repl)
	}
	return out
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("opencode lease: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// leaseGate leases a warm gated server and verifies its proof; stop(failed) releases it, dropping it on failure.
func leaseGate(ctx context.Context, bin string, env []string, req agent.RunOptions) (base, password string, stop func(failed bool), err error) {
	dir, err := gateDir(req.WorkDir)
	if err != nil {
		return "", "", nil, err
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return "", "", nil, err
	}
	full := agent.EnvSpec{Mode: agent.EnvAgent, Keep: req.KeepEnv, Set: env, PWD: dir}.Environ(ctx)
	rep, err := proxy.LeaseOpencode(ctx, proxy.LeaseRequest{Bin: bin, Dir: dir, Env: full, PID: os.Getpid()})
	if err != nil {
		return "", "", nil, err
	}
	release := func(drop bool) { _ = proxy.ReleaseOpencode(context.WithoutCancel(ctx), rep.ID, drop) }
	if err := (pluginProof{path: rep.ProofPath, nonce: rep.Nonce}).verify(); err != nil {
		release(true)
		return "", "", nil, err
	}
	how := "spawned"
	if rep.Warm {
		how = "leased"
	}
	fmt.Fprintf(agent.NoticeOut, "opencode: serve: %s (%s)\n", how, rep.ID)
	return rep.Base, rep.Password, func(failed bool) { release(failed || ctx.Err() != nil) }, nil
}

// gatedServe is a proven server for a tools-on V2 run: a daemon lease, else on any lease error today's cold gate.
func gatedServe(ctx context.Context, bin string, env []string, req agent.RunOptions, proof pluginProof) (string, string, func(failed bool), error) {
	base, password, stop, err := leaseGate(ctx, bin, env, req)
	if err == nil {
		return base, password, stop, nil
	}
	fmt.Fprintf(agent.NoticeOut, "opencode: serve: cold (%v)\n", err)
	base, password, kill, err := servePluginGate(ctx, bin, env, req, proof)
	return base, password, func(bool) { kill() }, err
}
