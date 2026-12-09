package bank

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/memo"
)

const (
	// ToolNameRecall ranks relevant memory notes for a query and active paths.
	ToolNameRecall = "memory.recall"
	// ToolNameReindex updates memory.db from markdown notes and refreshes MEMORY.md.
	ToolNameReindex = "memory.reindex"
	// ToolNameStale reports memory notes carrying stale code citations.
	ToolNameStale = "memory.stale"
	// ToolNameRemember records a session-scoped working memory entry.
	ToolNameRemember = "memory.remember"
	// ToolNameArchive offloads, lists, or restores memory/archive bundles via rclone.
	ToolNameArchive = "memory.archive"
)

// StoreResolver optionally supplies an already-open memo.Store from context (for example a workflow's shared store).
type StoreResolver func(context.Context) memo.Store

// WorkingStoreResolver optionally supplies a session-scoped memo.WorkingStore from context.
type WorkingStoreResolver func(context.Context) memo.WorkingStore

// RecallTool adapts memory bank recall to capability.FunctionTool.
type RecallTool struct {
	resolve StoreResolver
}

// NewRecallTool constructs the memory.recall FunctionTool; resolve may be nil to open DefaultPaths read-only per call.
func NewRecallTool(resolve StoreResolver) RecallTool { return RecallTool{resolve: resolve} }

func (RecallTool) Name() string { return ToolNameRecall }

func (RecallTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameRecall,
		Description: "recall ranked memory notes using workflow shared memory or bank DB",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (RecallTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":         map[string]any{"type": "string"},
			"repo":          map[string]any{"type": "string"},
			"project":       map[string]any{"type": "string"},
			"session_id":    map[string]any{"type": "string"},
			"active_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"keywords":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"limit":         map[string]any{"type": "integer"},
			"max_bytes":     map[string]any{"type": "integer"},
			"max_tokens":    map[string]any{"type": "integer"},
			"include_stale": map[string]any{"type": "boolean"},
		},
	}
}

func (t RecallTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Query        string   `json:"query"`
		Repo         string   `json:"repo"`
		Project      string   `json:"project"`
		SessionID    string   `json:"session_id"`
		ActivePaths  []string `json:"active_paths"`
		Keywords     []string `json:"keywords"`
		Limit        int      `json:"limit"`
		MaxBytes     int      `json:"max_bytes"`
		MaxTokens    int      `json:"max_tokens"`
		IncludeStale bool     `json:"include_stale"`
	}
	if err := decodeBankArgs(ToolNameRecall, args, &in); err != nil {
		return nil, err
	}
	req := memo.RecallRequest{
		Query: in.Query, Repo: in.Repo, Project: in.Project, SessionID: in.SessionID,
		ActivePaths: in.ActivePaths, Keywords: in.Keywords, Limit: in.Limit,
		MaxBytes: in.MaxBytes, MaxTokens: in.MaxTokens, IncludeStale: in.IncludeStale,
	}
	return callWithStore(ctx, ToolNameRecall, t.resolve, func(s memo.Store) (map[string]any, error) {
		res, err := s.Recall(ctx, req)
		if err != nil {
			return nil, bankToolErr(ToolNameRecall, err)
		}
		return encodeBankResult(ToolNameRecall, res)
	})
}

// ReindexTool adapts bank reindexing and MEMORY.md regeneration to capability.FunctionTool.
type ReindexTool struct{}

// NewReindexTool constructs the memory.reindex FunctionTool.
func NewReindexTool() ReindexTool { return ReindexTool{} }

func (ReindexTool) Name() string { return ToolNameReindex }

func (ReindexTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameReindex,
		Description: "reindex memory/ notes into memory.db and refresh MEMORY.md",
		Access:      capability.AccessWrite,
		Idempotent:  true,
	}
}

