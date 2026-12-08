package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
)

// leaseProbeTimeout bounds the lease count so a stuck pool never stalls /healthz.
const leaseProbeTimeout = time.Second

// Health is the /healthz reply; it names no token, password or secret.
type Health struct {
	OK         bool                 `json:"ok"`
	PID        int                  `json:"pid"`
	ExeHash    string               `json:"exehash"`
	BuildStamp string               `json:"build_stamp"`
	UptimeS    int64                `json:"uptime_s"`
	Sessions   int                  `json:"sessions"`
	Teams      int                  `json:"teams"`
	Addr       string               `json:"addr"`
	Leases     int                  `json:"leases"`
	Workers    int                  `json:"workers,omitempty"`
	Dispatches int                  `json:"dispatches,omitempty"`
	Status     servers.ServerStatus `json:"status"`
	Inflight   int64                `json:"inflight"`
	MaskSock   string               `json:"mask_sock,omitempty"`
}

// Health snapshots the daemon; OK is true only while it is serving.
func (s *Server) Health(ctx context.Context) Health {
	st, _ := s.status.Load().(servers.ServerStatus)
	h := Health{
		OK: st == servers.ServerUp, PID: os.Getpid(), ExeHash: s.cfg.ExeHash, BuildStamp: s.cfg.BuildStamp,
		Sessions: s.cfg.Sessions.Count(), Addr: s.Addr(), Status: st, Inflight: s.inflight.Load(),
	}
	if !s.started.IsZero() {
		h.UptimeS = int64(time.Since(s.started).Seconds())
	}
	if t := s.teams(); t != nil {
		h.Teams = t.Count()
	}
	if s.cfg.Mask != nil {
		h.MaskSock = s.cfg.Mask.Path()
	}
	h.Leases = s.leaseCount(ctx)
	if s.cfg.Workers != nil {
		h.Workers = s.cfg.Workers.Stats().Workers
	}
	if s.cfg.Dispatches != nil {
		h.Dispatches = s.cfg.Dispatches.Active()
	}
	return h
}

func (s *Server) leaseCount(ctx context.Context) int {
	if s.cfg.Leases == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, leaseProbeTimeout)
	defer cancel()
	leases, err := s.cfg.Leases.Leases(ctx)
	if err != nil {
		return -1
	}
	return len(leases)
}

// Leases exposes the injected lease manager for status and cleanup; nil when the daemon hosts no pool.
func (s *Server) Leases() servers.LeaseManager { return s.cfg.Leases }

func (s *Server) serveHealth(w http.ResponseWriter, r *http.Request) {
	h := s.Health(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !h.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(h)
}
