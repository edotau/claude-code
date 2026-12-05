// Package server serves remote devices on this node's Tailscale address and, for local tools, on loopback.
package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// DefaultPort is fixed so a client can reach a host by name alone; --port moves it.
const DefaultPort = 18766

// Method is one RPC the embedding application serves; Drive methods need the drive scope and a request id.
type Method struct {
	Drive bool
	Call  func(ctx context.Context, params []byte) (any, error)
}

// Config has no bind-address override: TailscaleAddress is always used, plus 127.0.0.1 when Loopback is set.
type Config struct {
	StateDir string
	Port     int // Zero asks the kernel for an available port on the Tailscale address.
	Level    proto.Level
	Grant    proto.Scope // scope a redeemed pairing code receives; empty means view
	// Sessions must return current, read-only display metadata and honor context cancellation.
	Sessions func(context.Context) ([]proto.SessionStatus, error)
	Methods  map[string]Method
	// Loopback verifies a local caller's bearer; nil leaves loopback unbound.
	Loopback func(token string) bool
	// Notify tells the host operator about an approval request; nil drops the notice.
	Notify func(message string)
	// Scrubber should include the embedding application's vault values; built-in token masking always runs.
	Scrubber *redact.Scrubber
	Poll     time.Duration // session watch interval; zero means 2s
}

// Server owns its listeners. No handler is exported that could accidentally be served on another interface.
type Server struct {
	config    Config
	listeners []net.Listener
	http      *http.Server
	devices   *devices.Store
	self      Identity
	serveID   string
	challenge challenge
	started   time.Time
	scrubber  *redact.Scrubber
	events    broadcasts
	calls     replies
}

// New binds immediately; the caller must call Serve or Close. There is no non-Tailscale fallback.
func New(ctx context.Context, config Config) (*Server, error) {
	if config.Port < 0 || config.Port > 65535 {
		return nil, errors.New("devices port must be between 0 and 65535")
	}
	level, err := proto.ParseLevel(string(config.Level))
	if err != nil {
		return nil, err
	}
	config.Level = level
	ip, err := TailscaleAddress(ctx)
	if err != nil {
		return nil, err
	}
	self, err := WhoIs(ctx, ip.String())
	if err != nil {
		return nil, err
	}
	store, err := devices.Open(config.StateDir)
	if err != nil {
		return nil, err
	}
	serveID, err := randomToken("", 8)
	if err != nil {
		return nil, err
	}
	s := &Server{
		config: config, devices: store, self: self, serveID: serveID, started: time.Now().UTC(),
		scrubber: config.Scrubber, events: newBroadcasts(), calls: replies{done: map[string]proto.RPCResponse{}},
	}
	if s.scrubber == nil {
		s.scrubber = redact.NewScrubber()
	}
	if err := s.listen(ctx, ip.String(), config.Port); err != nil {
		return nil, err
	}
	s.http = &http.Server{
		Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
	}
	return s, nil
}

// listen binds the tailnet address first, then loopback on the same port so one port serves both.
func (s *Server) listen(ctx context.Context, ip string, port int) error {
	var lc net.ListenConfig
	tailnet, err := lc.Listen(ctx, "tcp4", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	s.listeners = []net.Listener{tailnet}
	if s.config.Loopback == nil {
		return nil
	}
	_, bound, _ := net.SplitHostPort(tailnet.Addr().String())
	local, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", bound))
	if err != nil {
		_ = tailnet.Close()
		return err
	}
	s.listeners = append(s.listeners, local)
	return nil
}

// Address is the tailnet address; pairing links and client records use it.
func (s *Server) Address() string { return s.listeners[0].Addr().String() }

func (s *Server) Level() proto.Level { return s.config.Level }

// Serve blocks until cancellation, Close or a listener failure; cancellation closes active event streams too.
func (s *Server) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.watch(watch)
	errs := make(chan error, len(s.listeners))
	var wg sync.WaitGroup
	for _, l := range s.listeners {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- s.http.Serve(l) }()
	}
	err := <-errs
	_ = s.Close()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *Server) Close() error {
	errs := []error{s.http.Close()}
	for _, l := range s.listeners {
		if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Revoke is host-local only; API calls and stream writes recheck the registry, not a cached grant.
func (s *Server) Revoke(id proto.DeviceID) error { return s.devices.Revoke(id) }
