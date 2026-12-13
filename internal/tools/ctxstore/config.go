// Package ctxstore provides local external-content FTS5 indexing, Porter+Trigram RRF search, and bounded execution.
package ctxstore

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ExternalWorktree tags indexed files that resolve outside the active repository or worktree root.
const ExternalWorktree = "__external__"

var defaultIgnoredDirs = []string{
	".git", ".hg", ".svn", ".idea", ".vscode", ".next", ".nuxt", ".svelte-kit", ".turbo", ".cache",
	"node_modules", "vendor", "dist", "build", "out", "target", "coverage", "__pycache__", ".venv", "venv",
}

var binaryExts = map[string]bool{
	".pdf": true, ".docx": true, ".doc": true, ".xlsx": true, ".xls": true, ".pptx": true, ".ppt": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true, ".ico": true,
	".tiff": true, ".tif": true, ".psd": true, ".mp3": true, ".wav": true, ".ogg": true, ".m4a": true,
	".flac": true, ".aac": true, ".mp4": true, ".webm": true, ".mkv": true, ".avi": true, ".mov": true,
	".zip": true, ".tar": true, ".gz": true, ".zst": true, ".7z": true, ".rar": true, ".exe": true,
	".dll": true, ".so": true, ".dylib": true, ".bin": true, ".wasm": true, ".db": true, ".sqlite": true,
	".blend": true, ".fbx": true, ".gltf": true, ".glb": true, ".pyc": true, ".class": true, ".o": true, ".a": true,
}

var knownTextExts = map[string]bool{
	".md": true, ".markdown": true, ".mdx": true, ".rst": true, ".adoc": true, ".txt": true, ".log": true,
	".go": true, ".py": true, ".pyw": true, ".js": true, ".mjs": true, ".cjs": true, ".jsx": true,
	".ts": true, ".tsx": true, ".mts": true, ".cts": true, ".rs": true, ".c": true, ".h": true,
	".cpp": true, ".hpp": true, ".cc": true, ".cs": true, ".java": true, ".kt": true, ".scala": true,
	".swift": true, ".rb": true, ".php": true, ".sh": true, ".bash": true, ".zsh": true, ".ps1": true,
	".sql": true, ".html": true, ".htm": true, ".xml": true, ".svg": true, ".css": true, ".scss": true,
	".json": true, ".jsonc": true, ".jsonl": true, ".yaml": true, ".yml": true, ".toml": true, ".ini": true,
	".conf": true, ".cfg": true, ".diff": true, ".patch": true, ".csv": true, ".tsv": true, ".graphql": true,
}

// DefaultDBPath returns <stateDir>/ctxstore/context.db, honoring CONTEXT_MODE_DB_PATH when set.
func DefaultDBPath(stateDir string) string {
	if env := strings.TrimSpace(os.Getenv("CONTEXT_MODE_DB_PATH")); env != "" {
		return env
	}
	if strings.TrimSpace(stateDir) == "" {
		stateDir = paths.StateDir()
	}
	return filepath.Join(stateDir, "ctxstore", "context.db")
}

// LoadConfig merges built-in defaults, optional global/project JSON files, and CONTEXT_MODE_* env overrides.
func LoadConfig(stateDir, workdir string) memo.CtxConfig {
	cfg := memo.CtxConfig{
		SkipDotDirs:      true,
		RespectGitignore: true,
		IgnoredDirs:      append([]string(nil), defaultIgnoredDirs...),
	}.WithDefaults()
	if strings.TrimSpace(stateDir) == "" {
		stateDir = paths.StateDir()
	}
	overlayConfigFile(&cfg, filepath.Join(stateDir, "ctxstore", "config.json"))
	if strings.TrimSpace(workdir) != "" {
		root := paths.RepoRootOrDir(workdir)
		overlayConfigFile(&cfg, filepath.Join(root, ".agents", "context-mode.json"))
	}
	overlayConfigEnv(&cfg)
	return cfg.WithDefaults()
}

