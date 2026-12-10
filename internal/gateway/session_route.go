package gateway

import (
	"bytes"
	"context"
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

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// sessionIDPattern is Claude's session id shape; anything else never becomes a file name.
var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sessionRoutePath is where the launcher keeps one Claude session's route, keyed by Claude's own session id.
func sessionRoutePath(id string) string {
	return filepath.Join(paths.StateDir(), "launch", id+".json")
}

// recordSessionRoute stores the complete route a session launched on and the verified cells its proxy credential
// admits, so a resume returns to the same route and profiles for the session's life. An incomplete record is refused.
// A complete record already there is kept, as the session's first route; an incomplete one is replaced.
func recordSessionRoute(id string, r route.Resolved, cells []reach.CellID) error {
	if !sessionIDPattern.MatchString(id) {
		return nil
	}
	rec := reach.SessionRoute{Schema: reach.MatrixSchema, Route: r, Cells: cells}
	if err := rec.Complete(); err != nil {
		return err
	}
	if _, found, err := loadSessionRoute(id); found && err == nil {
		return nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(sessionRoutePath(id), raw, 0o600)
}

// loadSessionRoute reads a session's stored route and cells. found is false when the session has none: it predates
// records, or the id is not one. A stored record that is unreadable, old-shaped or incomplete is an error.
func loadSessionRoute(id string) (rec reach.SessionRoute, found bool, err error) {
	if !sessionIDPattern.MatchString(id) {
		return rec, false, nil
	}
	raw, err := os.ReadFile(sessionRoutePath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return rec, false, nil
	}
	if err != nil {
		return rec, true, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a bare route from before session cells has no "route" key
	if err := dec.Decode(&rec); err != nil {
		return reach.SessionRoute{}, true, fmt.Errorf("session %s: stored route is not a session route: %w", id, err)
	}
	if err := rec.Complete(); err != nil {
		return rec, true, fmt.Errorf("session %s: stored %w", id, err)
	}
	return rec, true, nil
}

// routeCell is the cell a route runs on by itself: its own login, the serving group and its plain model id.
func routeCell(r route.Resolved) reach.CellID {
	return reach.Cell{Provider: r.Provider, Profile: r.Profile, Group: reach.GroupServing, Model: r.Model}.ID()
}

// cellProfiles lists the profile of each cell id, in order.
func cellProfiles(cells []reach.CellID) []route.ProfileID {
	out := make([]route.ProfileID, len(cells))
	for i, c := range cells {
		login, _, _ := strings.Cut(string(c), "/")
		out[i] = route.LoginID(login).Profile()
	}
	return out
}

// verifiedCells reads the cells of provider whose discovery row is ok, from the reach database.
func verifiedCells(ctx context.Context, provider route.ProviderID) ([]reach.Cell, error) {
	db, err := reachdb.OpenReadOnly(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		return nil, fmt.Errorf("no verified profiles (%w); run claude-code gateway models --discover", err)
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return nil, err
	}
	var out []reach.Cell
	for _, c := range checks {
		if c.Cell.Provider == provider && c.Cell.Group == reach.GroupServing {
			out = append(out, c.Cell)
		}
	}
	return out, nil
}

// sessionCells names the cells a launch's proxy credential admits. A proxied Databricks launch with no named profile
// admits exactly the profiles verified for the model; a named profile keeps that one; a resume admits its stored
// cells that are still verified. Any other route runs on its own cell.
func sessionCells(ctx context.Context, r route.Resolved, lf launchFlags) ([]reach.CellID, error) {
	own := []reach.CellID{routeCell(r)}
	if !r.ViaProxy || r.Provider != route.ProviderDatabricks || isSystemAIModel(r) {
		return own, nil
	}
	stored := lf.resumedCells
	if len(stored) == 1 {
		return stored, nil
	}
	if len(stored) == 0 && lf.profile != "" {
		return own, nil
	}
	verified, err := verifiedCells(ctx, r.Provider)
	if err != nil {
		return nil, err
	}
	var out []reach.CellID
	for _, c := range verified {
		if id := c.ID(); c.Model == r.Model && (len(stored) == 0 || slices.Contains(stored, id)) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no profile is verified for %s on databricks; run claude-code gateway models --discover",
			r.Model)
	}
	return out, nil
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

// admitClaimed keeps only the hops on a profile the session's credential admits, so a request of a multi-profile
// session never leaves its set, for a sibling, a failover or a widened route alike.
func admitClaimed(plan route.RoutePlan, profiles []route.ProfileID, multiProfile bool) (route.RoutePlan, error) {
	if !multiProfile {
		return plan, nil
	}
	var kept []route.Hop
	for _, h := range plan.Hops {
		if slices.Contains(profiles, h.Route.Profile) {
			h.N = len(kept) + 1
			kept = append(kept, h)
		}
	}
	if len(kept) == 0 {
		return plan, errors.New("no hop on a profile this session's credential admits")
	}
	kept[0].Role = route.HopLead
	plan.Hops = kept
	return plan, nil
}
