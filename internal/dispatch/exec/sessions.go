package exec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
)

// SessionIndexName is the append-only session-to-dispatch index written beside dispatch records.
const SessionIndexName = "sessions.jsonl"

// SessionLink maps one vendor transcript session id back to the dispatch and try that ran it.
type SessionLink struct {
	Session  string         `json:"session"`
	Dispatch ids.DispatchID `json:"dispatch"`
	Try      int            `json:"try,omitempty"`
}

// recordSession appends session -> dispatch to sessions.jsonl so transcript usage imports join onto the dispatch row.
func (r *dispatchRun) recordSession(sessionID string, try int) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || r.rec.ID == "" {
		return
	}
	line, err := json.Marshal(SessionLink{Session: sid, Dispatch: r.rec.ID, Try: try})
	if err != nil {
		r.collect(fmt.Errorf("exec: encode session link: %w", err))
		return
	}
	path := filepath.Join(r.sup.dir, SessionIndexName)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		r.collect(fmt.Errorf("exec: open session index: %w", err))
		return
	}
	_, writeErr := f.Write(append(line, '\n'))
	closeErr := f.Close()
	if writeErr != nil {
		r.collect(fmt.Errorf("exec: write session index: %w", writeErr))
	}
	if closeErr != nil {
		r.collect(fmt.Errorf("exec: close session index: %w", closeErr))
	}
}
