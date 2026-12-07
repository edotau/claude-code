package agents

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

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/mcp"
)

const (
	codemodeRPCURLEnv   = "CODEMODE_RPC_URL"
	codemodeRPCTokenEnv = "CODEMODE_RPC_TOKEN"
	codemodeJSEnv       = "CODEMODE_JS"
	codemodeKVValCap    = 256 << 10 // 256 KiB per stored KV value
	codemodeKVTotalCap  = 2 << 20   // 2 MiB total KV store per session
	codemodeRPCBodyCap  = 4 << 20   // 4 MiB max HTTP RPC body
	codemodeDefaultLim  = 10
)

type mcpConnectFunc func(context.Context, mcp.ServerConfig) (*sdkmcp.ClientSession, error)

// codemodeToolSummary is one compact row returned by list_tools and search_tools.
type codemodeToolSummary struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// codemodeToolDetail is the full metadata returned by describe_tool for progressive disclosure.
type codemodeToolDetail struct {
	Server      string         `json:"server"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Access      string         `json:"access"`
	Idempotent  bool           `json:"idempotent"`
	InputSchema map[string]any `json:"input_schema"`
}

type cachedTool struct {
	summary   codemodeToolSummary
	lowerName string
	lowerSrv  string
	lowerDesc string
}

type upstreamConn struct {
	session *sdkmcp.ClientSession
	tools   map[string]capability.FunctionTool
	cached  []cachedTool
}

// codemodeHub lazily connects upstream MCP servers, serves a loopback RPC bridge, and keeps session KV state.
type codemodeHub struct {
	connect mcpConnectFunc
	configs map[string]mcp.ServerConfig

	mu        sync.Mutex
	conns     map[string]*upstreamConn
	kv        map[string]json.RawMessage
	kvBytes   int
	rpcURL    string
	rpcToken  string
	rpcSrv    *http.Server
	helperDir string
}

func newCodemodeHub(cfgs map[string]mcp.ServerConfig, connect mcpConnectFunc) *codemodeHub {
	if connect == nil {
		connect = mcp.Connect
	}
	clean := map[string]mcp.ServerConfig{}
	for name, cfg := range cfgs {
		short := strings.TrimPrefix(strings.TrimSpace(name), "mcp:")
		if short == "" || isSelfCodemodeServer(short, cfg) || cfg.Validate() != nil {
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
	return &codemodeHub{connect: connect, configs: clean, conns: map[string]*upstreamConn{}, kv: map[string]json.RawMessage{}}
}

// loadCodemodeServers collects configured MCP servers from capabilities and .mcp.json files, skipping codemode itself.
func loadCodemodeServers(ctx context.Context, workdir string, only []string) map[string]mcp.ServerConfig {
	byID := map[string]mcp.ServerConfig{}
	if set, err := gateway.LoadCapabilities(ctx); err == nil {
		for _, item := range set.Items {
			if item.Kind == capability.KindMCP && item.Enabled {
				byID[item.ID] = mcp.FromCapability(item)
			}
		}
	}
	workflow.LoadMCPJSONServers(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
	if root, err := paths.RepoRoot(workdir); err == nil && root != "" {
		workflow.LoadMCPJSONServers(filepath.Join(root, ".mcp.json"), byID)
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
		if short == "" || isSelfCodemodeServer(short, cfg) || (len(allow) > 0 && !allow[short]) {
			continue
		}
		out[short] = cfg
	}
	return out
}

// isSelfCodemodeServer prevents agents codemode --mcp from recursively mounting itself.
func isSelfCodemodeServer(name string, cfg mcp.ServerConfig) bool {
	if strings.EqualFold(name, "codemode") || strings.EqualFold(name, codemodeMCPName) {
		return true
	}
	return slices.Contains(cfg.Args, "codemode") && (slices.Contains(cfg.Args, "--mcp") || slices.Contains(cfg.Args, "mcp"))
}

// Close tears down the loopback RPC server, helper files, and every connected upstream MCP session.
func (h *codemodeHub) Close() error {
	h.mu.Lock()
	srv, helperDir := h.rpcSrv, h.helperDir
	conns := h.conns
	h.rpcSrv, h.helperDir, h.conns = nil, "", map[string]*upstreamConn{}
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
	for _, c := range conns {
		if c.session != nil {
			errs = append(errs, c.session.Close())
		}
	}
	return errors.Join(errs...)
}

func (h *codemodeHub) serverNames(filter string) []string {
	if f := strings.TrimPrefix(strings.TrimSpace(filter), "mcp:"); f != "" {
		if _, ok := h.configs[f]; ok {
			return []string{f}
		}
		return nil
	}
	names := make([]string, 0, len(h.configs))
	for name := range h.configs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ensureServer lazily opens and caches one upstream MCP session and its discovered tools.
func (h *codemodeHub) ensureServer(ctx context.Context, name string) (*upstreamConn, error) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "mcp:")
	h.mu.Lock()
	if c, ok := h.conns[name]; ok {
		h.mu.Unlock()
		return c, nil
	}
	cfg, ok := h.configs[name]
	h.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown upstream mcp server %q", name)
	}
	connCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	defer cancel()
	sess, err := h.connect(connCtx, cfg)
	if err != nil {
		return nil, err
	}
	tools, err := mcp.DiscoverTools(connCtx, sess)
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	c := buildUpstreamConn(name, sess, tools)
	h.mu.Lock()
	if existing, ok := h.conns[name]; ok {
		h.mu.Unlock()
		_ = sess.Close()
		return existing, nil
	}
	h.conns[name] = c
	h.mu.Unlock()
	return c, nil
}

func buildUpstreamConn(server string, sess *sdkmcp.ClientSession, tools []capability.FunctionTool) *upstreamConn {
	c := &upstreamConn{
		session: sess,
		tools:   make(map[string]capability.FunctionTool, len(tools)),
		cached:  make([]cachedTool, 0, len(tools)),
	}
	lowerSrv := strings.ToLower(server)
	for _, t := range tools {
		name := t.Name()
		desc := t.Spec().Description
		c.tools[name] = t
		c.cached = append(c.cached, cachedTool{
			summary:   codemodeToolSummary{Server: server, Name: name, Description: desc},
			lowerName: strings.ToLower(name),
			lowerSrv:  lowerSrv,
			lowerDesc: strings.ToLower(desc),
		})
	}
	return c
}

func (h *codemodeHub) cachedConns(names []string) ([]*upstreamConn, bool) {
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
func (h *codemodeHub) connectedConns(ctx context.Context, server string) ([]*upstreamConn, []string) {
	names := h.serverNames(server)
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
	item  codemodeToolSummary
	score int
}

// searchTools ranks discovered tools by keyword and substring match using bounded top-K insertion.
func (h *codemodeHub) searchTools(ctx context.Context, query, server string, limit int) ([]codemodeToolSummary, []string) {
	conns, errs := h.connectedConns(ctx, server)
	if limit <= 0 {
		limit = codemodeDefaultLim
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return listCachedTools(conns, limit), errs
	}
	kws := textx.Keywords(q, 16)
	top := make([]scoredTool, 0, min(limit, 32))
	for _, c := range conns {
		for i := range c.cached {
			if s := scoreCachedTool(&c.cached[i], q, kws); s > 0 {
				top = insertTopTool(top, scoredTool{item: c.cached[i].summary, score: s}, limit)
			}
		}
	}
	out := make([]codemodeToolSummary, len(top))
	for i, hit := range top {
		out[i] = hit.item
	}
	return out, errs
}

func listCachedTools(conns []*upstreamConn, limit int) []codemodeToolSummary {
	out := make([]codemodeToolSummary, 0, min(limit, 32))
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

func scoreCachedTool(t *cachedTool, q string, kws []string) int {
	score := 0
	if t.lowerName == q || (len(q) == len(t.lowerSrv)+1+len(t.lowerName) && strings.HasPrefix(q, t.lowerSrv) && q[len(t.lowerSrv)] == '.' && strings.HasSuffix(q, t.lowerName)) {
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
		if strings.Contains(t.lowerSrv, kw) {
			score += 6
		}
		if strings.Contains(t.lowerDesc, kw) {
			score += 3
		}
	}
	return score
}

func (h *codemodeHub) describeTool(ctx context.Context, server, tool string) (codemodeToolDetail, error) {
	c, err := h.ensureServer(ctx, server)
	if err != nil {
		return codemodeToolDetail{}, err
	}
	fn, ok := c.tools[strings.TrimSpace(tool)]
	if !ok {
		return codemodeToolDetail{}, fmt.Errorf("tool %q not found on server %q", tool, server)
	}
	spec := fn.Spec()
	var schema map[string]any
	if sp, ok := fn.(interface{ InputSchema() map[string]any }); ok {
		schema = sp.InputSchema()
	}
	return codemodeToolDetail{
		Server: strings.TrimPrefix(strings.TrimSpace(server), "mcp:"), Name: fn.Name(),
		Description: spec.Description, Access: string(spec.Access), Idempotent: spec.Idempotent, InputSchema: schema,
	}, nil
}

func (h *codemodeHub) callTool(ctx context.Context, server, tool string, args map[string]any) (map[string]any, error) {
	c, err := h.ensureServer(ctx, server)
	if err != nil {
		return nil, err
	}
	fn, ok := c.tools[strings.TrimSpace(tool)]
	if !ok {
		return nil, fmt.Errorf("tool %q not found on server %q", tool, server)
	}
	return fn.Call(ctx, args)
}

func (h *codemodeHub) storeKV(key string, val json.RawMessage) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("key is required")
	}
	if len(val) > codemodeKVValCap {
		return fmt.Errorf("value exceeds %d byte cap", codemodeKVValCap)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(val) == 0 || bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
		h.kvBytes -= len(h.kv[key])
		delete(h.kv, key)
		return nil
	}
	nextTotal := h.kvBytes - len(h.kv[key]) + len(val)
	if nextTotal > codemodeKVTotalCap {
		return fmt.Errorf("session kv store exceeds %d byte cap", codemodeKVTotalCap)
	}
	h.kv[key] = slices.Clone(val)
	h.kvBytes = nextTotal
	return nil
}

func (h *codemodeHub) loadKV(key string) (json.RawMessage, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.kv[strings.TrimSpace(key)]
	return slices.Clone(v), ok
}
