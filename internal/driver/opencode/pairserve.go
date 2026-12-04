package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
)

// supervise keeps slot s's server up: spawn, health-check, replace when stale and idle, respawn after a failure.
func (p *Pool) supervise(s *slot) {
	for {
		spec, ok := p.awaitTurn(s)
		if !ok {
			return
		}
		id, err := randHex(12)
		if err != nil {
			return
		}
		asks := filepath.Join(paths.StateDir(), "opencode", "asks-"+id)
		srv, err := p.spawn(spec, proxy.LeaseTagPrefix+id, asks)
		p.mu.Lock()
		s.spawning = false
		if err == nil {
			s.id, s.tag, s.asks, s.srv, s.key = id, proxy.LeaseTagPrefix+id, asks, srv, spec.key
		}
		p.mu.Unlock()
		if err != nil {
			_ = os.RemoveAll(asks)
			fmt.Fprintf(os.Stderr, "proxy: opencode pair: spawn: %v\n", err)
			if !sleepCtx(p.life, pairBackoff) {
				return
			}
			continue
		}
		p.watch(s, srv)
		p.dropSlot(s, asks)
	}
}

// awaitTurn waits until s may spawn (a config exists, the other server is not spawning); false when the pool closes.
func (p *Pool) awaitTurn(s *slot) (pairSpec, bool) {
	for {
		p.mu.Lock()
		if p.want != nil && !p.anySpawning() {
			s.spawning = true
			spec := *p.want
			p.mu.Unlock()
			return spec, true
		}
		p.mu.Unlock()
		select {
		case <-p.life.Done():
			return pairSpec{}, false
		case <-s.kick:
		case <-time.After(pluginProofPoll):
		}
	}
}

// anySpawning reports a slot mid-spawn; mu held. One spawn at a time keeps a replacement from taking both servers.
func (p *Pool) anySpawning() bool {
	return slices.ContainsFunc(p.slots[:], func(s *slot) bool { return s.spawning })
}

// watch returns once srv exits, fails its health check, the pool closes, or srv is stale with no sessions left.
func (p *Pool) watch(s *slot, srv *serveProc) {
	t := time.NewTicker(pairHealth)
	defer t.Stop()
	defer srv.stop()
	for {
		check := false
		select {
		case <-p.life.Done():
			return
		case <-srv.exited:
			return
		case <-t.C:
			check = true
		case <-s.kick:
			check = true
		}
		if check && serveCall(p.life, http.MethodGet, srv.base+"/api/info", srv.password) != nil && p.life.Err() == nil {
			fmt.Fprintf(os.Stderr, "proxy: opencode pair %s: health check failed; restarting\n", s.id)
			return
		}
		p.mu.Lock()
		retire := p.want != nil && s.key != p.want.key && s.seats <= 0 && !p.anySpawning()
		p.mu.Unlock()
		if retire {
			return
		}
	}
}

// dropSlot marks s down and ends every session it served (their runs fail on their own), then removes its asks dir.
func (p *Pool) dropSlot(s *slot, asks string) {
	p.mu.Lock()
	s.srv, s.key = nil, ""
	var ids []string
	for id, sess := range p.sessions {
		if sess.slot == s {
			ids = append(ids, id)
		}
	}
	p.mu.Unlock()
	for _, id := range ids {
		p.end(id, false)
	}
	_ = os.RemoveAll(asks)
}

// spawn starts one gated pair serve on the pool's life, routed via /d/<tag>, on a daemon token for every profile.
func (p *Pool) spawn(spec pairSpec, tag, asks string) (*serveProc, error) {
	if err := os.MkdirAll(asks, 0o700); err != nil {
		return nil, err
	}
	_, profileOf, err := pairMenu(proxy.DispatchPrefix+"-", pairTokenStub)
	if err != nil {
		return nil, err
	}
	var profiles []string
	for _, name := range profileOf {
		if !slices.Contains(profiles, name) {
			profiles = append(profiles, name)
		}
	}
	slices.Sort(profiles)
	token, err := p.deps.Mint(profiles)
	if err != nil {
		return nil, fmt.Errorf("opencode pair: token: %w", err)
	}
	set, err := spec.render(proxy.DispatchBase(p.deps.Base(), tag), token, asks)
	if err != nil {
		return nil, err
	}
	env := agent.EnvSpec{Mode: agent.EnvAgent, Set: set, Agent: row.Name}.Environ(p.life)
	dir := filepath.Join(paths.StateDir(), "opencode") // never a leaser's worktree, which may go away
	ctx, cancel := context.WithTimeout(p.life, pluginGateTimeout)
	defer cancel()
	return startServe(ctx, p.life, env, func(sctx context.Context, argv, env []string) (*exec.Cmd, *retry.TailBuffer) {
		cmd := exec.CommandContext(sctx, spec.bin, argv...)
		proc.OwnGroup(cmd)
		cmd.Env, cmd.Dir, cmd.WaitDelay = env, dir, 5*time.Second
		tail := &retry.TailBuffer{}
		cmd.Stderr = tail
		return cmd, tail
	})
}

