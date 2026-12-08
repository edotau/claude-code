package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

const dispatchPathPrefix = "/_dispatches"

// ErrDispatchNotFound reports a dispatch ID the daemon neither tracks nor finds on disk.
var ErrDispatchNotFound = errors.New("dispatch not found")

// DetachedStart describes one daemon-owned background dispatch launch; secrets stay in vault, never in this payload.
type DetachedStart struct {
	ID      ids.DispatchID `json:"id"`
	Agent   route.AgentID  `json:"agent"`
	Model   route.ModelID  `json:"model,omitempty"`
	Workdir string         `json:"workdir"`
	Task    string         `json:"task"`
	Args    []string       `json:"args"`
	Owner   string         `json:"owner,omitempty"`
	Parent  ids.DispatchID `json:"parent,omitempty"`
	Depth   int            `json:"depth,omitempty"` // the asking process's dispatch depth; the child counts one more
}

// DetachedInfo summarizes one daemon-owned background dispatch.
type DetachedInfo struct {
	ID         ids.DispatchID        `json:"id"`
	Agent      route.AgentID         `json:"agent,omitempty"`
	Model      route.ModelID         `json:"model,omitempty"`
	Status     status.DispatchStatus `json:"status"`
	PID        int                   `json:"pid,omitempty"`
	LogPath    string                `json:"log_path,omitempty"`
	RecordPath string                `json:"record_path,omitempty"`
	StartedAt  time.Time             `json:"started_at,omitzero"`
	DoneAt     time.Time             `json:"done_at,omitzero"`
	Error      string                `json:"error,omitempty"`
}

// DetachedSnapshot pairs daemon supervision info with the latest <id>.json record when present.
type DetachedSnapshot struct {
	Info     DetachedInfo        `json:"info"`
	Dispatch *subagents.Dispatch `json:"dispatch,omitempty"`
}

// DispatchManager owns daemon-supervised background dispatches; injected from a higher layer into daemon.Config.
type DispatchManager interface {
	Start(ctx context.Context, req DetachedStart) (DetachedInfo, error)
	Get(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error)
	Wait(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error)
	Cancel(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error)
	List(ctx context.Context) ([]DetachedInfo, error)
	Stream(ctx context.Context, id ids.DispatchID, onLine func(line []byte) error) error
	Active() int
}

func (s *Server) serveDispatches(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Dispatches == nil {
		http.Error(w, "no detached dispatch manager configured", http.StatusNotFound)
		return
	}
	if _, err := s.cfg.Sessions.Validate(clientToken(r)); err != nil {
		http.Error(w, "invalid or missing session token", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, dispatchPathPrefix)
	switch {
	case rest == "" && r.Method == http.MethodGet:
		s.handleListDispatches(w, r)
	case rest == "" && r.Method == http.MethodPost:
		s.handleStartDispatch(w, r)
	case strings.HasPrefix(rest, "/"):
		s.routeDispatchItem(w, r, strings.TrimPrefix(rest, "/"))
	default:
		http.Error(w, "method or path not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) routeDispatchItem(w http.ResponseWriter, r *http.Request, tail string) {
	rawID, sub, hasSub := strings.Cut(tail, "/")
	id := ids.DispatchID(rawID)
	if !id.IsValid() || strings.Contains(sub, "/") {
		http.Error(w, "invalid dispatch id", http.StatusBadRequest)
		return
	}
	switch {
	case !hasSub && r.Method == http.MethodGet:
		s.writeDispatchSnapshot(w, r, id, s.cfg.Dispatches.Get)
	case !hasSub && r.Method == http.MethodDelete:
		s.writeDispatchSnapshot(w, r, id, s.cfg.Dispatches.Cancel)
	case sub == "wait" && r.Method == http.MethodGet:
		s.writeDispatchSnapshot(w, r, id, s.cfg.Dispatches.Wait)
	case sub == "stream" && r.Method == http.MethodGet:
		s.handleStreamDispatch(w, r, id)
	default:
		http.Error(w, "method or path not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleListDispatches(w http.ResponseWriter, r *http.Request) {
	items, err := s.cfg.Dispatches.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeNoStoreJSON(w, items)
}

func (s *Server) handleStartDispatch(w http.ResponseWriter, r *http.Request) {
	var req DetachedStart
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid detached dispatch request", http.StatusBadRequest)
		return
	}
	info, err := s.cfg.Dispatches.Start(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeNoStoreJSON(w, info)
}

func (s *Server) writeDispatchSnapshot(
	w http.ResponseWriter, r *http.Request, id ids.DispatchID,
	fn func(context.Context, ids.DispatchID) (DetachedSnapshot, error),
) {
	snap, err := fn(r.Context(), id)
	if errors.Is(err, ErrDispatchNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		if r.Context().Err() != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeNoStoreJSON(w, snap)
}

func (s *Server) handleStreamDispatch(w http.ResponseWriter, r *http.Request, id ids.DispatchID) {
	flusher, _ := w.(http.Flusher)
	var headerOnce sync.Once
	started := false
	err := s.cfg.Dispatches.Stream(r.Context(), id, func(line []byte) error {
		started = true
		headerOnce.Do(func() {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		})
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
		code := http.StatusInternalServerError
		if errors.Is(err, ErrDispatchNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
	}
}

func writeNoStoreJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// DispatchClient talks to the daemon's /_dispatches endpoints over loopback HTTP.
type DispatchClient struct {
	base  string
	token string
	http  *http.Client
}

// NewDispatchClient returns a loopback DispatchClient authenticated with token.
func NewDispatchClient(baseURL, token string) *DispatchClient {
	base := strings.TrimRight(baseURL, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	return &DispatchClient{base: base, token: token, http: httpx.NewLoopbackClient(0)}
}

func (c *DispatchClient) Start(ctx context.Context, req DetachedStart) (DetachedInfo, error) {
	var info DetachedInfo
	err := c.doJSON(ctx, http.MethodPost, dispatchPathPrefix, req, &info)
	return info, err
}

func (c *DispatchClient) Get(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	var snap DetachedSnapshot
	err := c.doJSON(ctx, http.MethodGet, dispatchPathPrefix+"/"+url.PathEscape(string(id)), nil, &snap)
	return snap, err
}

func (c *DispatchClient) Wait(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	var snap DetachedSnapshot
	err := c.doJSON(ctx, http.MethodGet, dispatchPathPrefix+"/"+url.PathEscape(string(id))+"/wait", nil, &snap)
	return snap, err
}

func (c *DispatchClient) Cancel(ctx context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	var snap DetachedSnapshot
	err := c.doJSON(ctx, http.MethodDelete, dispatchPathPrefix+"/"+url.PathEscape(string(id)), nil, &snap)
	return snap, err
}

func (c *DispatchClient) List(ctx context.Context) ([]DetachedInfo, error) {
	var items []DetachedInfo
	err := c.doJSON(ctx, http.MethodGet, dispatchPathPrefix, nil, &items)
	return items, err
}

func (c *DispatchClient) Stream(ctx context.Context, id ids.DispatchID, onLine func(line []byte) error) error {
	path := dispatchPathPrefix + "/" + url.PathEscape(string(id)) + "/stream"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return ErrDispatchNotFound
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("daemon dispatches: %s", strings.TrimSpace(string(msg)))
	}
	return readNDJSON(resp.Body, onLine)
}

func (c *DispatchClient) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return ErrDispatchNotFound
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("daemon dispatches: %s", strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
