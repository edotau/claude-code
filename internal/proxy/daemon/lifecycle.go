package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	// StateFile is the daemon's runtime record under the state dir; it is removed when the daemon exits.
	StateFile     = "proxy.json"
	stateSchema   = 1
	stopPoll      = 100 * time.Millisecond
	stopGrace     = 10 * time.Second
	healthTimeout = 2 * time.Second
)

// StatePath is <stateDir>/proxy.json.
func StatePath(stateDir string) string { return filepath.Join(stateDir, StateFile) }

// ExeHash is the SHA-256 of the running executable, compared on upgrade.
func ExeHash() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return fsx.SHA256File(exe)
}

func (s *Server) writeState() error {
	if s.cfg.StateDir == "" {
		return nil
	}
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		return err
	}
	rt := servers.ServerRuntime{
		Schema: stateSchema, ID: servers.KindProxy.ID(), Kind: servers.KindProxy, PID: pid, Start: start,
		Endpoints: []servers.Endpoint{{Link: servers.LinkLoopback, Addr: s.Addr()}},
		Started:   s.started, Build: s.cfg.BuildStamp, Exe: s.cfg.ExeHash, Status: servers.ServerUp,
	}
	if s.cfg.Mask != nil {
		rt.Endpoints = append(rt.Endpoints, servers.Endpoint{Link: servers.LinkUnix, Addr: s.cfg.Mask.Path()})
	}
	data, err := json.MarshalIndent(rt, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(StatePath(s.cfg.StateDir), append(data, '\n'), 0o600)
}

// removeState deletes proxy.json only when it still names this process, so a successor's record survives.
func removeState(stateDir string) {
	rt, err := ReadState(stateDir)
	if err == nil && rt.PID == os.Getpid() {
		_ = os.Remove(StatePath(stateDir))
	}
}

// ReadState loads proxy.json; os.ErrNotExist means no daemon has recorded itself.
func ReadState(stateDir string) (servers.ServerRuntime, error) {
	data, err := os.ReadFile(StatePath(stateDir))
	if err != nil {
		return servers.ServerRuntime{}, err
	}
	var rt servers.ServerRuntime
	if err := json.Unmarshal(data, &rt); err != nil {
		return servers.ServerRuntime{}, fmt.Errorf("daemon: decode %s: %w", StateFile, err)
	}
	if rt.Schema > stateSchema {
		return servers.ServerRuntime{}, fmt.Errorf("daemon: %s schema %d is newer than %d", StateFile, rt.Schema, stateSchema)
	}
	return rt, nil
}

// Status is what a launcher learns about the daemon.
type Status struct {
	State    servers.ServerRuntime `json:"state"`
	Recorded bool                  `json:"recorded"`
	Alive    bool                  `json:"alive"`   // pid and start token match
	Healthy  bool                  `json:"healthy"` // /healthz answered ok
	Health   *Health               `json:"health,omitempty"`
}

// Lifecycle inspects, stops and upgrades the daemon recorded under StateDir; Start spawns a fresh one.
type Lifecycle struct {
	StateDir string
	Start    func(ctx context.Context) error
	Client   *http.Client
}

// Status reads proxy.json and verifies both process liveness and /healthz.
func (l *Lifecycle) Status(ctx context.Context) (Status, error) {
	rt, err := ReadState(l.StateDir)
	if errors.Is(err, os.ErrNotExist) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, err
	}
	st := Status{State: rt, Recorded: true, Alive: proc.Alive(rt.PID, rt.Start)}
	if !st.Alive {
		return st, nil
	}
	if h, err := l.health(ctx, rt); err == nil {
		st.Health, st.Healthy = &h, h.OK
	}
	return st, nil
}

func (l *Lifecycle) health(ctx context.Context, rt servers.ServerRuntime) (Health, error) {
	addr := loopbackAddr(rt)
	if addr == "" {
		return Health{}, errors.New("daemon: record has no loopback endpoint")
	}
	return l.Probe(ctx, addr)
}

// Probe asks a loopback address for /healthz without the record, so a daemon the record no longer names still shows.
func (l *Lifecycle) Probe(ctx context.Context, addr string) (Health, error) {
	client := l.Client
	if client == nil {
		client = httpx.NewLoopbackClient(healthTimeout)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return Health{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Health{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var h Health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return Health{}, err
	}
	return h, nil
}

func loopbackAddr(rt servers.ServerRuntime) string {
	for _, ep := range rt.Endpoints {
		if ep.Link == servers.LinkLoopback {
			return ep.Addr
		}
	}
	return ""
}

// Stop sends SIGTERM, waits for a drained exit, escalates to SIGKILL after the grace, then removes a stale record.
func (l *Lifecycle) Stop(ctx context.Context) error {
	st, err := l.Status(ctx)
	if err != nil || !st.Recorded {
		return err
	}
	if st.Alive {
		if err := signalAndWait(ctx, st.State); err != nil {
			return err
		}
	}
	// Re-read proxy.json before removing so we never delete a record written by a newly started replacement daemon.
	if cur, rerr := ReadState(l.StateDir); rerr == nil && cur.PID != st.State.PID {
		return nil
	}
	err = os.Remove(StatePath(l.StateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func signalAndWait(ctx context.Context, rt servers.ServerRuntime) error {
	p, err := os.FindProcess(rt.PID)
	if err != nil {
		return err
	}
	if err := p.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("daemon: signal pid %d: %w", rt.PID, err)
	}
	deadline := time.Now().Add(stopGrace)
	for proc.Alive(rt.PID, rt.Start) {
		if time.Now().After(deadline) {
			_ = p.Kill()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stopPoll):
		}
	}
	return nil
}

// RestartIfChanged replaces a daemon whose exe hash differs, or starts one when none is alive; true if it acted.
func (l *Lifecycle) RestartIfChanged(ctx context.Context, currentExeHash string) (bool, error) {
	st, err := l.Status(ctx)
	if err != nil {
		return false, err
	}
	if st.Alive && st.State.Exe == currentExeHash {
		return false, nil
	}
	if st.Recorded {
		if err := l.Stop(ctx); err != nil {
			return false, err
		}
	}
	if l.Start == nil {
		return st.Alive, nil
	}
	if err := l.Start(ctx); err != nil {
		return false, fmt.Errorf("daemon: start: %w", err)
	}
	return true, nil
}

// Port returns the recorded loopback port, or 0.
func (st Status) Port() int {
	_, port, err := net.SplitHostPort(loopbackAddr(st.State))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}
