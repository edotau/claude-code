package memo

import "context"

// CtxSchema is the wire and persistence schema version for context-store requests and results.
const CtxSchema = 1

// CtxScope selects the search or purge boundary when no explicit target paths are supplied.
type CtxScope string

// Supported context-store scopes.
const (
	CtxScopeWorktree CtxScope = "worktree"
	CtxScopeSession  CtxScope = "session"
	CtxScopeAll      CtxScope = "all"
)

// IsValid reports whether s names one of the three context-store scopes.
func (s CtxScope) IsValid() bool {
	switch s {
	case CtxScopeWorktree, CtxScopeSession, CtxScopeAll:
		return true
	}
	return false
}

// Effective returns s when valid, or CtxScopeWorktree as the safe workspace-isolated default.
func (s CtxScope) Effective() CtxScope {
	if s.IsValid() {
		return s
	}
	return CtxScopeWorktree
}

// CtxConfig holds byte caps, directory scan limits, and SQLite retention rules for the context store.
type CtxConfig struct {
	Schema             int      `json:"schema"`
	MaxPreviewBytes    int      `json:"max_preview_bytes"`
	MaxSnippetBytes    int      `json:"max_snippet_bytes"`
	MaxAutoIndexBytes  int64    `json:"max_auto_index_bytes"`
	MaxScanBytes       int64    `json:"max_scan_bytes"`
	DefaultScanDepth   int      `json:"default_scan_depth"`
	MaxSubdirScanDepth int      `json:"max_subdir_scan_depth"`
	MaxDatabaseMB      int      `json:"max_database_mb"`
	FileTTLDays        int      `json:"file_ttl_days"`
	OutputTTLDays      int      `json:"output_ttl_days"`
	SkipDotDirs        bool     `json:"skip_dot_dirs"`
	RespectGitignore   bool     `json:"respect_gitignore"`
	DefaultScope       CtxScope `json:"default_scope"`
	IgnoredDirs        []string `json:"ignored_dirs,omitempty"`
}

// WithDefaults fills unset fields with context-protecting defaults tuned for multi-agent sessions.
func (c CtxConfig) WithDefaults() CtxConfig {
	if c.Schema <= 0 {
		c.Schema = CtxSchema
	}
	if c.MaxPreviewBytes <= 0 {
		c.MaxPreviewBytes = 4096
	}
	if c.MaxSnippetBytes <= 0 {
		c.MaxSnippetBytes = 2048
	}
	if c.MaxAutoIndexBytes <= 0 {
		c.MaxAutoIndexBytes = 512 << 10
	}
	if c.MaxScanBytes <= 0 {
		c.MaxScanBytes = 4 << 20
	}
	if c.DefaultScanDepth <= 0 {
		c.DefaultScanDepth = 2
	}
	if c.MaxSubdirScanDepth <= 0 {
		c.MaxSubdirScanDepth = 5
	}
	if c.MaxDatabaseMB <= 0 {
		c.MaxDatabaseMB = 250
	}
	if c.FileTTLDays <= 0 {
		c.FileTTLDays = 30
	}
	if c.OutputTTLDays <= 0 {
		c.OutputTTLDays = 14
	}
	c.DefaultScope = c.DefaultScope.Effective()
	return c
}

// CtxChunk is one format-aware semantic unit (declaration, section, diff hunk, or grouped log event).
type CtxChunk struct {
	Ord       int    `json:"ord"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Context   string `json:"context"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
}

// CtxIndexRequest describes one file, URL, or tool/script output to index into the context store.
type CtxIndexRequest struct {
	Schema    int    `json:"schema"`
	SessionID string `json:"session_id,omitempty"`
	Worktree  string `json:"worktree,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Label     string `json:"label,omitempty"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	MtimeNS   int64  `json:"mtime_ns,omitempty"`
}

// CtxIndexResult reports the outcome of indexing one source into SQLite FTS5.
type CtxIndexResult struct {
	Schema     int    `json:"schema"`
	Path       string `json:"path"`
	Worktree   string `json:"worktree"`
	Label      string `json:"label"`
	BytesTotal int    `json:"bytes_total"`
	ChunkCount int    `json:"chunk_count"`
	Reindexed  bool   `json:"reindexed"`
}