type fileConfigOverlay struct {
	MaxPreviewBytes    *int     `json:"maxOutputPreviewBytes"`
	MaxPreviewAlt      *int     `json:"max_preview_bytes"`
	MaxAutoIndexBytes  *int64   `json:"maxAutoIndexBytes"`
	MaxAutoIndexAlt    *int64   `json:"max_auto_index_bytes"`
	MaxScanBytes       *int64   `json:"maxScanBytes"`
	MaxScanAlt         *int64   `json:"max_scan_bytes"`
	DefaultScanDepth   *int     `json:"defaultScanDepth"`
	MaxSubdirScanDepth *int     `json:"maxSubdirScanDepth"`
	MaxDatabaseMB      *int     `json:"maxDatabaseSizeMB"`
	FileTTLDays        *int     `json:"maxIndexedFileAgeDays"`
	OutputTTLDays      *int     `json:"maxCommandOutputAgeDays"`
	SkipDotDirs        *bool    `json:"skipDotDirectories"`
	RespectGitignore   *bool    `json:"respectGitignore"`
	DefaultScope       string   `json:"defaultSearchScope"`
	IgnoredDirs        []string `json:"ignoredDirs"`
}

func overlayConfigFile(cfg *memo.CtxConfig, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var ov fileConfigOverlay
	if json.Unmarshal(raw, &ov) != nil {
		return
	}
	applyIntPtr(&cfg.MaxPreviewBytes, ov.MaxPreviewBytes, ov.MaxPreviewAlt)
	applyInt64Ptr(&cfg.MaxAutoIndexBytes, ov.MaxAutoIndexBytes, ov.MaxAutoIndexAlt)
	applyInt64Ptr(&cfg.MaxScanBytes, ov.MaxScanBytes, ov.MaxScanAlt)
	applyIntPtr(&cfg.DefaultScanDepth, ov.DefaultScanDepth, nil)
	applyIntPtr(&cfg.MaxSubdirScanDepth, ov.MaxSubdirScanDepth, nil)
	applyIntPtr(&cfg.MaxDatabaseMB, ov.MaxDatabaseMB, nil)
	applyIntPtr(&cfg.FileTTLDays, ov.FileTTLDays, nil)
	applyIntPtr(&cfg.OutputTTLDays, ov.OutputTTLDays, nil)
	if ov.SkipDotDirs != nil {
		cfg.SkipDotDirs = *ov.SkipDotDirs
	}
	if ov.RespectGitignore != nil {
		cfg.RespectGitignore = *ov.RespectGitignore
	}
	if s := memo.CtxScope(strings.TrimSpace(ov.DefaultScope)); s.IsValid() {
		cfg.DefaultScope = s
	}
	if len(ov.IgnoredDirs) > 0 {
		cfg.IgnoredDirs = append([]string(nil), ov.IgnoredDirs...)
	}
}

func applyIntPtr(dst *int, a, b *int) {
	if a != nil && *a > 0 {
		*dst = *a
	} else if b != nil && *b > 0 {
		*dst = *b
	}
}

func applyInt64Ptr(dst *int64, a, b *int64) {
	if a != nil && *a > 0 {
		*dst = *a
	} else if b != nil && *b > 0 {
		*dst = *b
	}
}

