package reachdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// sessionIDPattern is Claude's session id shape; anything else never becomes a file name.
var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SessionRoutePath is where the launcher keeps one Claude session's route, keyed by its session id.
func SessionRoutePath(stateDir, id string) string {
	return filepath.Join(stateDir, "launch", id+".json")
}

// RecordSessionRoute replaces a session's stored route and admitted cells; an incomplete record is refused.
func RecordSessionRoute(stateDir, id string, r route.Resolved, cells []reach.CellID) error {
	if !sessionIDPattern.MatchString(id) {
		return nil
	}
	rec := reach.SessionRoute{Schema: reach.MatrixSchema, Route: r, Cells: cells}
	if err := rec.Complete(); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(SessionRoutePath(stateDir, id), raw, 0o600)
}

// LoadSessionRoute reads a session's stored route; found is false when none exists, a bad record is an error.
func LoadSessionRoute(stateDir, id string) (rec reach.SessionRoute, found bool, err error) {
	if !sessionIDPattern.MatchString(id) {
		return rec, false, nil
	}
	raw, err := os.ReadFile(SessionRoutePath(stateDir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return rec, false, nil
	}
	if err != nil {
		return rec, true, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return reach.SessionRoute{}, true, fmt.Errorf("session %s: stored route is not a session route: %w", id, err)
	}
	if err := rec.Complete(); err != nil {
		return rec, true, fmt.Errorf("session %s: stored %w", id, err)
	}
	return rec, true, nil
}
