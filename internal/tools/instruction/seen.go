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
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// The seen store is one file per session: the sections already offered, by a hook or by the host loading the file.
const (
	seenSchema = 1
	seenMax    = 512 // newest ids kept; an older one may be offered again in a very long session
	seenDir    = "hook-sessions"
)

type seenFile struct {
	Schema   int         `json:"schema"`
	Session  string      `json:"session"`
	Sections []SectionID `json:"sections"`
}

// SeenPath is the session's seen file under the state directory, or "" when either is unknown.
func SeenPath(stateDir, session string) string {
	if session = strings.TrimSpace(session); session == "" || stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, seenDir, seenName(session))
}

// LoadSeen returns the sections already offered in the session; a missing or unreadable file reads as none.
func LoadSeen(stateDir, session string) []SectionID {
	raw, err := os.ReadFile(SeenPath(stateDir, session))
	if err != nil {
		return nil
	}
	var file seenFile
	if json.Unmarshal(raw, &file) != nil {
		return nil
	}
	return file.Sections
}

// RecordSeen adds ids to the session's seen file, keeping the newest seenMax; a session with no id records nothing.
func RecordSeen(stateDir, session string, added []SectionID) error {
	path := SeenPath(stateDir, session)
	if path == "" || len(added) == 0 {
		return nil
	}
	merged := LoadSeen(stateDir, session)
	for _, id := range added {
		if id != "" && !slices.Contains(merged, id) {
			merged = append(merged, id)
		}
	}
	if len(merged) > seenMax {
		merged = merged[len(merged)-seenMax:]
	}
	data, err := json.Marshal(seenFile{Schema: seenSchema, Session: strings.TrimSpace(session), Sections: merged})
	if err != nil {
		return err
	}
	// Session-local and rebuilt by offering again, so no fsync: on darwin F_FULLFSYNC costs milliseconds per tool call.
	return fsx.WriteAtomicNoSync(path, append(data, '\n'), 0o600)
}

// ClearSeen forgets what the session was offered: after a compaction the model no longer has any of it.
func ClearSeen(stateDir, session string) error {
	path := SeenPath(stateDir, session)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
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
	file = strings.TrimSpace(file)
	if file == "" || idx.root == "" || !filepath.IsAbs(file) {
		return "", false
	}
	for _, pair := range [][2]string{{idx.root, file}, {realPath(idx.root), realPath(file)}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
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