func overlayConfigEnv(cfg *memo.CtxConfig) {
	if n, ok := envPosInt("CONTEXT_MODE_MAX_OUTPUT_BYTES"); ok {
		cfg.MaxPreviewBytes = n
	}
	if n, ok := envPosInt64("CONTEXT_MODE_MAX_AUTO_INDEX_BYTES"); ok {
		cfg.MaxAutoIndexBytes = n
	}
	if n, ok := envPosInt64("CONTEXT_MODE_MAX_SCAN_BYTES"); ok {
		cfg.MaxScanBytes = n
	}
	if n, ok := envPosInt("CONTEXT_MODE_DEFAULT_SCAN_DEPTH"); ok {
		cfg.DefaultScanDepth = n
	}
	if n, ok := envPosInt("CONTEXT_MODE_MAX_SUBDIR_SCAN_DEPTH"); ok {
		cfg.MaxSubdirScanDepth = n
	}
	if n, ok := envPosInt("CONTEXT_MODE_MAX_DATABASE_SIZE_MB"); ok {
		cfg.MaxDatabaseMB = n
	}
	if b, ok := envBool("CONTEXT_MODE_SKIP_DOT_DIRECTORIES"); ok {
		cfg.SkipDotDirs = b
	}
	if b, ok := envBool("CONTEXT_MODE_RESPECT_GITIGNORE"); ok {
		cfg.RespectGitignore = b
	}
	if s := memo.CtxScope(strings.TrimSpace(os.Getenv("CONTEXT_MODE_DEFAULT_SEARCH_SCOPE"))); s.IsValid() {
		cfg.DefaultScope = s
	}
}

func envPosInt(key string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	return n, err == nil && n > 0
}

func envPosInt64(key string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(key)), 10, 64)
	return n, err == nil && n > 0
}

func envBool(key string) (bool, bool) {
	b, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return b, err == nil
}

// NormalizeWorktree canonicalizes a directory path to forward slashes without trailing slashes.
func NormalizeWorktree(workdir string) string {
	raw := strings.TrimSpace(workdir)
	if raw == "" {
		raw, _ = os.Getwd()
	}
	if raw == ExternalWorktree {
		return ExternalWorktree
	}
	abs, err := filepath.Abs(raw)
	if err == nil {
		raw = abs
	}
	norm := filepath.ToSlash(filepath.Clean(raw))
	if len(norm) > 1 {
		norm = strings.TrimRight(norm, "/")
	}
	return norm
}

// ResolveSourcePath returns a worktree-relative slash path when target sits under worktree, else normalized absolute.
func ResolveSourcePath(target, worktree string) (rel string, outside bool) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", false
	}
	wt := NormalizeWorktree(worktree)
	abs := t
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(filepath.FromSlash(wt), abs)
	}
	abs = filepath.Clean(abs)
	r, err := filepath.Rel(filepath.FromSlash(wt), abs)
	if err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r) {
		if r == "." {
			return "", false
		}
		return filepath.ToSlash(r), false
	}
	return filepath.ToSlash(abs), true
}

// FallbackSessionID derives a deterministic session token when a caller provides no session identifier.
func FallbackSessionID(worktree string) string {
	if sid := ResolveEnvSessionID(); sid != "" {
		return sid
	}
	return "unscoped:" + fsx.SHA256Bytes([]byte(NormalizeWorktree(worktree)))[:12]
}

// ResolveEnvSessionID inspects standard harness and host session environment variables.
func ResolveEnvSessionID() string {
	for _, key := range []string{
		"CLAUDE_CODE_DISPATCH_ID",
		"CLAUDE_SESSION_ID",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID",
		"ANTIGRAVITY_PARENT_CONVERSATION_ID",
		"ANTIGRAVITY_CONVERSATION_ID",
		"CONVERSATION_ID",
	} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// IsBinaryFile reports whether absPath has a binary extension or leading NUL/magic bytes (honoring UTF BOMs).
func IsBinaryFile(absPath string) bool {
	ext := strings.ToLower(filepath.Ext(absPath))
	if knownTextExts[ext] {
		return false
	}
	if binaryExts[ext] {
		return true
	}
	f, err := os.Open(absPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var buf [512]byte
	n, _ := f.Read(buf[:])
	return isBinarySample(buf[:n])
}

func isBinarySample(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	if len(sample) >= 2 && ((sample[0] == 0xff && sample[1] == 0xfe) || (sample[0] == 0xfe && sample[1] == 0xff)) {
		return false
	}
	if len(sample) >= 3 && sample[0] == 0xef && sample[1] == 0xbb && sample[2] == 0xbf {
		return false
	}
	if bytes.HasPrefix(sample, []byte("%PDF")) {
		return true
	}
	return bytes.IndexByte(sample, 0) >= 0
}
