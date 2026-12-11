package instruction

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
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// The seen store is one file per context window (a session, or one subagent in it): what it was already offered.
const (
	seenSchema = 1
	seenMax    = 512 // newest ids kept; an older one may be offered again in a very long session
	seenDir    = "hook-sessions"
)

type seenFile struct {
	Schema   int         `json:"schema"`
	Session  string      `json:"session"`
	Sections []SectionID `json:"sections"`          // offered by a hook
	Loaded   []SectionID `json:"loaded,omitempty"`  // in files the host loaded itself
	Prompts  int         `json:"prompts,omitempty"` // prompts of this window that were given a recall block
	Paths    []string    `json:"paths,omitempty"`   // repo-relative paths already settled by PreToolUse
	Advice   []string    `json:"advice,omitempty"`  // once-per-window hook advice keys already offered
}

// SeenPath is the session's seen file under the state directory, or "" when either is unknown.
func SeenPath(stateDir, session string) string {
	if session = strings.TrimSpace(session); session == "" || stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, seenDir, seenName(session))
}

var seenCache = fsx.NewStampCache[seenFile](128, cloneSeenFile)

func cloneSeenFile(f seenFile) seenFile {
	return seenFile{
		Schema:   f.Schema,
		Session:  f.Session,
		Sections: slices.Clone(f.Sections),
		Loaded:   slices.Clone(f.Loaded),
		Prompts:  f.Prompts,
		Paths:    slices.Clone(f.Paths),
		Advice:   slices.Clone(f.Advice),
	}
}

// SessionKey keys the seen store; a sessionless agent has no id, so its parent process and directory stand in.
func SessionKey(sessionID, cwd string) string {
	if id := strings.TrimSpace(sessionID); id != "" {
		return id
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(cwd)))
	return "ppid-" + strconv.Itoa(os.Getppid()) + "-" + hex.EncodeToString(sum[:4])
}

// WindowKey names one context window: the session, and the subagent in it when the call is a subagent's.
func WindowKey(sessionID, agentID, cwd string) string {
	base := SessionKey(sessionID, cwd)
	if agent := strings.TrimSpace(agentID); agent != "" {
		return base + "-agent-" + agent
	}
	return base
}

// readSeen reads a window's file; a missing or unreadable one reads as empty.
func readSeen(stateDir, window string) seenFile {
	path := SeenPath(stateDir, window)
	if path == "" {
		return seenFile{}
	}
	info, err := os.Stat(path)
	if err != nil {
		seenCache.Delete(path)
		return seenFile{}
	}
	modNS, size := info.ModTime().UnixNano(), info.Size()
	if cached, ok := seenCache.Get(path, modNS, size); ok {
		return cached
	}
	var file seenFile
	if raw, err := os.ReadFile(path); err != nil || json.Unmarshal(raw, &file) != nil {
		seenCache.Delete(path)
		return seenFile{}
	}
	seenCache.Put(path, modNS, size, file)
	return file
}

func writeSeen(stateDir, window string, file seenFile) error {
	file.Schema, file.Session = seenSchema, strings.TrimSpace(window)
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	path := SeenPath(stateDir, window)
	// Session-local and rebuilt by offering again, so no fsync: on darwin F_FULLFSYNC costs milliseconds per tool call.
	info, err := fsx.WriteAtomicNoSyncStat(path, append(data, '\n'), 0o600)
	if err != nil {
		seenCache.Delete(path)
		return err
	}
	if info != nil {
		seenCache.Put(path, info.ModTime().UnixNano(), info.Size(), file)
	} else {
		seenCache.Delete(path)
	}
	return nil
}

// merged appends the new ids and keeps the newest seenMax.
func merged(have, added []SectionID) []SectionID {
	for _, id := range added {
		if id != "" && !slices.Contains(have, id) {
			have = append(have, id)
		}
	}
	return have[max(len(have)-seenMax, 0):]
}

// mergedStrings appends new non-empty paths and keeps the newest seenMax.
func mergedStrings(have, added []string) []string {
	for _, s := range added {
		if s != "" && !slices.Contains(have, s) {
			have = append(have, s)
		}
	}
	return have[max(len(have)-seenMax, 0):]
}

// LoadSeen returns what the window already has: sections a hook offered and sections of files the host loaded.
func LoadSeen(stateDir, window string) []SectionID {
	file := readSeen(stateDir, window)
	return append(slices.Clone(file.Sections), file.Loaded...)
}

// SeenPaths returns repo-relative paths already settled by PreToolUse in this window.
func SeenPaths(stateDir, window string) []string {
	return slices.Clone(readSeen(stateDir, window).Paths)
}

// LoadedIn returns only the sections of files the host loaded: a subagent of the session was given those files too.
func LoadedIn(stateDir, window string) []SectionID {
	return slices.Clone(readSeen(stateDir, window).Loaded)
}

// RecordSeen adds ids a hook offered to the window's file; a window with no key records nothing.
func RecordSeen(stateDir, window string, added []SectionID) error {
	return RecordSeenScope(stateDir, window, added, nil)
}