// CtxSearchRequest queries pre-indexed outputs or Just-In-Time indexes files, directories, and URLs.
type CtxSearchRequest struct {
	Schema          int      `json:"schema"`
	Queries         []string `json:"queries"`
	Paths           []string `json:"paths,omitempty"`
	Depth           *int     `json:"depth,omitempty"`
	Scope           CtxScope `json:"scope,omitempty"`
	SessionID       string   `json:"session_id,omitempty"`
	Worktree        string   `json:"worktree,omitempty"`
	Agent           string   `json:"agent,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	Offset          int      `json:"offset,omitempty"`
	Reverse         bool     `json:"reverse,omitempty"`
	MaxSnippetBytes int      `json:"max_snippet_bytes,omitempty"`
}

// CtxHit is one Porter-BM25 + Trigram RRF fused chunk match with enclosing scope metadata.
type CtxHit struct {
	Path      string  `json:"path"`
	Ord       int     `json:"ord"`
	StartLine int     `json:"start_line"`
	EndLine   int     `json:"end_line"`
	Context   string  `json:"context"`
	Title     string  `json:"title"`
	RRFScore  float64 `json:"rrf_score"`
	Matches   int     `json:"matches"`
	Snippet   string  `json:"snippet"`
}

// CtxSearchResult returns ranked snippets plus JIT indexing telemetry.
type CtxSearchResult struct {
	Schema       int      `json:"schema"`
	Queries      []string `json:"queries"`
	Paths        []string `json:"paths,omitempty"`
	Scope        CtxScope `json:"scope"`
	Reverse      bool     `json:"reverse"`
	TotalMatches int      `json:"total_matches"`
	Returned     int      `json:"returned"`
	Offset       int      `json:"offset"`
	Limit        int      `json:"limit"`
	Hits         []CtxHit `json:"hits"`
	SkippedDirs  []string `json:"skipped_dirs,omitempty"`
	IndexedFiles int      `json:"indexed_files,omitempty"`
	IndexedBytes int64    `json:"indexed_bytes,omitempty"`
}

// CtxExecRequest executes a multi-language script, indexing full output and returning a bounded preview.
type CtxExecRequest struct {
	Schema         int      `json:"schema"`
	SessionID      string   `json:"session_id,omitempty"`
	Worktree       string   `json:"worktree,omitempty"`
	Agent          string   `json:"agent,omitempty"`
	Language       string   `json:"language,omitempty"`
	Code           string   `json:"code,omitempty"`
	File           string   `json:"file,omitempty"`
	Args           []string `json:"args,omitempty"`
	Intent         string   `json:"intent,omitempty"`
	TimeoutMS      int      `json:"timeout_ms,omitempty"`
	MaxOutputBytes int      `json:"max_output_bytes,omitempty"`
}

// CtxExecResult carries the bounded inline preview and the indexed source path for full-output queries.
type CtxExecResult struct {
	Schema        int    `json:"schema"`
	OK            bool   `json:"ok"`
	ExitCode      int    `json:"exit_code"`
	DurationMS    int64  `json:"duration_ms"`
	Language      string `json:"language"`
	Intent        string `json:"intent,omitempty"`
	Path          string `json:"path,omitempty"`
	RawBytes      int    `json:"raw_bytes"`
	ReturnedBytes int    `json:"returned_bytes"`
	Truncated     bool   `json:"truncated"`
	Output        string `json:"output"`
}

// CtxBatchRequest executes multiple shell commands, indexes combined output, and filters by optional queries.
type CtxBatchRequest struct {
	Schema         int      `json:"schema"`
	SessionID      string   `json:"session_id,omitempty"`
	Worktree       string   `json:"worktree,omitempty"`
	Agent          string   `json:"agent,omitempty"`
	Commands       []string `json:"commands"`
	Queries        []string `json:"queries,omitempty"`
	Serial         bool     `json:"serial,omitempty"`
	TimeoutMS      int      `json:"timeout_ms,omitempty"`
	MaxOutputBytes int      `json:"max_output_bytes,omitempty"`
	Limit          int      `json:"limit,omitempty"`
}

// CtxBatchResult summarizes batch command execution, byte savings, and filtered or previewed content.
type CtxBatchResult struct {
	Schema        int    `json:"schema"`
	CommandsRun   int    `json:"commands_run"`
	Failed        int    `json:"failed"`
	DurationMS    int64  `json:"duration_ms"`
	Path          string `json:"path"`
	RawBytes      int    `json:"raw_bytes"`
	ReturnedBytes int    `json:"returned_bytes"`
	Truncated     bool   `json:"truncated"`
	Content       string `json:"content"`
}

// CtxSource summarizes one indexed file, URL, or spilled command output in the context store.
type CtxSource struct {
	Path       string `json:"path"`
	Worktree   string `json:"worktree"`
	SessionID  string `json:"session_id"`
	Agent      string `json:"agent"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	BytesTotal int    `json:"bytes_total"`
	ChunkCount int    `json:"chunk_count"`
	CreatedAt  string `json:"created_at"`
}

