package codemode

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/tools/web"
)

type mcpCtxSearchArgs struct {
	Queries []string `json:"queries,omitempty" jsonschema:"Search queries or identifiers matched via Porter BM25 + Trigram RRF"`
	Query   string   `json:"query,omitempty" jsonschema:"Single search query shorthand when queries is omitted"`
	Paths   []string `json:"paths,omitempty" jsonschema:"Files, directories, or HTTP/HTTPS URLs to Just-In-Time index and search"`
	Path    string   `json:"path,omitempty" jsonschema:"Single file, directory, or URL shorthand when paths is omitted"`
	Depth   *int     `json:"depth,omitempty" jsonschema:"Directory scan depth (default 2, max 5 for subdirectories)"`
	Scope   string   `json:"scope,omitempty" jsonschema:"Search scope when paths are omitted: worktree (default), session, or all"`
	Limit   int      `json:"limit,omitempty" jsonschema:"Maximum snippets returned (default 5, max 25)"`
	Offset  int      `json:"offset,omitempty" jsonschema:"Result pagination offset"`
	Reverse bool     `json:"reverse,omitempty" jsonschema:"Tail-first chronological ordering for log and trace files"`
}

type mcpCtxExecArgs struct {
	Language       string   `json:"language,omitempty" jsonschema:"Runtime language: bash (default), sh, python, javascript, or go"`
	Code           string   `json:"code,omitempty" jsonschema:"Inline source snippet to execute"`
	File           string   `json:"file,omitempty" jsonschema:"Optional script file path when code is omitted"`
	Args           []string `json:"args,omitempty" jsonschema:"Optional command-line arguments passed to the script"`
	Intent         string   `json:"intent,omitempty" jsonschema:"Short description of what this execution extracts"`
	TimeoutMS      int      `json:"timeout_ms,omitempty" jsonschema:"Wall-clock timeout in milliseconds (default 30000, max 600000)"`
	MaxOutputBytes int      `json:"max_output_bytes,omitempty" jsonschema:"Maximum inline preview bytes returned to context (default 4096)"`
}

type mcpCtxBatchArgs struct {
	Commands       []string `json:"commands" jsonschema:"Shell commands to execute and index together"`
	Queries        []string `json:"queries,omitempty" jsonschema:"Optional search queries to filter combined output via RRF"`
	Serial         bool     `json:"serial,omitempty" jsonschema:"Run commands sequentially instead of bounded parallel execution"`
	TimeoutMS      int      `json:"timeout_ms,omitempty" jsonschema:"Per-command timeout in milliseconds (default 30000)"`
	MaxOutputBytes int      `json:"max_output_bytes,omitempty" jsonschema:"Maximum inline preview bytes when queries are omitted (default 4096)"`
	Limit          int      `json:"limit,omitempty" jsonschema:"Maximum matched chunks returned when queries are set (default 8)"`
}

func openCtxStore(ctx context.Context, extraEnv []string) (*ctxstore.Store, error) {
	cwd, _ := os.Getwd()
	return ctxstore.Open(ctx, ctxstore.Options{
		StateDir: paths.StateDir(),
		Workdir:  cwd,
		ExtraEnv: extraEnv,
		FetchURL: fetchCleanWebText,
	})
}

func fetchCleanWebText(ctx context.Context, rawURL string, maxBytes int64) (string, error) {
	page, err := web.Fetch(ctx, nil, rawURL, maxBytes)
	if err != nil {
		return "", err
	}
	if page.Title != "" {
		return "# " + page.Title + "\n\n" + page.Content, nil
	}
	return page.Content, nil
}

func spillTruncatedScript(ctx context.Context, lang string, stdout, stderr []byte) string {
	full := strings.TrimSpace(string(stdout))
	if errStr := strings.TrimSpace(string(stderr)); errStr != "" {
		full = strings.TrimSpace(full + "\n[stderr]\n" + errStr)
	}
	if full == "" {
		return ""
	}
	st, err := openCtxStore(ctx, nil)
	if err != nil {
		return ""
	}
	defer func() { _ = st.Close() }()
	res, err := st.Index(ctx, memo.CtxIndexRequest{
		Schema:  memo.CtxSchema,
		Kind:    "execution",
		Label:   "run_script (" + lang + ")",
		Path:    fmt.Sprintf("exec:run_script-%s-%s", lang, strings.ToLower(rand.Text()[:10])),
		Content: full,
	})
	if err != nil {
		return ""
	}
	return res.Path
}

func registerCtxTools(s *mcp.Server, hub *Hub) {
	registerCtxSearchTool(s)
	registerCtxExecTool(s, hub)
	registerCtxBatchTool(s, hub)
}

func registerCtxSearchTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name: "ctx_search",
		Description: "Search local SQLite external-content FTS5 (Porter BM25 + Trigram RRF) across spilled command outputs, " +
			"logs, files, directories, and URLs. Pass paths to Just-In-Time index unindexed or modified targets; " +
			"pass reverse=true for tail-first log inspection.",
		Annotations: ReadOnlyToolAnn("Search Context Store"),
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCtxSearchArgs) (*mcp.CallToolResult, memo.CtxSearchResult, error) {
		res, err := execCtxSearch(ctx, in)
		if err != nil {
			return nil, memo.CtxSearchResult{}, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ctxstore.FormatSearch(res)}}}, res, nil
	})
}

func registerCtxExecTool(s *mcp.Server, hub *Hub) {
	tool := &mcp.Tool{
		Name: "ctx_execute",
		Description: "Execute bash, sh, python, javascript, or go code to filter large logs, datasets, or API responses " +
			"without dumping raw output into context. Full output is scrubbed and indexed into ctx_search; only a compact " +
			"head+diagnostics+tail preview (default 4 KB) is returned.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCtxExecArgs) (*mcp.CallToolResult, memo.CtxExecResult, error) {
		extraEnv, _ := hub.bridgeEnv()
		st, err := openCtxStore(ctx, extraEnv)
		if err != nil {
			return nil, memo.CtxExecResult{}, err
		}
		defer func() { _ = st.Close() }()
		res, err := st.Execute(ctx, memo.CtxExecRequest{
			Schema: memo.CtxSchema, Language: in.Language, Code: in.Code, File: in.File, Args: in.Args,
			Intent: in.Intent, TimeoutMS: in.TimeoutMS, MaxOutputBytes: in.MaxOutputBytes,
		})
		if err != nil {
			return nil, memo.CtxExecResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: ctxstore.FormatExec(res)}},
			IsError: !res.OK,
		}, res, nil
	})
}

func registerCtxBatchTool(s *mcp.Server, hub *Hub) {
	tool := &mcp.Tool{
		Name: "ctx_batch",
		Description: "Execute multiple shell commands concurrently (or serially), index all outputs into ctx_search, " +
			"and return only RRF-matched query snippets or a compact preview to preserve context tokens.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCtxBatchArgs) (*mcp.CallToolResult, memo.CtxBatchResult, error) {
		res, err := execCtxBatch(ctx, hub, in)
		if err != nil {
			return nil, memo.CtxBatchResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: ctxstore.FormatBatch(res)}},
			IsError: res.Failed == res.CommandsRun && res.CommandsRun > 0,
		}, res, nil
	})
}

func execCtxSearch(ctx context.Context, in mcpCtxSearchArgs) (memo.CtxSearchResult, error) {
	st, err := openCtxStore(ctx, nil)
	if err != nil {
		return memo.CtxSearchResult{}, err
	}
	defer func() { _ = st.Close() }()
	queries := mergeListAndSingle(in.Queries, in.Query)
	targets := mergeListAndSingle(in.Paths, in.Path)
	return st.Search(ctx, memo.CtxSearchRequest{
		Schema:  memo.CtxSchema,
		Queries: queries,
		Paths:   targets,
		Depth:   in.Depth,
		Scope:   memo.CtxScope(strings.TrimSpace(in.Scope)),
		Limit:   in.Limit,
		Offset:  in.Offset,
		Reverse: in.Reverse,
	})
}

func execCtxBatch(ctx context.Context, hub *Hub, in mcpCtxBatchArgs) (memo.CtxBatchResult, error) {
	var extraEnv []string
	if hub != nil {
		extraEnv, _ = hub.bridgeEnv()
	}
	st, err := openCtxStore(ctx, extraEnv)
	if err != nil {
		return memo.CtxBatchResult{}, err
	}
	defer func() { _ = st.Close() }()
	return st.Batch(ctx, memo.CtxBatchRequest{
		Schema:         memo.CtxSchema,
		Commands:       in.Commands,
		Queries:        in.Queries,
		Serial:         in.Serial,
		TimeoutMS:      in.TimeoutMS,
		MaxOutputBytes: in.MaxOutputBytes,
		Limit:          in.Limit,
	})
}

func mergeListAndSingle(list []string, single string) []string {
	var out []string
	for _, item := range list {
		if t := strings.TrimSpace(item); t != "" {
			out = append(out, t)
		}
	}
	if s := strings.TrimSpace(single); s != "" {
		out = append(out, s)
	}
	return out
}

func (h *Hub) handleRPCCtxSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mcpCtxSearchArgs
	if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := execCtxSearch(r.Context(), req)
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, res)
}

func (h *Hub) handleRPCCtxBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mcpCtxBatchArgs
	if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := execCtxBatch(r.Context(), nil, req)
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, res)
}

func formatSpillTail(spillPath string) string {
	return "output truncated -> indexed at " + cmp.Or(spillPath, "ctxstore")
}
