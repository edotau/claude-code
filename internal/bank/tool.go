package bank

import (
	"context"
	"encoding/json"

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
)

// StoreResolver optionally supplies an already-open memo.Store from context (for example a workflow's shared store).
type StoreResolver func(context.Context) memo.Store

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

func (t RecallTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Query       string   `json:"query"`
		Repo        string   `json:"repo"`
		ActivePaths []string `json:"active_paths"`
		Limit       int      `json:"limit"`
		MaxBytes    int      `json:"max_bytes"`
	}
	if err := decodeBankArgs(ToolNameRecall, args, &in); err != nil {
		return nil, err
	}
	req := memo.RecallRequest{
		Query: in.Query, Repo: in.Repo, ActivePaths: in.ActivePaths, Limit: in.Limit, MaxBytes: in.MaxBytes,
	}
	if t.resolve != nil {
		if shared := t.resolve(ctx); shared != nil {
			res, err := shared.Recall(ctx, req)
			if err != nil {
				return nil, bankToolErr(ToolNameRecall, err)
			}
			return encodeBankResult(ToolNameRecall, res)
		}
	}
	memDir, dbPath := DefaultPaths()
	store, err := OpenReadOnly(memDir, dbPath)
	if err != nil {
		return nil, bankToolErr(ToolNameRecall, err)
	}
	defer func() { _ = store.Close() }()
	res, err := store.Recall(ctx, req)
	if err != nil {
		return nil, bankToolErr(ToolNameRecall, err)
	}
	return encodeBankResult(ToolNameRecall, res)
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
	wrote, err := store.WriteIndex(ctx, 180)
	if err != nil {
		return nil, bankToolErr(ToolNameReindex, err)
	}
	return map[string]any{
		"changed": stats.Changed, "moved": stats.Moved, "removed": stats.Removed, "index_written": wrote,
	}, nil
}

// StaleTool adapts stale citation scanning to capability.FunctionTool.
type StaleTool struct{}

// NewStaleTool constructs the memory.stale FunctionTool.
func NewStaleTool() StaleTool { return StaleTool{} }

func (StaleTool) Name() string { return ToolNameStale }

func (StaleTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameStale,
		Description: "report stale code citations in the memory bank",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (StaleTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := decodeBankArgs(ToolNameStale, args, &in); err != nil {
		return nil, err
	}
	memDir, dbPath := DefaultPaths()
	store, err := OpenReadOnly(memDir, dbPath)
	if err != nil {
		return nil, bankToolErr(ToolNameStale, err)
	}
	defer func() { _ = store.Close() }()
	res, err := store.Recall(ctx, memo.RecallRequest{Repo: in.Repo, IncludeStale: true, Limit: 500})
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
