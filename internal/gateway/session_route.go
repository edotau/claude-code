package gateway

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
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

// recordSessionRoute stores the route a session launched on, as the shared route.Overlay, so a resume returns to the
// same provider and profile for the session's life; an existing record is kept, as the session's first route.
func recordSessionRoute(id string, r route.Resolved) error {
	if !sessionIDPattern.MatchString(id) || r.Provider == "" {
		return nil
	}
	path := sessionRoutePath(id)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	raw, err := json.Marshal(route.Overlay{Agent: r.Agent, Provider: r.Provider, Profile: r.Profile, Model: r.Model, Direct: r.Direct})
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, raw, 0o600)
}

// loadSessionRoute reads a session's launch route; false when the session predates records or the id is not one.
func loadSessionRoute(id string) (route.Overlay, bool) {
	if !sessionIDPattern.MatchString(id) {
		return route.Overlay{}, false
	}
	raw, err := os.ReadFile(sessionRoutePath(id))
	if err != nil {
		return route.Overlay{}, false
	}
	var o route.Overlay
	if json.Unmarshal(raw, &o) != nil || o.Provider == "" {
		return route.Overlay{}, false
	}
	return o, true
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
