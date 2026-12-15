package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

const workerPathPrefix = "/_workers"

// WorkerStats summarizes a persistent RPC worker pool hosted by the proxy daemon.
type WorkerStats struct {
	Workers int   `json:"workers"`
	Busy    int   `json:"busy"`
	Hits    int64 `json:"hits"`
	Misses  int64 `json:"misses"`
}

// WarmRequest asks the persistent worker pool to hold count idle workers for cwd (1 when unset).
type WarmRequest struct {
	Cwd   string `json:"cwd"`
	Tools bool   `json:"tools"`
	Count int    `json:"count,omitempty"`
}

// DropRequest asks the pool to stop its idle workers in folders about to be removed.
type DropRequest struct {
	Dirs []string `json:"dirs"`
}

// WarmReply is what a warm request found and did: workers ready or starting, newly started, and OpenCode servers up.
type WarmReply struct {
	Ready   int `json:"ready"`
	Started int `json:"started"`
	Servers int `json:"servers"`
}

// String says whether the pools were warm already or had to start.
func (r WarmReply) String() string {
	state := "warm"
	if r.Started > 0 || r.Servers == 0 {
		state = "cold"
	}
	return fmt.Sprintf("pools %s: %d Pi workers ready, %d starting, %d OpenCode servers up", state, r.Ready, r.Started, r.Servers)
}

// SteerRequest delivers a mid-turn steering prompt to an active pooled worker dispatch.
type SteerRequest struct {
	DispatchID string `json:"dispatch_id"`
	Message    string `json:"message"`
}

// WorkerSteerer is optionally implemented by a WorkerRunner that supports live pooled steering.
type WorkerSteerer interface {
	Steer(ctx context.Context, dispatchID, message string) error
}

// WorkerRunner runs one pooled RPC job and streams raw JSONL records to onLine.
type WorkerRunner interface {
	RunStream(ctx context.Context, req json.RawMessage, onLine func(line []byte) error) (warm bool, err error)
	Warm(req WarmRequest) WarmReply
	Drop(dirs []string) int
	Stats() WorkerStats
}

func (s *Server) serveWorkers(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Workers == nil {
		http.Error(w, "no worker pool configured", http.StatusNotFound)
		return
	}
	if _, err := s.cfg.Sessions.Validate(clientToken(r)); err != nil {
		http.Error(w, "invalid or missing session token", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, workerPathPrefix)
	switch {
	case rest == "" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(s.cfg.Workers.Stats())
	case rest == "/run" && r.Method == http.MethodPost:
		s.handleWorkerRun(w, r)
	case rest == "/warm" && r.Method == http.MethodPost:
		s.handleWorkerWarm(w, r)
	case rest == "/drop" && r.Method == http.MethodPost:
		s.handleWorkerDrop(w, r)
	case rest == "/steer" && r.Method == http.MethodPost:
		s.handleWorkerSteer(w, r)
	default:
		http.Error(w, "method or path not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleWorkerWarm(w http.ResponseWriter, r *http.Request) {
	var req WarmRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Cwd) == "" {
		http.Error(w, "invalid warm request", http.StatusBadRequest)
		return
	}
	req.Cwd = strings.TrimSpace(req.Cwd)
	out := s.cfg.Workers.Warm(req)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) handleWorkerDrop(w http.ResponseWriter, r *http.Request) {
	var req DropRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid drop request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"stopped": s.cfg.Workers.Drop(req.Dirs)})
}

func (s *Server) handleWorkerSteer(w http.ResponseWriter, r *http.Request) {
	steerer, ok := s.cfg.Workers.(WorkerSteerer)
	if !ok {
		http.Error(w, "worker steering unsupported", http.StatusNotImplemented)
		return
	}
	var req SteerRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil ||
		strings.TrimSpace(req.DispatchID) == "" || strings.TrimSpace(req.Message) == "" {
		http.Error(w, "invalid steer request", http.StatusBadRequest)
		return
	}
	if err := steerer.Steer(r.Context(), strings.TrimSpace(req.DispatchID), req.Message); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
}

func (s *Server) handleWorkerRun(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || !json.Valid(body) {
		http.Error(w, "invalid worker request", http.StatusBadRequest)
		return
	}
	flusher, _ := w.(http.Flusher)
	var headerOnce sync.Once
	startStream := func() {
		headerOnce.Do(func() {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		})
	}
	started := false
	_, err = s.cfg.Workers.RunStream(r.Context(), body, func(line []byte) error {
		started = true
		startStream()
		if _, werr := w.Write(line); werr != nil {
			return werr
		}
		if len(line) == 0 || line[len(line)-1] != '\n' {
			if _, werr := w.Write([]byte{'\n'}); werr != nil {
				return werr
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if err != nil && !started {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	}
}

// WorkerClient invokes the daemon's /_workers/run NDJSON stream over loopback HTTP.
type WorkerClient struct {
	base  string
	token TokenSource
	http  *http.Client
}

// NewWorkerClient returns a loopback WorkerClient authenticated with what token returns.
func NewWorkerClient(baseURL string, token TokenSource) *WorkerClient {
	base := strings.TrimRight(baseURL, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	return &WorkerClient{base: base, token: token, http: httpx.NewLoopbackClient(0)}
}

// RunStream posts req to /_workers/run and delivers each streamed JSONL line to onLine.
func (c *WorkerClient) RunStream(ctx context.Context, req any, onLine func(line []byte) error) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+workerPathPrefix+"/run", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	c.token.sign(hreq)
	resp, err := c.http.Do(hreq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New("daemon workers: " + strings.TrimSpace(string(msg)))
	}
	return readNDJSON(resp.Body, onLine)
}

// Warm asks the daemon worker pool for idle workers in a folder and returns what it found and started.
func (c *WorkerClient) Warm(ctx context.Context, req WarmRequest) (WarmReply, error) {
	var out WarmReply
	err := c.post(ctx, "/warm", req, &out)
	return out, err
}

// Drop asks the daemon worker pool to stop its idle workers in dirs.
func (c *WorkerClient) Drop(ctx context.Context, dirs []string) error {
	var out struct{}
	return c.post(ctx, "/drop", DropRequest{Dirs: dirs}, &out)
}

func (c *WorkerClient) post(ctx context.Context, path string, req, out any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+workerPathPrefix+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	c.token.sign(hreq)
	resp, err := c.http.Do(hreq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New("daemon workers " + path + ": " + strings.TrimSpace(string(msg)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(out)
}

// Steer sends a mid-turn steering prompt to dispatchID on the daemon's warm worker pool.
func (c *WorkerClient) Steer(ctx context.Context, dispatchID, message string) error {
	raw, err := json.Marshal(SteerRequest{DispatchID: dispatchID, Message: message})
	if err != nil {
		return err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+workerPathPrefix+"/steer", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	c.token.sign(hreq)
	resp, err := c.http.Do(hreq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New("daemon workers steer: " + strings.TrimSpace(string(msg)))
	}
	return nil
}

func readNDJSON(r io.Reader, onLine func(line []byte) error) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if cerr := onLine(trimmed); cerr != nil {
				return cerr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
