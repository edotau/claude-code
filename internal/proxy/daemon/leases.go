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

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

const leasePathPrefix = "/_leases"

// serveLeases exposes the daemon's LeaseManager to authenticated local callers over loopback HTTP.
func (s *Server) serveLeases(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Leases == nil {
		http.Error(w, "no lease pool configured", http.StatusNotFound)
		return
	}
	if _, err := s.cfg.Sessions.Validate(clientToken(r)); err != nil {
		http.Error(w, "invalid or missing session token", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, leasePathPrefix)
	switch {
	case rest == "" && r.Method == http.MethodGet:
		s.handleListLeases(w, r)
	case rest == "" && r.Method == http.MethodPost:
		s.handleAcquireLease(w, r)
	case strings.HasPrefix(rest, "/") && r.Method == http.MethodDelete:
		s.handleReleaseLease(w, r, strings.TrimPrefix(rest, "/"))
	default:
		http.Error(w, "method or path not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleListLeases(w http.ResponseWriter, r *http.Request) {
	leases, err := s.cfg.Leases.Leases(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(leases)
}

func (s *Server) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	var req servers.LeaseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid lease request", http.StatusBadRequest)
		return
	}
	grant, err := s.cfg.Leases.Lease(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(grant); err != nil {
		// The caller never saw the grant, so nobody would release it; the request context may already be canceled.
		_ = s.cfg.Leases.Release(context.WithoutCancel(r.Context()), grant.Lease.Lease, true)
	}
}

func (s *Server) handleReleaseLease(w http.ResponseWriter, r *http.Request, tag string) {
	if tag == "" || strings.Contains(tag, "/") {
		http.Error(w, "invalid lease tag", http.StatusBadRequest)
		return
	}
	drop := r.URL.Query().Get("drop") == "true"
	if err := s.cfg.Leases.Release(r.Context(), tag, drop); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// LeaseClient talks to the daemon's /_leases endpoint over loopback HTTP; it satisfies servers.LeaseManager.
type LeaseClient struct {
	base  string
	token string
	http  *http.Client
}

var _ servers.LeaseManager = (*LeaseClient)(nil)

// NewLeaseClient returns a loopback LeaseManager client authenticated with token.
func NewLeaseClient(baseURL, token string) *LeaseClient {
	base := strings.TrimRight(baseURL, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	return &LeaseClient{base: base, token: token, http: httpx.NewLoopbackClient(0)}
}

func (c *LeaseClient) Lease(ctx context.Context, req servers.LeaseRequest) (servers.LeaseGrant, error) {
	var grant servers.LeaseGrant
	err := c.doJSON(ctx, http.MethodPost, leasePathPrefix, req, &grant)
	return grant, err
}

func (c *LeaseClient) Release(ctx context.Context, lease string, drop bool) error {
	path := fmt.Sprintf("%s/%s?drop=%t", leasePathPrefix, url.PathEscape(lease), drop)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

func (c *LeaseClient) Leases(ctx context.Context) ([]servers.Lease, error) {
	var out []servers.Lease
	err := c.doJSON(ctx, http.MethodGet, leasePathPrefix, nil, &out)
	return out, err
}

func (c *LeaseClient) doJSON(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = resp.Status
		}
		return errors.New("daemon leases: " + msg)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}