// dispatchEnv is env's HARNESS_DISPATCH_* identity, which the plugin's hooks run with for this session.
func dispatchEnv(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "HARNESS_DISPATCH_") {
			out[k] = v
		}
	}
	return out
}

func envValue(env []string, name string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

func holderLive(pid int, want string) bool {
	start, err := proc.StartTime(pid)
	return !errors.Is(err, proc.ErrNoProcess) && (err != nil || start == want)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// serveJSON sends one Basic-auth JSON request to serve within pluginGateTimeout and decodes a 2xx answer into out.
func serveJSON(ctx context.Context, method, target, password string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pluginGateTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := loopbackClient.Do(req)
	if err != nil {
		return fmt.Errorf("opencode serve: %s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("opencode serve: %s %s: %s: %.200s", method, req.URL.Path, resp.Status, raw)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// leaseGate leases a proven session on the daemon's warm pair; stop releases it (the server stays up).
func leaseGate(ctx context.Context, bin string, env []string, req agent.RunOptions) (base, password, sid string, stop func(failed bool), err error) {
	dir, err := gateDir(req.WorkDir)
	if err != nil {
		return "", "", "", nil, err
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return "", "", "", nil, err
	}
	full := agent.EnvSpec{Mode: agent.EnvAgent, Keep: req.KeepEnv, Set: env, PWD: dir}.Environ(ctx)
	rep, err := proxy.LeaseOpencode(ctx, proxy.LeaseRequest{Bin: bin, Dir: dir, Env: full, PID: os.Getpid()})
	if err != nil {
		return "", "", "", nil, err
	}
	release := func(drop bool) { _ = proxy.ReleaseOpencode(context.WithoutCancel(ctx), rep.ID, drop) }
	if rep.Session == "" {
		release(true)
		return "", "", "", nil, errors.New("opencode lease: the daemon answered without a session (an older daemon)")
	}
	if err := (pluginProof{path: rep.ProofPath, nonce: rep.Nonce}).verify(); err != nil {
		release(true)
		return "", "", "", nil, err
	}
	fmt.Fprintf(agent.NoticeOut, "opencode: serve: leased session %s\n", rep.Session)
	return rep.Base, rep.Password, rep.Session, func(failed bool) { release(failed || ctx.Err() != nil) }, nil
}

// gatedServe is a proven server for a tools-on V2 run: a leased warm session, else on any lease error the cold gate.
func gatedServe(ctx context.Context, bin string, env []string, req agent.RunOptions, proof pluginProof) (base, password, sid string, stop func(failed bool), err error) {
	if base, password, sid, stop, err = leaseGate(ctx, bin, env, req); err == nil {
		return base, password, sid, stop, nil
	}
	fmt.Fprintf(agent.NoticeOut, "opencode: serve: cold (%v)\n", err)
	base, password, kill, err := servePluginGate(ctx, bin, env, req, proof)
	if err != nil {
		return "", "", "", nil, err
	}
	return base, password, "", func(bool) { kill() }, nil
}

// sessionArgv attaches a V2 run to leased session sid: --session sid in place of --title (the session has one).
func sessionArgv(argv []string, sid string) []string {
	out := slices.Clone(argv)
	if i := slices.Index(flagsOnly(out), "--title"); i >= 0 && i+1 < len(out) {
		out = slices.Delete(out, i, i+2)
	}
	if len(out) == 0 {
		return out
	}
	return slices.Insert(out, 1, "--session", sid)
}