func withSeenLock(path string, fn func() error) error {
	lockPath := path + ".lock"
	err := fsx.WithFileLock(lockPath, fn)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(lockPath), 0o755); mkErr != nil {
			return mkErr
		}
		err = fsx.WithFileLock(lockPath, fn)
	}
	return err
}

// RecordSeenScope records offered/capped sections and settled PreToolUse paths in one atomic write.
func RecordSeenScope(stateDir, window string, sections []SectionID, paths []string) error {
	path := SeenPath(stateDir, window)
	if path == "" || (len(sections) == 0 && len(paths) == 0) {
		return nil
	}
	return withSeenLock(path, func() error {
		file := readSeen(stateDir, window)
		file.Sections = merged(file.Sections, sections)
		file.Paths = mergedStrings(file.Paths, paths)
		return writeSeen(stateDir, window, file)
	})
}

// RecordLoaded adds the sections of a file the host loaded, kept apart so a subagent's window can skip them as well.
func RecordLoaded(stateDir, window string, added []SectionID) error {
	path := SeenPath(stateDir, window)
	if path == "" || len(added) == 0 {
		return nil
	}
	return withSeenLock(path, func() error {
		file := readSeen(stateDir, window)
		file.Loaded = merged(file.Loaded, added)
		return writeSeen(stateDir, window, file)
	})
}

// NotePrompt counts a prompt that was given a recall block; one that was offered nothing does not start the task.
func NotePrompt(stateDir, window string) error {
	path := SeenPath(stateDir, window)
	if path == "" {
		return nil
	}
	return withSeenLock(path, func() error {
		file := readSeen(stateDir, window)
		file.Prompts++
		return writeSeen(stateDir, window, file)
	})
}

// ClaimAdvice records key once per context window and returns true only on the first offer before compaction.
func ClaimAdvice(stateDir, window, key string) bool {
	if key == "" {
		return false
	}
	path := SeenPath(stateDir, window)
	if path == "" {
		return true
	}
	if slices.Contains(readSeen(stateDir, window).Advice, key) {
		return false
	}
	claimed := true
	if err := withSeenLock(path, func() error {
		file := readSeen(stateDir, window)
		if slices.Contains(file.Advice, key) {
			claimed = false
			return nil
		}
		file.Advice = mergedStrings(file.Advice, []string{key})
		return writeSeen(stateDir, window, file)
	}); err != nil {
		return true
	}
	return claimed
}

// ClearSeen forgets what the session was offered: after a compaction the model no longer has any of it.
func ClearSeen(stateDir, session string) error {
	path := SeenPath(stateDir, session)
	if path == "" {
		return nil
	}
	return withSeenLock(path, func() error {
		seenCache.Delete(path)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

// seenName keeps the file name the guide module has always used, so a running session keeps its store.
func seenName(session string) string {
	var b strings.Builder
	clean := true
	for _, r := range session {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
		clean = false
	}
	stem := strings.Trim(b.String(), "._")
	if stem == "" || !clean || len(stem) > 64 {
		sum := sha256.Sum256([]byte(session))
		if len(stem) > 32 {
			stem = stem[:32]
		}
		if stem == "" {
			stem = "session"
		}
		stem += "-" + hex.EncodeToString(sum[:6])
	}
	return stem + "-guide.json"
}

// SourceOf maps a file the host loaded to the index's source path, relative to the root the index was built from.
func (idx *Index) SourceOf(file string) (string, bool) {
	return relInRoot(idx.root, file)
}

// SourceOfIn also resolves files loaded from a linked worktree checkout whose repo root matches indexed sources.
func (idx *Index) SourceOfIn(file, workdir string) (string, bool) {
	if src, ok := idx.SourceOf(file); ok {
		return src, true
	}
	workdir = strings.TrimSpace(workdir)
	if workdir == "" {
		return "", false
	}
	rel, ok := relInRoot(paths.RepoRootOrDir(workdir), file)
	if !ok || !idx.hasSource(rel) {
		return "", false
	}
	return rel, true
}

func relInRoot(root, file string) (string, bool) {
	file = strings.TrimSpace(file)
	if file == "" || root == "" || !filepath.IsAbs(file) {
		return "", false
	}
	for _, pair := range [][2]string{{root, file}, {realPath(root), realPath(file)}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

func (idx *Index) hasSource(source string) bool {
	var found int
	return idx.db.QueryRow(`SELECT 1 FROM instruction_files WHERE source=? LIMIT 1`, source).Scan(&found) == nil
}

// realPath resolves symlinks so a host path through a link still matches the root; it falls back to the input.
func realPath(name string) string {
	if resolved, err := filepath.EvalSymlinks(name); err == nil {
		return resolved
	}
	return name
}

// SourceSections lists the ids of every indexed section of one source file; an unknown source has none.
func (idx *Index) SourceSections(ctx context.Context, source string) ([]SectionID, error) {
	rows, err := idx.db.QueryContext(ctx, `SELECT id FROM instruction_sections WHERE source=? ORDER BY num`, source)
	if err != nil {
		return nil, err
	}
	var ids []SectionID
	for rows.Next() {
		var id SectionID
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("instruction: source sections: %w", err), rows.Close())
	}
	return ids, rows.Close()
}