func (ReindexTool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (ReindexTool) Call(ctx context.Context, _ map[string]any) (map[string]any, error) {
	memDir, dbPath := DefaultPaths()
	store, err := Open(ctx, memDir, dbPath)
	if err != nil {
		return nil, bankToolErr(ToolNameReindex, err)
	}
	defer func() { _ = store.Close() }()
	stats, err := store.Reindex(ctx)
	if err != nil {
		return nil, bankToolErr(ToolNameReindex, err)
	}
	wrote, err := store.WriteIndex(ctx, DefaultIndexRows)
	if err != nil {
		return nil, bankToolErr(ToolNameReindex, err)
	}
	return map[string]any{
		"changed": stats.Changed, "moved": stats.Moved, "removed": stats.Removed, "index_written": wrote,
	}, nil
}

// StaleTool adapts stale citation scanning to capability.FunctionTool.
type StaleTool struct {
	resolve StoreResolver
}

// NewStaleTool constructs the memory.stale FunctionTool with an optional context StoreResolver.
func NewStaleTool(resolve ...StoreResolver) StaleTool {
	var fn StoreResolver
	if len(resolve) > 0 {
		fn = resolve[0]
	}
	return StaleTool{resolve: fn}
}

func (StaleTool) Name() string { return ToolNameStale }

func (StaleTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameStale,
		Description: "report stale code citations in the memory bank",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (StaleTool) InputSchema() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"repo": map[string]any{"type": "string"}},
	}
}

func (t StaleTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := decodeBankArgs(ToolNameStale, args, &in); err != nil {
		return nil, err
	}
	return callWithStore(ctx, ToolNameStale, t.resolve, func(s memo.Store) (map[string]any, error) {
		res, err := s.Recall(ctx, memo.RecallRequest{
			Repo: in.Repo, IncludeStale: true, Limit: 500, Weights: memo.RecallWeights{Graph: -1},
		})
		if err != nil {
			return nil, bankToolErr(ToolNameStale, err)
		}
		notes := []string{}
		for _, h := range res.Hits {
			if h.Stale {
				notes = append(notes, h.Path)
			}
		}
		return map[string]any{"stale_count": len(notes), "notes": notes}, nil
	})
}

// RememberTool records a session-scoped note into the active memo.WorkingStore.
type RememberTool struct {
	resolve WorkingStoreResolver
}

// NewRememberTool constructs the memory.remember FunctionTool backed by resolve.
func NewRememberTool(resolve WorkingStoreResolver) RememberTool {
	return RememberTool{resolve: resolve}
}

func (RememberTool) Name() string { return ToolNameRemember }

func (RememberTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameRemember,
		Description: "record a working-memory note for the active workflow session",
		Access:      capability.AccessWrite,
		Idempotent:  false,
	}
}

func (RememberTool) InputSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"body", "session_id"},
		"properties": map[string]any{
			"session_id": map[string]any{"type": "string"},
			"title":      map[string]any{"type": "string"},
			"body":       map[string]any{"type": "string"},
			"kind":       map[string]any{"type": "string"},
			"path":       map[string]any{"type": "string"},
			"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
	}
}

func (t RememberTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		SessionID string   `json:"session_id"`
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		Kind      string   `json:"kind"`
		Path      string   `json:"path"`
		Tags      []string `json:"tags"`
	}
	if err := decodeBankArgs(ToolNameRemember, args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameRemember, Message: "missing required argument 'body'",
		}
	}
	if t.resolve == nil {
		return nil, &capability.ToolError{
			Code: capability.ErrUnavailable, Tool: ToolNameRemember, Message: "working memory store not configured",
		}
	}
	ws := t.resolve(ctx)
	if ws == nil {
		return nil, &capability.ToolError{
			Code: capability.ErrUnavailable, Tool: ToolNameRemember, Message: "no working memory store in context",
		}
	}
	if strings.TrimSpace(in.SessionID) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameRemember, Message: "missing required argument 'session_id'",
		}
	}
	entry := memo.Entry{
		Title: in.Title, Body: in.Body, Path: in.Path, Tags: in.Tags, Kind: memo.EntryKind(in.Kind),
	}
	if err := ws.Remember(ctx, in.SessionID, entry); err != nil {
		return nil, bankToolErr(ToolNameRemember, err)
	}
	return map[string]any{"remembered": true, "session_id": strings.TrimSpace(in.SessionID)}, nil
}

