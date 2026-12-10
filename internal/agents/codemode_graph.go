package agents

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

const (
	codemodeSliceCacheTTL     = 30 * time.Second
	codemodeSliceCacheCap     = 128
	codemodeSliceMaxStampFile = 32
)

type sliceFileStamp struct {
	path  string
	modNS int64
	size  int64
}

type sliceCacheEntry struct {
	expires time.Time
	stamps  []sliceFileStamp
	res     graph.Result
}

type codemodeSliceCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	cap     int
	entries map[string]sliceCacheEntry
}

var defaultCodemodeSliceCache = &codemodeSliceCache{
	ttl:     codemodeSliceCacheTTL,
	cap:     codemodeSliceCacheCap,
	entries: make(map[string]sliceCacheEntry, 32),
}

func (c *codemodeSliceCache) get(key string, now time.Time) (graph.Result, bool) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if !ok || now.After(entry.expires) {
		return graph.Result{}, false
	}
	for _, st := range entry.stamps {
		info, err := os.Stat(st.path)
		if err != nil || info.ModTime().UnixNano() != st.modNS || info.Size() != st.size {
			return graph.Result{}, false
		}
	}
	res := entry.res
	res.Slices = slices.Clone(entry.res.Slices)
	return res, true
}

func (c *codemodeSliceCache) put(key string, now time.Time, stamps []sliceFileStamp, res graph.Result) {
	if len(stamps) == 0 {
		return
	}
	stored := res
	stored.Slices = slices.Clone(res.Slices)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.cap {
		clear(c.entries)
	}
	c.entries[key] = sliceCacheEntry{expires: now.Add(c.ttl), stamps: stamps, res: stored}
}

func buildSliceStamps(stateDir, root string, res graph.Result) []sliceFileStamp {
	seen := make(map[string]bool, len(res.Slices)+2)
	var stamps []sliceFileStamp
	add := func(p string) bool {
		if p == "" || seen[p] {
			return true
		}
		info, err := os.Stat(p)
		if err != nil {
			return false
		}
		seen[p] = true
		stamps = append(stamps, sliceFileStamp{path: p, modNS: info.ModTime().UnixNano(), size: info.Size()})
		return true
	}
	if !add(filepath.Join(stateDir, "graph")) {
		return nil
	}
	if head := filepath.Join(root, ".git", "HEAD"); head != "" {
		_ = add(head)
	}
	for _, sl := range res.Slices {
		if sl.Path == "" {
			continue
		}
		p := sl.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if !add(p) || len(stamps) > codemodeSliceMaxStampFile {
			return nil
		}
	}
	return stamps
}

type mcpGraphSliceArgs struct {
	Targets      []string `json:"targets,omitempty" jsonschema:"file:line, file:start-end, file#Lline, file#Symbol, file, symbol names, or path scopes with grep"`
	Grep         string   `json:"grep,omitempty" jsonschema:"Search pattern whose matching enclosing declarations are sliced in one call"`
	FixedStrings bool     `json:"fixed_strings,omitempty" jsonschema:"Treat grep pattern as a literal string"`
	Root         string   `json:"root,omitempty" jsonschema:"Optional repository root directory (default: current repo)"`
	Callers      int      `json:"callers,omitempty" jsonschema:"Maximum direct callers per symbol (default 5)"`
	NoCallers    bool     `json:"no_callers,omitempty" jsonschema:"Omit direct caller spans"`
	MaxLines     int      `json:"max_lines,omitempty" jsonschema:"Maximum lines per sliced body (default 160, -1 unbounded)"`
	ContextLines int      `json:"context_lines,omitempty" jsonschema:"Fallback context radius for non-declaration lines (default 15)"`
	Tests        bool     `json:"tests,omitempty" jsonschema:"Include test symbols and test callers"`
	Limit        int      `json:"limit,omitempty" jsonschema:"Maximum slices returned (default 200, 12 for grep, -1 unbounded)"`
}

// registerCodemodeGraphTools mounts direct in-process graph_slice on the harness Meta-MCP server.
func registerCodemodeGraphTools(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        graphserve.ToolSlice,
		Description: "Extract complete enclosing Go/Python/TS/Markdown declaration bodies plus direct caller spans in one call.",
		Annotations: readOnlyToolAnn("Slice Declarations and Callers"),
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpGraphSliceArgs) (*mcp.CallToolResult, graph.Result, error) {
		res, err := execCodemodeSlice(ctx, in)
		if err != nil {
			return nil, graph.Result{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: graphserve.Format(res)}},
		}, res, nil
	})
}

func execCodemodeSlice(ctx context.Context, in mcpGraphSliceArgs) (graph.Result, error) {
	root := paths.RepoRootOrDir(in.Root)
	stateDir := paths.StateDir()
	q := graph.Query{
		Op:           graph.OpSlice,
		Root:         root,
		Targets:      in.Targets,
		Grep:         in.Grep,
		FixedStrings: in.FixedStrings,
		Callers:      in.Callers,
		NoCallers:    in.NoCallers,
		MaxLines:     in.MaxLines,
		ContextLines: in.ContextLines,
		Tests:        in.Tests,
		Limit:        in.Limit,
		ReadOnlySync: true,
	}
	keyBytes, kerr := json.Marshal(q)
	key := stateDir + "\x00" + string(keyBytes)
	now := time.Now()
	if kerr == nil {
		if cached, ok := defaultCodemodeSliceCache.get(key, now); ok {
			return cached, nil
		}
	}
	res, err := codegraph.NewService(stateDir).Query(ctx, q)
	if err != nil {
		return res, err
	}
	if kerr == nil && len(res.Slices) > 0 {
		if stamps := buildSliceStamps(stateDir, root, res); len(stamps) > 0 {
			defaultCodemodeSliceCache.put(key, now, stamps, res)
		}
	}
	return res, nil
}

func (h *codemodeHub) handleRPCSlice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mcpGraphSliceArgs
	if err := json.NewDecoder(io.LimitReader(r.Body, codemodeRPCBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := execCodemodeSlice(r.Context(), req)
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, res)
}