// CtxEvent records one context-saving execution, batch, search, or PostToolUse spill operation.
type CtxEvent struct {
	Seq           int64  `json:"seq"`
	SessionID     string `json:"session_id"`
	Worktree      string `json:"worktree"`
	Agent         string `json:"agent"`
	Kind          string `json:"kind"`
	Tool          string `json:"tool,omitempty"`
	Key           string `json:"key,omitempty"`
	Path          string `json:"path,omitempty"`
	OK            bool   `json:"ok"`
	ExitCode      int    `json:"exit_code"`
	RawBytes      int    `json:"raw_bytes"`
	ReturnedBytes int    `json:"returned_bytes"`
	Body          string `json:"body,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// CtxStats reports cumulative raw vs returned bytes, token savings, and database metrics.
type CtxStats struct {
	Schema             int     `json:"schema"`
	SessionID          string  `json:"session_id"`
	Calls              int     `json:"calls"`
	TotalRawBytes      int64   `json:"total_raw_bytes"`
	TotalReturnedBytes int64   `json:"total_returned_bytes"`
	KeptOutBytes       int64   `json:"kept_out_bytes"`
	SavingsPercent     float64 `json:"savings_percent"`
	TokensKeptOut      int64   `json:"tokens_kept_out"`
	SourcesCount       int     `json:"sources_count"`
	ChunksCount        int     `json:"chunks_count"`
	DBSizeBytes        int64   `json:"db_size_bytes"`
	MaxPreviewBytes    int     `json:"max_preview_bytes"`
	MaxAutoIndexBytes  int64   `json:"max_auto_index_bytes"`
	MaxScanBytes       int64   `json:"max_scan_bytes"`
}

// CtxResume returns recent indexed sources and event pointers to recover state after compaction.
type CtxResume struct {
	Schema        int         `json:"schema"`
	SessionID     string      `json:"session_id"`
	Stats         CtxStats    `json:"stats"`
	RecentSources []CtxSource `json:"recent_sources"`
	RecentEvents  []CtxEvent  `json:"recent_events"`
	Event         *CtxEvent   `json:"event,omitempty"`
}

// CtxPurgeResult reports how many indexed sources and journal rows were removed for a scope.
type CtxPurgeResult struct {
	Schema         int      `json:"schema"`
	OK             bool     `json:"ok"`
	Scope          CtxScope `json:"scope"`
	SessionID      string   `json:"session_id,omitempty"`
	Worktree       string   `json:"worktree,omitempty"`
	SourcesRemoved int64    `json:"sources_removed"`
	EventsRemoved  int64    `json:"events_removed"`
}

// CtxHealth reports SQLite WAL, schema version, and FTS5 Porter + Trigram tokenizer readiness.
type CtxHealth struct {
	Schema        int    `json:"schema"`
	OK            bool   `json:"ok"`
	DBPath        string `json:"db_path"`
	DBSizeBytes   int64  `json:"db_size_bytes"`
	SchemaVersion int    `json:"schema_version"`
	WALMode       bool   `json:"wal_mode"`
	FTS5Porter    bool   `json:"fts5_porter"`
	FTS5Trigram   bool   `json:"fts5_trigram"`
	SourcesCount  int    `json:"sources_count"`
	ChunksCount   int    `json:"chunks_count"`
	Error         string `json:"error,omitempty"`
}

// ContextStore indexes, searches, executes, and measures off-context sources across harness agents.
type ContextStore interface {
	Index(ctx context.Context, req CtxIndexRequest) (CtxIndexResult, error)
	Search(ctx context.Context, req CtxSearchRequest) (CtxSearchResult, error)
	Execute(ctx context.Context, req CtxExecRequest) (CtxExecResult, error)
	Batch(ctx context.Context, req CtxBatchRequest) (CtxBatchResult, error)
	Stats(ctx context.Context, sessionID, worktree string) (CtxStats, error)
	Resume(ctx context.Context, sessionID, worktree string, seq int64, limit int) (CtxResume, error)
	Purge(ctx context.Context, scope CtxScope, sessionID, worktree string) (CtxPurgeResult, error)
}
