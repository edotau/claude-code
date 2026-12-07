package instruction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	return fsx.WriteAtomic(path, append(data, '\n'), 0o600)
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
