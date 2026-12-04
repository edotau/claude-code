// Package server serves pairing and read-only status exclusively on the installed Tailscale node's address.
package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/pair/devices"
	"github.com/edotau/claude-code/internal/pair/proto"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// Config has no bind-address override: TailscaleAddress is always used.
type Config struct {
	StateDir string
	Port     int // Zero asks the kernel for an available port on the Tailscale address.
	// Sessions must return current, read-only display metadata and honor context cancellation.
	Sessions func(context.Context) ([]proto.SessionStatus, error)
	// Scrubber should include the embedding application's vault values; built-in token masking always runs.
	Scrubber *redact.Scrubber
}

// Server owns its listener. No handler is exported that could accidentally be served on another interface.
type Server struct {
	listener  net.Listener
	http      *http.Server
	devices   *devices.Store
	challenge challenge
	started   time.Time
	sessions  func(context.Context) ([]proto.SessionStatus, error)
	scrubber  *redact.Scrubber
	events    broadcasts
}

// New binds immediately; the caller must call Serve or Close. There is no non-Tailscale fallback.
func New(ctx context.Context, config Config) (*Server, error) {
	if config.Port < 0 || config.Port > 65535 {
		return nil, errors.New("pairing port must be between 0 and 65535")
	}
	ip, err := TailscaleAddress(ctx)
	if err != nil {
		return nil, err
	}
	store, err := devices.Open(config.StateDir)
	if err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp4", net.JoinHostPort(ip.String(), strconv.Itoa(config.Port)))
	if err != nil {
		return nil, err
	}
	s := &Server{
		listener: listener, devices: store, started: time.Now().UTC(), sessions: config.Sessions,
		scrubber: config.Scrubber, events: broadcasts{clients: make(map[chan proto.SessionEvent]struct{})},
	}
	if s.scrubber == nil {
		s.scrubber = redact.NewScrubber()
	}
	s.http = &http.Server{
		Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
	}
	return s, nil
}

func (s *Server) Address() string { return s.listener.Addr().String() }

// Serve blocks until cancellation, Close or a listener failure; cancellation closes active event streams too.
func (s *Server) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	err := s.http.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *Server) Close() error {
	serverErr := s.http.Close()
	listenerErr := s.listener.Close()
	if errors.Is(listenerErr, net.ErrClosed) {
		listenerErr = nil
	}
	return errors.Join(serverErr, listenerErr)
}

// Revoke is host-local only; API calls and stream writes recheck the registry, not a cached grant.
func (s *Server) Revoke(id proto.DeviceID) error { return s.devices.Revoke(id) }
