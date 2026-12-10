package statefile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Reducer feature identifiers controlled by ReducersConfig.
const (
	ReducerReviewOverlap = "review_overlap"
	ReducerSubagentDedup = "subagent_dedup"
	ReducerOutputCompact = "output_compact"
)

// AllReducerFeatures lists every toggleable turn-count and token-budget reducer.
var AllReducerFeatures = []string{
	ReducerReviewOverlap,
	ReducerSubagentDedup,
	ReducerOutputCompact,
}

const (
	reducersSchema        = 1
	reducersCheckInterval = 250 * time.Millisecond
)

// ReducersConfig controls optional turn-count and token-budget reducers; default is disabled.
type ReducersConfig struct {
	Schema          int      `json:"schema"`
	Enabled         bool     `json:"enabled"`
	Features        []string `json:"features,omitempty"`
	CompactMaxLines int      `json:"compact_max_lines,omitempty"`
	CompactMaxBytes int      `json:"compact_max_bytes,omitempty"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

// Has reports whether feature is active under c.
func (c ReducersConfig) Has(feature string) bool {
	if !c.Enabled {
		return false
	}
	if len(c.Features) == 0 {
		return slices.Contains(AllReducerFeatures, feature)
	}
	return slices.Contains(c.Features, feature)
}

// ReducersPath returns <stateDir>/harness/reducers.json.
func ReducersPath(stateDir string) string {
	if strings.TrimSpace(stateDir) == "" {
		return ""
	}
	return filepath.Join(stateDir, "harness", "reducers.json")
}

type reducersCacheEntry struct {
	nextCheck atomic.Int64
	mu        sync.Mutex
	path      string
	exists    bool
	modNS     int64
	size      int64
	cfg       ReducersConfig
}

var reducersCache reducersCacheEntry

// ReadReducers reads the machine-local reducer toggle with an in-process mtime cache; default is disabled.
func ReadReducers(stateDir string) ReducersConfig {
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_REDUCERS"))); env != "" {
		switch env {
		case "1", "on", "true", "yes":
			return ReducersConfig{Schema: reducersSchema, Enabled: true}
		case "0", "off", "false", "no":
			return ReducersConfig{Schema: reducersSchema, Enabled: false}
		}
	}
	path := ReducersPath(stateDir)
	if path == "" {
		return ReducersConfig{Schema: reducersSchema}
	}
	now := time.Now().UnixNano()
	if now < reducersCache.nextCheck.Load() {
		reducersCache.mu.Lock()
		same := reducersCache.path == path
		cfg := reducersCache.cfg
		reducersCache.mu.Unlock()
		if same {
			return cfg
		}
	}
	return reloadReducers(path, now)
}

func reloadReducers(path string, now int64) ReducersConfig {
	reducersCache.mu.Lock()
	defer reducersCache.mu.Unlock()
	if reducersCache.path == path && now < reducersCache.nextCheck.Load() {
		return reducersCache.cfg
	}
	reducersCache.nextCheck.Store(now + int64(reducersCheckInterval))
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		reducersCache.path, reducersCache.exists, reducersCache.modNS, reducersCache.size = path, false, 0, 0
		reducersCache.cfg = ReducersConfig{Schema: reducersSchema}
		return reducersCache.cfg
	}
	if err != nil {
		return ReducersConfig{Schema: reducersSchema}
	}
	mod, sz := info.ModTime().UnixNano(), info.Size()
	if reducersCache.path == path && reducersCache.exists && reducersCache.modNS == mod && reducersCache.size == sz {
		return reducersCache.cfg
	}
	cfg := ReducersConfig{Schema: reducersSchema}
	if raw, rerr := os.ReadFile(path); rerr == nil {
		_ = json.Unmarshal(raw, &cfg)
		if cfg.Schema == 0 {
			cfg.Schema = reducersSchema
		}
	}
	reducersCache.path, reducersCache.exists, reducersCache.modNS, reducersCache.size = path, true, mod, sz
	reducersCache.cfg = cfg
	return cfg
}

// WriteReducers validates and atomically persists cfg to <stateDir>/harness/reducers.json.
func WriteReducers(stateDir string, cfg ReducersConfig) error {
	path := ReducersPath(stateDir)
	if path == "" {
		return errors.New("statefile: stateDir is required for reducers config")
	}
	for _, f := range cfg.Features {
		if !slices.Contains(AllReducerFeatures, f) {
			return fmt.Errorf("statefile: unknown reducer feature %q (valid: %s)", f, strings.Join(AllReducerFeatures, ","))
		}
	}
	cfg.Schema = reducersSchema
	cfg.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.WriteAtomic(path, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	reducersCache.mu.Lock()
	reducersCache.nextCheck.Store(0)
	reducersCache.path = ""
	reducersCache.mu.Unlock()
	return nil
}
