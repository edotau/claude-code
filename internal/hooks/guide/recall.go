// Package guide implements UserPromptSubmit and PreToolUse instruction recall on top of tools/instruction.
package guide

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// ModuleName identifies the instruction guidance hook module.
const ModuleName = "guide"

// DefaultMaxBytes is the default S2 byte budget for instruction guidance per hook turn.
const DefaultMaxBytes = 3000

const (
	blockOpen        = "<system-guidance>\n"
	blockClose       = "\n</system-guidance>"
	blockSeparator   = "\n\n---\n\n"
	maxCachedSeenIDs = 512
	seenCacheSchema  = 1
)

// Options configures the instruction guidance recall and path hook handler.
type Options struct {
	StateDir     string                // state root for DB and hook-sessions; defaults to paths.StateDir()
	ConfigDir    string                // config root for rules/manifest.json; defaults to paths.ConfigDir()
	DBPath       string                // explicit sqlite path; defaults to <StateDir>/instruction/guidance.db
	ManifestPath string                // explicit manifest path; defaults to <ConfigDir>/rules/manifest.json
	Manifest     *instruction.Manifest // optional preloaded manifest
	MaxBytes     int                   // byte budget per call; defaults to DefaultMaxBytes (3000)
}

type handler struct {
	stateDir     string
	configDir    string
	dbPath       string
	manifestPath string
	manifest     *instruction.Manifest
	maxBytes     int
	mu           sync.Mutex
	memorySeen   map[string][]instruction.SectionID
}

type sessionCache struct {
	Schema   int                     `json:"schema"`
	Session  string                  `json:"session"`
	Sections []instruction.SectionID `json:"sections"`
}

// New constructs the UserPromptSubmit and PreToolUse instruction guidance handler.
func New(opts Options) event.HookHandler {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		configDir = paths.ConfigDir()
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &handler{
		stateDir:     stateDir,
		configDir:    configDir,
		dbPath:       strings.TrimSpace(opts.DBPath),
		manifestPath: strings.TrimSpace(opts.ManifestPath),
		manifest:     opts.Manifest,
		maxBytes:     maxBytes,
		memorySeen:   make(map[string][]instruction.SectionID),
	}
}

func (h *handler) Name() string {
	return ModuleName
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.UserPromptSubmit, event.PreToolUse}
}

// Handle queries the read-only instruction index and returns matched sections with scores.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	req, ok := h.buildRequest(in)
	if !ok {
		return allow, nil
	}
	dbPath := h.resolveDBPath()
	if dbPath == "" {
		return allow, nil
	}
	idx, err := instruction.OpenReadOnly(ctx, dbPath, h.resolveManifest(in.CWD))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return allow, nil
		}
		return allow, err
	}
	defer func() { _ = idx.Close() }()

	req.Exclude = h.loadSeen(in.SessionID)
	res, err := idx.Select(ctx, req)
	if err != nil || len(res.Hits) == 0 {
		return allow, err
	}
	block, injected := formatBlockWithScores(res.Hits, h.maxBytes)
	if block == "" || len(injected) == 0 {
		return allow, nil
	}
	h.recordSeen(in.SessionID, injected)
	return event.HookDecision{
		Action:            event.ActionContext,
		AdditionalContext: block,
		Module:            ModuleName,
	}, nil
}

func (h *handler) buildRequest(in event.HookInput) (instruction.Request, bool) {
	req := instruction.Request{
		Workdir: strings.TrimSpace(in.CWD),
		Budget:  &instruction.Budget{Bytes: h.maxBytes},
	}
	switch in.Event {
	case event.UserPromptSubmit:
		req.For = instruction.ForPrompt
		req.Text = strings.TrimSpace(in.Prompt)
		req.Paths = extractToolPaths(in.ToolInput)
		req.Command = extractToolCommand(in.ToolName, in.ToolInput)
	case event.PreToolUse, "":
		req.Paths = extractToolPaths(in.ToolInput)
		req.Command = extractToolCommand(in.ToolName, in.ToolInput)
		req.Text = strings.TrimSpace(in.Prompt)
		req.For = classifyToolRequest(&req)
	default:
		return instruction.Request{}, false
	}
	if req.Text == "" && len(req.Paths) == 0 && req.Command == "" {
		return instruction.Request{}, false
	}
	return req, true
}

func classifyToolRequest(req *instruction.Request) instruction.SelectFor {
	if len(req.Paths) > 0 {
		return instruction.ForPath
	}
	if req.Command != "" {
		if req.Text == "" {
			req.Text = req.Command
		}
		return instruction.ForCommand
	}
	return instruction.ForPrompt
}

func extractToolPaths(input map[string]any) []string {
	if len(input) == 0 {
		return nil
	}
	var out []string
	for _, key := range []string{"file_path", "path", "notebook_path", "target_file"} {
		if val, ok := input[key].(string); ok && strings.TrimSpace(val) != "" {
			out = append(out, strings.TrimSpace(val))
		}
	}
	for _, key := range []string{"paths", "files"} {
		out = append(out, extractStringSlice(input[key])...)
	}
	out = append(out, extractEditPaths(input["edits"])...)
	slices.Sort(out)
	return slices.Compact(out)
}

