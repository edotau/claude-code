package codemode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/singleflight"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	RPCURLEnv   = "CODEMODE_RPC_URL"
	RPCTokenEnv = "CODEMODE_RPC_TOKEN"
	JSEnv       = "CODEMODE_JS"
	kvValCap    = 256 << 10
	kvTotalCap  = 2 << 20
	rpcBodyCap  = 4 << 20
	defaultLim  = 10
)

// Options injects higher-layer hooks (capabilities, extra MCP tools, swarm dispatch, prompt caller) downward.
type Options struct {
	LoadCapabilities func(context.Context) (capability.Set, error)
	LoadMCPJSON      func(file string, dst map[string]mcp.ServerConfig)
	RegisterExtra    func(*sdkmcp.Server)
	RunSwarm         func(ctx context.Context, raw json.RawMessage) (any, error)
	ListSwarm        func(parent ids.DispatchID) any
	Prompt           workflow.PromptCaller
}

// ToolSummary is one compact row returned by list_tools and search_tools.
type ToolSummary struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ToolDetail is the full metadata returned by describe_tool for progressive disclosure.
type ToolDetail struct {
	Server      string         `json:"server"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Access      string         `json:"access"`
	Idempotent  bool           `json:"idempotent"`
	InputSchema map[string]any `json:"input_schema"`
}

type cachedTool struct {
	summary   ToolSummary
	lowerName string
	lowerSrv  string
	lowerDesc string
}

// upstreamConn indexes one server; results caches read-only tools for the manager's TTL when configured.
type upstreamConn struct {
	tools   map[string]capability.FunctionTool
	cached  []cachedTool
	results *toolset.Registry
}

// Hub lazily connects upstream MCP servers, serves a loopback RPC bridge, and keeps session KV state.
type Hub struct {
	mgr      *mcp.Manager
	opts     Options
	leases   *leaseTable
	sf       singleflight.Group
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	mu        sync.Mutex
	conns     map[string]*upstreamConn
	kv        map[string]json.RawMessage
	kvBytes   int
	rpcURL    string
	rpcToken  string
	rpcSrv    *http.Server
	helperDir string
	futures   map[string]*goroutineFuture
}

// NewHub builds a Meta-MCP bridge hub from upstream server configs, filtering out recursive self-mounts.
func NewHub(cfgs map[string]mcp.ServerConfig, connect mcp.ConnectFunc, cfg mcp.ManagerConfig, opts Options) *Hub {
	clean := map[string]mcp.ServerConfig{}
	for name, cfg := range cfgs {
		short := strings.TrimPrefix(strings.TrimSpace(name), "mcp:")
		if short == "" || isSelfServer(short, cfg) || cfg.Validate() != nil {
			continue
		}
		cfg.Name = short
		if cfg.Command == "claude-code" {
			if exe, err := os.Executable(); err == nil && exe != "" {
				cfg.Command = exe
			}
		}
		clean[short] = cfg
	}
	mgr := mcp.NewManager(clean, connect, cfg)
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Hub{
		mgr: mgr, opts: opts, leases: newLeaseTable(), bgCtx: bgCtx, bgCancel: bgCancel,
		conns: map[string]*upstreamConn{}, kv: map[string]json.RawMessage{},
	}
}

// LoadServers collects configured MCP servers from capabilities and .mcp.json files, skipping codemode itself.
func LoadServers(ctx context.Context, workdir string, only []string, opts Options) map[string]mcp.ServerConfig {
	byID := map[string]mcp.ServerConfig{}
	if opts.LoadCapabilities != nil {
		if set, err := opts.LoadCapabilities(ctx); err == nil {
			for _, item := range set.Items {
				if item.Kind == capability.KindMCP && item.Enabled {
					byID[item.ID] = mcp.FromCapability(item)
				}
			}
		}
	}
	if opts.LoadMCPJSON != nil {
		opts.LoadMCPJSON(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
		if root, err := paths.RepoRoot(workdir); err == nil && root != "" {
			opts.LoadMCPJSON(filepath.Join(root, ".mcp.json"), byID)
		}
	}
	allow := map[string]bool{}
	for _, s := range only {
		if trimmed := strings.TrimPrefix(strings.TrimSpace(s), "mcp:"); trimmed != "" {
			allow[trimmed] = true
		}
	}
	out := map[string]mcp.ServerConfig{}
	for id, cfg := range byID {
		short := strings.TrimPrefix(strings.TrimSpace(id), "mcp:")
		if short == "" || isSelfServer(short, cfg) || (len(allow) > 0 && !allow[short]) {
			continue
		}
		out[short] = cfg
	}
	return out
}

// isSelfServer prevents agents codemode --mcp from recursively mounting itself.
func isSelfServer(name string, cfg mcp.ServerConfig) bool {
	if strings.EqualFold(name, "codemode") || strings.EqualFold(name, MCPName) {
		return true
	}
	return slices.Contains(cfg.Args, "codemode") && (slices.Contains(cfg.Args, "--mcp") || slices.Contains(cfg.Args, "mcp"))
}

// Close tears down detached futures, the loopback RPC server, helper files, and every connected upstream MCP session.
func (h *Hub) Close() error {
	if h.bgCancel != nil {
		h.bgCancel()
	}
	h.waitDetached(2 * time.Second)
	sliceWrites.Wait()
	h.mu.Lock()
	srv, helperDir := h.rpcSrv, h.helperDir
	h.rpcSrv, h.helperDir, h.conns = nil, "", map[string]*upstreamConn{}
	h.rpcURL, h.rpcToken = "", ""
	h.mu.Unlock()
	var errs []error
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		errs = append(errs, srv.Shutdown(ctx))
		cancel()
	}
	if helperDir != "" {
		errs = append(errs, os.RemoveAll(helperDir))
	}
	errs = append(errs, h.mgr.Close())
	return errors.Join(errs...)
}

func (h *Hub) waitDetached(grace time.Duration) {
	done := make(chan struct{})
	go func() {
		h.bgWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// ServerNames returns configured upstream server names, optionally filtered to one name.
func (h *Hub) ServerNames(filter string) []string {
	if f := strings.TrimPrefix(strings.TrimSpace(filter), "mcp:"); f != "" {
		if h.mgr.Has(f) {
			return []string{f}
		}
		return nil
	}
	return h.mgr.Names()
}

// ensureServer returns one upstream server's tool index, coalescing concurrent cold connects via singleflight.
func (h *Hub) ensureServer(ctx context.Context, name string) (*upstreamConn, error) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "mcp:")
	h.mu.Lock()
	c, ok := h.conns[name]
	h.mu.Unlock()
	if ok {
		return c, nil
	}
	ch := h.sf.DoChan(name, func() (any, error) {
		h.mu.Lock()
		existing, ok := h.conns[name]
		h.mu.Unlock()
		if ok {
			return existing, nil
		}
		base := h.bgCtx
		if base == nil {
			base = context.WithoutCancel(ctx)
		}
		srv, err := h.mgr.Server(base, name)
		if err != nil {
			return nil, err
		}
		built := buildUpstreamConn(name, srv.Tools, h.mgr.Config())
		h.mu.Lock()
		defer h.mu.Unlock()
		if cur, ok := h.conns[name]; ok {
			return cur, nil
		}
		h.conns[name] = built
		return built, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		conn, _ := res.Val.(*upstreamConn)
		return conn, nil
	}
}

func buildUpstreamConn(server string, tools []capability.FunctionTool, cfg mcp.ManagerConfig) *upstreamConn {
	c := &upstreamConn{
		tools:  make(map[string]capability.FunctionTool, len(tools)),
		cached: make([]cachedTool, 0, len(tools)),
	}
	if cfg.CacheTTL > 0 {
		c.results = toolset.NewRegistry(toolset.WithToolCaching(cfg.CacheTTL, cfg.CacheEntries), toolset.WithTools(tools...))
	}
	lowerSrv := strings.ToLower(server)
	for _, t := range tools {
		name := t.Name()
		desc := t.Spec().Description
		c.tools[name] = t
		c.cached = append(c.cached, cachedTool{
			summary:   ToolSummary{Server: server, Name: name, Description: desc},
			lowerName: strings.ToLower(name),
			lowerSrv:  lowerSrv,
			lowerDesc: strings.ToLower(desc),
		})
	}
	return c
}

func (h *Hub) cachedConns(names []string) ([]*upstreamConn, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cached := make([]*upstreamConn, 0, len(names))
	for _, name := range names {
		c, ok := h.conns[name]
		if !ok {
			return nil, false
		}
		cached = append(cached, c)
	}
	return cached, true
}

// connectedConns resolves the requested servers without spawning goroutines when already cached or single.
func (h *Hub) connectedConns(ctx context.Context, server string) ([]*upstreamConn, []string) {
	names := h.ServerNames(server)
	if len(names) == 0 {
		if strings.TrimSpace(server) != "" {
			return nil, []string{fmt.Sprintf("unknown upstream mcp server %q", server)}
		}
		return nil, nil
	}
	if len(names) == 1 {
		c, err := h.ensureServer(ctx, names[0])
		if err != nil {
			return nil, []string{fmt.Sprintf("%s: %v", names[0], err)}
		}
		return []*upstreamConn{c}, nil
	}
	if cached, ok := h.cachedConns(names); ok {
		return cached, nil
	}
	type oneRes struct {
		name string
		conn *upstreamConn
		err  error
	}
	results, _ := parallel.Map(context.WithoutCancel(ctx), len(names), names, func(_ context.Context, name string) (oneRes, error) {
		c, err := h.ensureServer(ctx, name)
		return oneRes{name: name, conn: c, err: err}, nil
	})
	conns := make([]*upstreamConn, 0, len(results))
	var errs []string
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", r.name, r.err))
			continue
		}
		conns = append(conns, r.conn)
	}
	return conns, errs
}

type scoredTool struct {
	item  ToolSummary
	score int
}

// searchTools ranks discovered tools by keyword and substring match using bounded top-K insertion.
func (h *Hub) searchTools(ctx context.Context, query, server string, limit int) ([]ToolSummary, []string) {
	conns, errs := h.connectedConns(ctx, server)
	if limit <= 0 {
		limit = defaultLim
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return listCachedTools(conns, limit), errs
	}
	kws := textx.Keywords(q, 16)
	top := make([]scoredTool, 0, min(limit, 32))
	for _, c := range conns {
		srvScore := 0
		if len(c.cached) > 0 {
			for _, kw := range kws {
				if strings.Contains(c.cached[0].lowerSrv, kw) {
					srvScore += 6
				}
			}
		}
		for i := range c.cached {
			if s := scoreCachedTool(&c.cached[i], q, kws, srvScore); s > 0 {
				top = insertTopTool(top, scoredTool{item: c.cached[i].summary, score: s}, limit)
			}
		}
	}
	out := make([]ToolSummary, len(top))
	for i, hit := range top {
		out[i] = hit.item
	}
	return out, errs
}

func listCachedTools(conns []*upstreamConn, limit int) []ToolSummary {
	out := make([]ToolSummary, 0, min(limit, 32))
	for _, c := range conns {
		for i := range c.cached {
			out = append(out, c.cached[i].summary)
			if len(out) >= limit {
				return out
			}
		}
	}
	return out
}

func compareScoredTool(a, b scoredTool) int {
	if a.score != b.score {
		return cmp.Compare(b.score, a.score)
	}
	if a.item.Server != b.item.Server {
		return cmp.Compare(a.item.Server, b.item.Server)
	}
	return cmp.Compare(a.item.Name, b.item.Name)
}

func insertTopTool(top []scoredTool, cand scoredTool, limit int) []scoredTool {
	if len(top) == limit && compareScoredTool(cand, top[len(top)-1]) >= 0 {
		return top
	}
	pos, _ := slices.BinarySearchFunc(top, cand, compareScoredTool)
	if len(top) < limit {
		top = append(top, scoredTool{})
	}
	copy(top[pos+1:], top[pos:])
	top[pos] = cand
	return top
}

func isQualifiedName(q, srv, name string) bool {
	return len(q) == len(srv)+1+len(name) && q[len(srv)] == '.' &&
		strings.HasPrefix(q, srv) && strings.HasSuffix(q, name)
}

func scoreCachedTool(t *cachedTool, q string, kws []string, srvScore int) int {
	score := srvScore
	if t.lowerName == q || isQualifiedName(q, t.lowerSrv, t.lowerName) {
		score += 100
	} else if strings.Contains(t.lowerName, q) {
		score += 40
	}
	if strings.Contains(t.lowerDesc, q) {
		score += 15
	}
	for _, kw := range kws {
		if strings.Contains(t.lowerName, kw) {
			score += 10
		}
		if strings.Contains(t.lowerDesc, kw) {
			score += 3
		}
	}
	return score
}

func (h *Hub) describeTool(ctx context.Context, server, tool string) (ToolDetail, error) {
	c, err := h.ensureServer(ctx, server)
	if err != nil {
		return ToolDetail{}, err
	}
	fn, ok := c.tools[strings.TrimSpace(tool)]
	if !ok {
		return ToolDetail{}, fmt.Errorf("tool %q not found on server %q", tool, server)
	}
	spec := fn.Spec()
	var schema map[string]any
	if sp, ok := fn.(interface{ InputSchema() map[string]any }); ok {
		schema = sp.InputSchema()
	}
	return ToolDetail{
		Server: strings.TrimPrefix(strings.TrimSpace(server), "mcp:"), Name: fn.Name(),
		Description: spec.Description, Access: string(spec.Access), Idempotent: spec.Idempotent, InputSchema: schema,
	}, nil
}

func (h *Hub) callTool(ctx context.Context, server, tool string, args map[string]any) (map[string]any, error) {
	c, err := h.ensureServer(ctx, server)
	if err != nil {
		return nil, err
	}
	fn, ok := c.tools[strings.TrimSpace(tool)]
	if !ok {
		return nil, fmt.Errorf("tool %q not found on server %q", tool, server)
	}
	if c.results != nil {
		return c.results.CallTool(ctx, fn.Name(), args)
	}
	return fn.Call(ctx, args)
}

func (h *Hub) storeKV(key string, val json.RawMessage) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("key is required")
	}
	if len(val) > kvValCap {
		return fmt.Errorf("value exceeds %d byte cap", kvValCap)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(val) == 0 || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
		h.kvBytes -= len(h.kv[key])
		delete(h.kv, key)
		return nil
	}
	nextTotal := h.kvBytes - len(h.kv[key]) + len(val)
	if nextTotal > kvTotalCap {
		return fmt.Errorf("session kv store exceeds %d byte cap", kvTotalCap)
	}
	h.kv[key] = slices.Clone(val)
	h.kvBytes = nextTotal
	return nil
}

func (h *Hub) loadKV(key string) (json.RawMessage, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.kv[strings.TrimSpace(key)]
	return slices.Clone(v), ok
}
