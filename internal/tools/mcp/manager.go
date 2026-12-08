package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
)

// ManagerSchema is the version of ManagerConfig.
const ManagerSchema = 1

// ConnectFunc opens one session to a server: Connect in production, an in-memory transport in tests.
type ConnectFunc func(context.Context, ServerConfig) (*sdkmcp.ClientSession, error)

// ManagerConfig is what a Manager applies to every server it connects; the zero value caches nothing.
type ManagerConfig struct {
	Schema       int           `json:"schema"`
	CacheTTL     time.Duration `json:"cache_ttl,omitempty"`     // above zero, read-only tools are marked cacheable
	CacheEntries int           `json:"cache_entries,omitempty"` // results the caller's cache may hold per server
}

// Server is one connected upstream server and the tools discovered on it.
type Server struct {
	Name    string
	Tools   []capability.FunctionTool
	session *sdkmcp.ClientSession
}

// Manager connects named MCP servers on first use, keeps one session each and closes them together.
type Manager struct {
	connect ConnectFunc
	cfg     ManagerConfig
	configs map[string]ServerConfig

	mu      sync.Mutex
	servers map[string]*Server
	closes  int // counts Close calls, so a connect that began before one is not kept after it
}

// NewManager builds a Manager over cfgs, keyed by the name callers ask for; a nil connect means Connect.
func NewManager(cfgs map[string]ServerConfig, connect ConnectFunc, cfg ManagerConfig) *Manager {
	if connect == nil {
		connect = Connect
	}
	if cfg.Schema == 0 {
		cfg.Schema = ManagerSchema
	}
	return &Manager{connect: connect, cfg: cfg, configs: cfgs, servers: map[string]*Server{}}
}

// Config returns the configuration the Manager was built with.
func (m *Manager) Config() ManagerConfig { return m.cfg }

// Has reports whether name is a configured server.
func (m *Manager) Has(name string) bool {
	_, ok := m.configs[name]
	return ok
}

// Names lists the configured servers in sorted order, connected or not.
func (m *Manager) Names() []string {
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Server returns the named server, connecting it and discovering its tools on first use.
func (m *Manager) Server(ctx context.Context, name string) (*Server, error) {
	m.mu.Lock()
	if s, ok := m.servers[name]; ok {
		m.mu.Unlock()
		return s, nil
	}
	began := m.closes
	m.mu.Unlock()
	cfg, ok := m.configs[name]
	if !ok {
		return nil, fmt.Errorf("unknown upstream mcp server %q", name)
	}
	s, err := m.open(ctx, name, cfg)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closes != began {
		_ = s.session.Close()
		return nil, fmt.Errorf("mcp %q: manager closed while connecting", name)
	}
	if existing, ok := m.servers[name]; ok { // a concurrent caller connected first: keep its session
		_ = s.session.Close()
		return existing, nil
	}
	m.servers[name] = s
	return s, nil
}

// open gives the connect and the discovery each the server's own timeout.
func (m *Manager) open(ctx context.Context, name string, cfg ServerConfig) (*Server, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	sess, err := m.connect(connCtx, cfg)
	cancel()
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("connect mcp %q: no session", name)
	}
	discCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	tools, err := DiscoverTools(discCtx, sess)
	cancel()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	if m.cfg.CacheTTL > 0 {
		markCacheable(tools)
	}
	return &Server{Name: name, Tools: tools, session: sess}, nil
}

// markCacheable flags read-only tools: MCP has no cache annotation, so it is the caller's opt-in that decides.
func markCacheable(tools []capability.FunctionTool) {
	for _, t := range tools {
		if mt, ok := t.(*Tool); ok && mt.spec.Access == capability.AccessRead {
			mt.spec.Cacheable = true
		}
	}
}

// Close ends every open session; a later Server call connects again.
func (m *Manager) Close() error {
	m.mu.Lock()
	servers := m.servers
	m.servers = map[string]*Server{}
	m.closes++
	m.mu.Unlock()
	var errs []error
	for _, s := range servers {
		errs = append(errs, s.session.Close())
	}
	return errors.Join(errs...)
}
