package usageimport

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// SessionLink maps a vendor transcript session id to the dispatch and try that launched it.
type SessionLink struct {
	Session  string         `json:"session"`
	Dispatch ids.DispatchID `json:"dispatch"`
	Try      int            `json:"try,omitempty"`
}

// SessionIndex looks up dispatch attribution by vendor session id.
type SessionIndex map[string]SessionLink

// DefaultSessionIndexPath returns the dispatch session index path under the harness state directory.
func DefaultSessionIndexPath() string {
	return filepath.Join(paths.StateDir(), "dispatch", "sessions.jsonl")
}

// LoadSessionIndex reads path (or DefaultSessionIndexPath when empty); a missing file yields an empty index.
func LoadSessionIndex(path string) SessionIndex {
	if strings.TrimSpace(path) == "" {
		path = DefaultSessionIndexPath()
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return nil
	}
	defer func() { _ = f.Close() }()
	idx := make(SessionIndex)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var link SessionLink
		if err := json.Unmarshal(sc.Bytes(), &link); err != nil {
			continue
		}
		if link.Session != "" && link.Dispatch != "" {
			idx[link.Session] = link
		}
	}
	return idx
}

// Apply stamps Dispatch and Try onto row when its SessionID is indexed and Dispatch is not already set.
func (idx SessionIndex) Apply(row *meter.UsageRow) {
	if len(idx) == 0 || row == nil || row.Dispatch != "" || row.SessionID == "" {
		return
	}
	link, ok := idx[row.SessionID]
	if !ok {
		return
	}
	row.Dispatch = link.Dispatch
	if row.Try == 0 {
		row.Try = link.Try
	}
}
