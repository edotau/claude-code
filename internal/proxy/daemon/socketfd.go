package daemon

import (
	"bytes"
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

// HandoffRequestSchema versions the POST /handoff body; a daemon that predates the body ignores it and hands off.
const HandoffRequestSchema = 1

// HandoffRequest is the POST /handoff body; IfIdle asks the daemon to refuse while it holds harness work.
type HandoffRequest struct {
	Schema int  `json:"schema"`
	IfIdle bool `json:"if_idle,omitempty"`
}

// HandoffBusy is the work an if-idle handoff refused to cut off, counted when the daemon served the request.
type HandoffBusy struct {
	Inflight   int64 `json:"inflight"`
	Leases     int   `json:"leases"`
	Dispatches int   `json:"dispatches"`
}

// Idle reports that no call, lease or dispatch would be cut off.
func (b HandoffBusy) Idle() bool { return b.Inflight <= 0 && b.Leases <= 0 && b.Dispatches <= 0 }

// BusyError is the typed refusal of an if-idle handoff, served as HTTP 409 with the busy counts.
type BusyError struct{ Busy HandoffBusy }

func (e *BusyError) Error() string {
	return fmt.Sprintf("daemon: busy: %d in flight, %d leases, %d dispatches",
		e.Busy.Inflight, e.Busy.Leases, e.Busy.Dispatches)
}

// handoffReply is the POST /handoff response; Busy is set only on a 409 refusal.
type handoffReply struct {
	OK    bool         `json:"ok"`
	PID   int          `json:"pid,omitempty"`
	Error string       `json:"error,omitempty"`
	Busy  *HandoffBusy `json:"busy,omitempty"`
}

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
func (l *Lifecycle) Handoff(ctx context.Context, in HandoffRequest) (int, error) {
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
	in.Schema = HandoffRequestSchema
	body, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/handoff", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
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
	var out handoffReply
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("daemon: decode handoff response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode == http.StatusConflict && out.Busy != nil {
		return 0, &BusyError{Busy: *out.Busy}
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