// ArchiveTool adapts memory/archive rclone offload, list, and restore to capability.FunctionTool.
type ArchiveTool struct{}

// NewArchiveTool constructs the memory.archive FunctionTool.
func NewArchiveTool() ArchiveTool { return ArchiveTool{} }

func (ArchiveTool) Name() string { return ToolNameArchive }

func (ArchiveTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameArchive,
		Description: "offload, list, or restore memory/archive bundles via rclone using state/memory/.env",
		Access:      capability.AccessWrite,
		Idempotent:  false,
	}
}

func (ArchiveTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":       map[string]any{"type": "string", "enum": []string{"offload", "list", "restore"}},
			"dry_run":      map[string]any{"type": "boolean"},
			"min_age":      map[string]any{"type": "string"},
			"bundle":       map[string]any{"type": "boolean"},
			"keep_local":   map[string]any{"type": "boolean"},
			"restore_name": map[string]any{"type": "string"},
			"force":        map[string]any{"type": "boolean"},
			"remote":       map[string]any{"type": "string"},
			"cache_remote": map[string]any{"type": "string"},
			"env_file":     map[string]any{"type": "string"},
		},
	}
}

func (ArchiveTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Action      string `json:"action"`
		DryRun      bool   `json:"dry_run"`
		MinAge      string `json:"min_age"`
		Bundle      *bool  `json:"bundle"`
		KeepLocal   bool   `json:"keep_local"`
		RestoreName string `json:"restore_name"`
		Force       bool   `json:"force"`
		Remote      string `json:"remote"`
		CacheRemote string `json:"cache_remote"`
		EnvFile     string `json:"env_file"`
	}
	if err := decodeBankArgs(ToolNameArchive, args, &in); err != nil {
		return nil, err
	}
	opts := ArchiveOptions{
		EnvPath: in.EnvFile, Remote: in.Remote, CacheRemote: in.CacheRemote,
		MinAge: in.MinAge, Bundle: in.Bundle, DryRun: in.DryRun, KeepLocal: in.KeepLocal, Force: in.Force,
	}
	switch strings.TrimSpace(in.Action) {
	case "", "offload":
		rep, err := OffloadArchive(ctx, opts)
		if err != nil {
			return nil, bankToolErr(ToolNameArchive, err)
		}
		return encodeBankResult(ToolNameArchive, rep)
	case "list":
		rep, err := ListArchives(ctx, opts)
		if err != nil {
			return nil, bankToolErr(ToolNameArchive, err)
		}
		return encodeBankResult(ToolNameArchive, rep)
	case "restore":
		rep, err := RestoreArchive(ctx, opts, strings.TrimSpace(in.RestoreName))
		if err != nil {
			return nil, bankToolErr(ToolNameArchive, err)
		}
		return encodeBankResult(ToolNameArchive, rep)
	default:
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameArchive, Message: "action must be offload, list, or restore",
		}
	}
}

func callWithStore(
	ctx context.Context,
	toolName string,
	resolve StoreResolver,
	fn func(memo.Store) (map[string]any, error),
) (map[string]any, error) {
	if resolve != nil {
		if shared := resolve(ctx); shared != nil {
			return fn(shared)
		}
	}
	memDir, dbPath := DefaultPaths()
	store, err := OpenReadOnlyContext(ctx, memDir, dbPath)
	if err != nil {
		return nil, bankToolErr(toolName, err)
	}
	defer func() { _ = store.Close() }()
	return fn(store)
}

func decodeBankArgs(tool string, args map[string]any, dst any) error {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "encode args", Inner: err}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "decode args", Inner: err}
	}
	return nil
}

func encodeBankResult(tool string, val any) (map[string]any, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "encode result", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "decode result", Inner: err}
	}
	return out, nil
}

func bankToolErr(tool string, err error) error {
	return &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: err.Error(), Inner: err}
}
