package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// InheritListenerFDEnv names the extra-file descriptor index a replacement daemon adopts as its loopback listener.
const (
	InheritListenerFDEnv = "CLAUDE_PROXY_INHERIT_FD"
	handoffRequestWait   = 15 * time.Second
)

// ErrHandoffUnsupported reports that a running daemon predates socket handoff or has no replacement spawner wired.
var ErrHandoffUnsupported = errors.New("daemon: listener handoff unsupported")

// Retire stops accepting new connections and drains active streams in the background without killing the process.
func (s *Server) Retire() {
	s.retireOnce.Do(func() { close(s.retireCh) })
}

// Handoff spawns a replacement daemon sharing the open loopback listener FD, waits until it is healthy, then retires.
func (s *Server) Handoff(ctx context.Context) (int, error) {
	if s.cfg.SpawnReplacement == nil {
		return 0, ErrHandoffUnsupported
	}
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	if s.handedOffPID > 0 {
		return s.handedOffPID, nil
	}
	if st, _ := s.status.Load().(servers.ServerStatus); st != servers.ServerUp || s.ln == nil {
		return 0, errors.New("daemon: server is not accepting handoff")
	}
	dupFile, err := dupListenerFile(s.ln)
	if err != nil {
		return 0, err
	}
	defer func() { _ = dupFile.Close() }()
	pid, err := s.cfg.SpawnReplacement(ctx, dupFile)
	if err != nil {
		if s.cfg.Mask == nil {
			s.recoverEndpoints(context.Background())
		}
		return 0, err
	}
	s.handedOffPID = pid
	return pid, nil
}

// recoverEndpoints restores mask.sock and proxy.json when an aborted replacement clobbered either before failing.
func (s *Server) recoverEndpoints(ctx context.Context) {
	if s.cfg.Mask != nil {
		_ = s.cfg.Mask.EnsureBound(ctx)
	}
	if s.cfg.StateDir != "" {
		if rt, err := ReadState(s.cfg.StateDir); err != nil || rt.PID != os.Getpid() {
			_ = s.writeState()
		}
	}
}

// Handoff asks the recorded daemon over its same-UID unix socket to pass its listening FD to a fresh daemon process.
func (l *Lifecycle) Handoff(ctx context.Context) (int, error) {
	rt, err := ReadState(l.StateDir)
	if err != nil || !proc.Alive(rt.PID, rt.Start) {
		return 0, ErrHandoffUnsupported
	}
	sock := unixAddr(rt)
	if sock == "" {
		return 0, ErrHandoffUnsupported
	}
	client := &http.Client{
		Timeout: handoffRequestWait,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sock)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/handoff", nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if isUnsupportedDialError(err) {
			return 0, ErrHandoffUnsupported
		}
		return 0, fmt.Errorf("daemon: handoff request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeHandoffReply(resp)
}

func isUnsupportedDialError(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func decodeHandoffReply(resp *http.Response) (int, error) {
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
		return 0, ErrHandoffUnsupported
	}
	var out struct {
		OK    bool   `json:"ok"`
		PID   int    `json:"pid"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("daemon: decode handoff response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || !out.OK || out.PID <= 0 {
		if out.Error != "" {
			return 0, fmt.Errorf("daemon: handoff: %s", out.Error)
		}
		return 0, fmt.Errorf("daemon: handoff failed with HTTP %d", resp.StatusCode)
	}
	return out.PID, nil
}

func unixAddr(rt servers.ServerRuntime) string {
	for _, ep := range rt.Endpoints {
		if ep.Link == servers.LinkUnix {
			return ep.Addr
		}
	}
	return ""
}