func extractStringSlice(raw any) []string {
	switch items := raw.(type) {
	case []string:
		return cleanStrings(items)
	case []any:
		var out []string
		for _, item := range items {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func cleanStrings(items []string) []string {
	var out []string
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func extractEditPaths(raw any) []string {
	edits, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range edits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"file_path", "path"} {
			if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func extractToolCommand(toolName string, input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	if cmd, ok := input["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return strings.TrimSpace(cmd)
	}
	if strings.EqualFold(strings.TrimSpace(toolName), "bash") {
		if cmd, ok := input["cmd"].(string); ok {
			return strings.TrimSpace(cmd)
		}
	}
	return ""
}

func (h *handler) resolveDBPath() string {
	if h.dbPath != "" {
		return h.dbPath
	}
	if h.stateDir == "" {
		return ""
	}
	primary := filepath.Join(h.stateDir, "instruction", "guidance.db")
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	legacy := filepath.Join(h.stateDir, "harness", "instruction", "guidance.db")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return primary
}

func (h *handler) resolveManifest(cwd string) instruction.Manifest {
	if h.manifest != nil {
		return *h.manifest
	}
	for _, candidate := range h.manifestCandidates(cwd) {
		if m, err := instruction.LoadManifest(candidate); err == nil {
			return m
		}
	}
	return instruction.DefaultManifest()
}

func (h *handler) manifestCandidates(cwd string) []string {
	var out []string
	if h.manifestPath != "" {
		out = append(out, h.manifestPath)
	}
	if h.configDir != "" {
		out = append(out, filepath.Join(h.configDir, "rules", "manifest.json"))
	}
	if strings.TrimSpace(cwd) != "" {
		out = append(out, filepath.Join(strings.TrimSpace(cwd), "rules", "manifest.json"))
	}
	return out
}

// formatBlockWithScores renders matched sections with their match scores within maxBytes.
func formatBlockWithScores(hits []instruction.Hit, maxBytes int) (string, []instruction.SectionID) {
	remaining := maxBytes - len(blockOpen) - len(blockClose)
	if remaining <= 0 {
		return "", nil
	}
	var parts []string
	var ids []instruction.SectionID
	for _, hit := range hits {
		header := fmt.Sprintf("[%s § %s] (%s, score=%.2f)\n",
			hit.Section.Source, hit.Section.Title, hit.Reason, hit.Score)
		sepBytes := 0
		if len(parts) > 0 {
			sepBytes = len(blockSeparator)
		}
		room := remaining - sepBytes - len(header)
		if room <= 0 {
			continue
		}
		body := trimUTF8Prefix(hit.Section.Body, room)
		if body == "" {
			continue
		}
		parts = append(parts, header+body)
		ids = append(ids, hit.Section.ID)
		remaining -= sepBytes + len(header) + len(body)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return blockOpen + strings.Join(parts, blockSeparator) + blockClose, ids
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func (h *handler) loadSeen(sessionID string) []instruction.SectionID {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := strings.TrimSpace(sessionID)
	seen := append([]instruction.SectionID(nil), h.memorySeen[key]...)
	path := h.sessionCachePath(key)
	if path == "" {
		return seen
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return seen
	}
	return mergeSectionIDs(seen, parseSeenBytes(raw))
}

func (h *handler) recordSeen(sessionID string, added []instruction.SectionID) {
	if len(added) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := strings.TrimSpace(sessionID)
	existing := h.memorySeen[key]
	path := h.sessionCachePath(key)
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			existing = mergeSectionIDs(existing, parseSeenBytes(raw))
		}
	}
	merged := mergeSectionIDs(existing, added)
	if len(merged) > maxCachedSeenIDs {
		merged = merged[len(merged)-maxCachedSeenIDs:]
	}
	h.memorySeen[key] = merged
	if path == "" {
		return
	}
	data, err := json.Marshal(sessionCache{
		Schema:   seenCacheSchema,
		Session:  key,
		Sections: merged,
	})
	if err == nil {
		_ = fsx.WriteAtomic(path, append(data, '\n'), 0o600)
	}
}

func parseSeenBytes(raw []byte) []instruction.SectionID {
	var cache sessionCache
	if json.Unmarshal(raw, &cache) == nil && len(cache.Sections) > 0 {
		return cache.Sections
	}
	var out []instruction.SectionID
	for _, line := range strings.Split(string(raw), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "{") {
			out = append(out, instruction.SectionID(trimmed))
		}
	}
	return out
}

func mergeSectionIDs(a, b []instruction.SectionID) []instruction.SectionID {
	seen := make(map[instruction.SectionID]bool, len(a)+len(b))
	out := make([]instruction.SectionID, 0, len(a)+len(b))
	for _, id := range append(append([]instruction.SectionID(nil), a...), b...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func (h *handler) sessionCachePath(sessionID string) string {
	if sessionID == "" || h.stateDir == "" {
		return ""
	}
	return filepath.Join(h.stateDir, "hook-sessions", sanitizeSessionFile(sessionID))
}

func sanitizeSessionFile(sessionID string) string {
	var b strings.Builder
	clean := true
	for _, r := range sessionID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
			clean = false
		}
	}
	stem := strings.Trim(b.String(), "._")
	if stem == "" || !clean || len(stem) > 64 {
		sum := sha256.Sum256([]byte(sessionID))
		if len(stem) > 32 {
			stem = stem[:32]
		}
		if stem == "" {
			stem = "session"
		}
		stem = stem + "-" + hex.EncodeToString(sum[:6])
	}
	return stem + "-guide.json"
}
