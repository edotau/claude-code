package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// sessionIDPattern is Claude's session id shape; anything else never becomes a file name.
var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sessionRoutePath is where the launcher keeps one Claude session's route, keyed by Claude's own session id.
func sessionRoutePath(id string) string {
	return filepath.Join(paths.StateDir(), "launch", id+".json")
}

// recordSessionRoute stores the complete route a session launched on, so a resume returns to the same provider,
// profile and endpoint for the session's life. An incomplete route is refused. A complete record already there is
// kept, as the session's first route; an incomplete one is replaced.
func recordSessionRoute(id string, r route.Resolved) error {
	if !sessionIDPattern.MatchString(id) {
		return nil
	}
	if err := r.Complete(); err != nil {
		return err
	}
	if _, found, err := loadSessionRoute(id); found && err == nil {
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(sessionRoutePath(id), raw, 0o600)
}

// loadSessionRoute reads a session's stored route. found is false when the session has none: it predates records, or
// the id is not one. A stored route that is unreadable or incomplete is an error; rec then only names what it holds.
func loadSessionRoute(id string) (rec route.Resolved, found bool, err error) {
	if !sessionIDPattern.MatchString(id) {
		return route.Resolved{}, false, nil
	}
	raw, err := os.ReadFile(sessionRoutePath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return route.Resolved{}, false, nil
	}
	if err != nil {
		return route.Resolved{}, true, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return route.Resolved{}, true, fmt.Errorf("session %s: stored route: %w", id, err)
	}
	if err := rec.Complete(); err != nil {
		return rec, true, fmt.Errorf("session %s: stored %w", id, err)
	}
	return rec, true, nil
}

// launchSessionID names the session a launch runs: the caller's --session-id, the one it resumes, or a new id the
// launcher adds as --session-id so the route can be recorded under it. "" when the run keeps no session.
func launchSessionID(args []string) (string, []string) {
	if id := flagValue(args, "--session-id"); id != "" {
		return id, args
	}
	if id, _ := resumeSession(args); id != "" {
		return id, args
	}
	resuming := slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(a, "=")
		return name == "-r" || name == "--resume" || name == "-c" || name == "--continue"
	})
	if resuming || slices.Contains(args, "--no-session-persistence") { // a bare -r opens Claude's picker: no id yet
		return "", args
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", args
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // version 4, RFC 4122 variant
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	return id, append(append([]string{}, args...), "--session-id", id)
}

func flagValue(args []string, name string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
		if a == name && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			return args[i+1]
		}
	}
	return ""
}
