package wthook

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/dev/codegraph"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// Direct-or-lane limits (owner, 2026-12-03; plan 2026-12-03-direct-or-lane).
const (
	routeMaxFiles = 5                   // Scope tier LOW
	routeActive   = 15 * time.Minute    // R12 idle limit: a lane touched within it is active
	routeStale    = time.Hour           // between routeActive and this the owner decides
	routeBudget   = 3 * time.Second / 2 // whole check; a timeout leaves what was found so far
	routeTimerMax = 4 * time.Hour       // an older direct timer is a forgotten one, not a task's wall time
	routeCacheTTL = time.Minute         // a session's decision for one file set is reused this long (hook p95, R22)
	routeSeenKind = "direct-or-lane"
	routeEditTask = "\x00edit" // codegraph task id for the pending edit; no lane can carry the NUL
)

// route is laneVerdict's direct-or-lane decision: any lane reason picks a lane, else any unsure reason asks the owner.
type route struct {
	Files, Own   []string // pending repo-relative files; their overlap keys (Go package dir, else the file)
	Lane, Unsure []string
}

// routeCache is one session's last decision, keyed by its cheap inputs (routeKey).
type routeCache struct {
	Key   string
	At    int64
	Route route
}

func routeCacheFile(session string) string { return directTimerFile(session) + ".route" }

// cachedRoute reuses a decided route for unchanged files, lanes and queue for a minute (accepted staleness, R22).
func cachedRoute(ctx context.Context, session, live string, hits []string) (route, error) {
	ctx, cancel := context.WithTimeout(ctx, routeBudget)
	defer cancel()
	files, unsure := pendingFiles(ctx, live, hits)
	key, keyOK := routeKey(ctx, live, files)
	file := routeCacheFile(session)
	if c, ok := readRouteCache(file, key); ok && keyOK && len(unsure) == 0 {
		return c, nil
	}
	metas, queued, laneErr := laneState(ctx, live)
	r := decideRoute(files, unsure)
	r.checkLanes(ctx, live, metas, queued, laneErr)
	if ctx.Err() != nil {
		r.Unsure = append(r.Unsure, "the check ran out of time before it finished")
	}
	raw, err := json.Marshal(routeCache{Key: key, At: time.Now().Unix(), Route: r})
	if err == nil {
		err = writeRouteState(file, raw)
	}
	return r, routeErr("could not cache the route", err)
}

// writeRouteState skips fsync: a route-state file lost in a crash is rebuilt on the next edit.
func writeRouteState(file string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return paths.AtomicWriteNoSync(file, b, 0o600)
}

// routeErr is a non-blocking direct-or-lane warning for err; nil for nil.
func routeErr(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("direct-or-lane: WARNING — %s: %w", what, err)
}

// readRouteCache is the cached route for key when it is fresh and decided (a lane reason, or no unsure reason).
func readRouteCache(file, key string) (route, bool) {
	var c routeCache
	raw, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Key != key || time.Since(time.Unix(c.At, 0)) >= routeCacheTTL {
		return route{}, false
	}
	return c.Route, len(c.Route.Lane) > 0 || len(c.Route.Unsure) == 0
}

// routeKey joins the decision's cheap inputs: checkout, pending files, worktrees and queued lanes (two git calls).
func routeKey(ctx context.Context, live string, files []string) (string, bool) {
	trees, err := gitx.New(live).WorktreeList(ctx)
	if err != nil {
		return "", false
	}
	items, err := train.ListQueue(ctx, live, liveBranch(ctx, live))
	if err != nil {
		return "", false
	}
	parts := slices.Clone(files)
	for _, t := range trees {
		parts = append(parts, "tree:"+t.Path)
	}
	for _, it := range items {
		parts = append(parts, "queued:"+it.Lane)
	}
	slices.Sort(parts)
	return live + "\x00" + strings.Join(parts, "\x00"), true
}

// decideRoute applies the size limit to the pending files; checkLanes adds the lane reasons.
func decideRoute(files, unsure []string) route {
	r := route{Files: files, Unsure: unsure}
	pkgs := 0
	for _, f := range r.Files {
		key := f
		if strings.HasSuffix(f, ".go") {
			key = path.Dir(f)
			if !slices.Contains(r.Own, key) {
				pkgs++
			}
		}
		if !slices.Contains(r.Own, key) {
			r.Own = append(r.Own, key)
		}
	}
	if len(r.Files) > routeMaxFiles || pkgs > 1 {
		r.Lane = append(r.Lane, fmt.Sprintf("%d files in %d Go packages is past tier LOW", len(r.Files), pkgs))
	}
	return r
}

// pendingFiles is the live checkout's changed files (untracked included) plus this edit's, repo-relative and sorted.
func pendingFiles(ctx context.Context, live string, hits []string) (out, unsure []string) {
	status, err := gitx.New(live).StatusV2(ctx)
	if err != nil {
		unsure = append(unsure, "could not read the live checkout's status")
	}
	for _, e := range status {
		out = append(out, e.Path)
	}
	for _, h := range hits {
		if rel, ok := paths.RelWithin(live, h); ok {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), unsure
}

// laneState lists the lanes and the queued lane names; laneErr names the read that failed.
func laneState(ctx context.Context, live string) (metas []lane.Meta, queued map[string]bool, laneErr string) {
	store, err := lane.OpenStore(live)
	if err == nil {
		metas, err = store.List(ctx)
	}
	if err != nil {
		return nil, nil, "could not list lanes"
	}
	queued = map[string]bool{}
	if len(metas) == 0 {
		return metas, queued, ""
	}
	items, err := train.ListQueue(ctx, store.MainDir, liveBranch(ctx, live))
	if err != nil {
		laneErr = "could not read the land queue"
	}
	for _, it := range items {
		queued[it.Lane] = true
	}
	return metas, queued, laneErr
}

func (r *route) checkLanes(ctx context.Context, live string, metas []lane.Meta, queued map[string]bool, laneErr string) {
	if laneErr != "" {
		r.Unsure = append(r.Unsure, laneErr)
	}
	tasks := []codegraph.TaskOwns{{ID: routeEditTask, Owns: r.Own}}
	for _, m := range metas {
		if !paths.SamePath(m.Path, live) {
			if set := r.judgeLane(ctx, m, queued[m.Name]); set != nil {
				tasks = append(tasks, codegraph.TaskOwns{ID: m.Name, Owns: set})
			}
		}
	}
	r.Unsure = append(r.Unsure, indirectLanes(ctx, live, tasks)...)
}

// judgeLane adds m's lane or unsure reason; it returns m's paths for the importer check when m decided nothing.
func (r *route) judgeLane(ctx context.Context, m lane.Meta, queued bool) []string {
	if queued {
		r.Lane = append(r.Lane, "lane "+m.Name+" is queued to land")
		return nil
	}
	set, ok := lane.PathSet(ctx, m)
	if !ok {
		r.Unsure = append(r.Unsure, "could not read lane "+m.Name)
		return nil
	}
	if shared := lane.SharedPaths(r.Own, set); len(shared) > 0 {
		r.Lane = append(r.Lane, fmt.Sprintf("lane %s touches %s", m.Name, shared[0]))
		return nil
	}
	switch age := time.Since(lane.LastActive(ctx, m, set)); {
	case age < routeActive:
		r.Lane = append(r.Lane, fmt.Sprintf("lane %s was active %s ago", m.Name, age.Round(time.Minute)))
		return nil
	case age < routeStale:
		r.Unsure = append(r.Unsure, fmt.Sprintf("lane %s was last active %s ago", m.Name, age.Round(time.Minute)))
	}
	return set
}

// indirectLanes names lanes the code graph links to the edit through importers; a missing graph finds none.
func indirectLanes(ctx context.Context, live string, tasks []codegraph.TaskOwns) []string {
	if len(tasks) < 2 {
		return nil
	}
	if _, err := os.Stat(codegraph.DBPath(live)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []string{"could not read the code graph"}
	}
	g, err := codegraph.Open(ctx, live)
	if err != nil {
		return []string{"could not open the code graph"}
	}
	defer g.Close()
	ovs, err := g.IndirectOverlaps(ctx, tasks, 1)
	if err != nil {
		return []string{"could not read importers from the code graph"}
	}
	var out []string
	for _, ov := range ovs {
		other := ov.ToTask
		if other == routeEditTask {
			other = ov.FromTask
		} else if ov.FromTask != routeEditTask {
			continue
		}
		if msg := "lane " + other + " reaches it through importers"; !slices.Contains(out, msg) {
			out = append(out, msg)
		}
	}
	return out
}

func liveBranch(ctx context.Context, live string) string {
	out, _ := gitx.New(live).Read(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	return strings.TrimSpace(string(out))
}

// routeNote is the direct or ask note for a route with no lane reason, once per session per outcome.
func routeNote(ctx context.Context, in *core.Input, live string, r route) (string, error) {
	est, rows, measured := lane.RouteEstimate(lane.RouteLane, lane.LoadFactor(ctx))
	source := fmt.Sprintf("load-scaled median of %d recorded lanes", rows)
	if !measured {
		source = fmt.Sprintf("load-scaled 2026-12-03 measurement; %d of 5 rows recorded", rows)
	}
	branch := cmp.Or(liveBranch(ctx, live), "the working branch")
	key := "direct|" + live
	note := fmt.Sprintf("direct-or-lane: work directly on %s: %d file(s), no lane overlaps or active lanes; a lane "+
		"would add about %s (%s). Check with build, vet and the package tests; audit before push.",
		branch, len(r.Files), est, source)
	if len(r.Unsure) > 0 {
		key = "unsure|" + live + "|" + strings.Join(r.Unsure, ";")
		note = fmt.Sprintf("direct-or-lane: unsure (%s). Ask the owner with AskUserQuestion: worktree (about %s, %s) "+
			"or direct on %s.", strings.Join(r.Unsure, "; "), est, source, branch)
	}
	added, err := core.SeenAdd(routeSeenKind, in.SessionID, key)
	if err != nil || !added {
		return "", routeErr("could not record the note as shown", err)
	}
	return note, nil
}

// agentsRouteVerdict is agents mode's main-session note: direct or ask as in lanes mode, a lane once per reason set.
func agentsRouteVerdict(ctx context.Context, in *core.Input, cmd string, edits []string, live string) core.Result {
	hits, _ := liveTracked(ctx, in, cmd, live, edits) // a git error fails open, as in otherVerdict
	if len(hits) == 0 {
		return core.Result{}
	}
	hits = slices.Compact(slices.Sorted(slices.Values(hits)))
	r, cacheErr := cachedRoute(ctx, in.SessionID, live, hits)
	cacheErr = errors.Join(cacheErr, syncDirectTimer(in.SessionID, live, r))
	if len(r.Lane) == 0 {
		note, err := routeNote(ctx, in, live, r)
		return core.WithStderr(core.Result{Context: note}, errors.Join(cacheErr, err))
	}
	added, err := core.SeenAdd(routeSeenKind, in.SessionID, "lane|"+live+"|"+strings.Join(r.Lane, ";"))
	if err != nil || !added {
		return core.WithStderr(core.Result{}, errors.Join(cacheErr, routeErr("could not record the note as shown", err)))
	}
	create, _ := laneTarget(live, hits[0], in.SessionID+"/"+in.AgentID)
	return core.WithStderr(core.Result{Context: "direct-or-lane: use a lane because " + strings.Join(r.Lane, "; ") + ": " + create}, cacheErr)
}

// laneBecause is the lane note's reason suffix; empty for a leaf, which is not judged.
func laneBecause(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return " (lane because " + strings.Join(reasons, "; ") + ")"
}

// directTimerFile holds "<unix start> <files> <live root>" from the first direct or ask note until the next commit.
func directTimerFile(session string) string {
	return filepath.Join(paths.StateDir(), "direct-or-lane", worktree.SessionSlug(session))
}

// syncDirectTimer starts the timer on a direct route, else clears it so a direct commit never absorbs lane time.
func syncDirectTimer(session, live string, r route) error {
	if len(r.Lane) == 0 && len(r.Unsure) == 0 {
		return routeErr("could not start the direct timer", startDirectTimer(session, live, len(r.Files)))
	}
	return routeErr("could not clear the direct timer", removeDirectTimer(directTimerFile(session)))
}

// removeDirectTimer deletes file; one already gone (a concurrent hook cleared it) is not an error.
func removeDirectTimer(file string) error {
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// startDirectTimer starts the timer, or grows its file count; an unreadable timer is replaced with a fresh one.
func startDirectTimer(session, live string, files int) error {
	file := directTimerFile(session)
	start, n, root, err := readDirectTimer(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return errors.Join(err, writeRouteState(file, fmt.Appendf(nil, "%d %d %s", time.Now().Unix(), files, live)))
	}
	if n >= files {
		return nil
	}
	return writeRouteState(file, fmt.Appendf(nil, "%d %d %s", start, files, root))
}

// readDirectTimer parses directTimerFile's "<unix start> <files> <live root>".
func readDirectTimer(file string) (start int64, files int, root string, err error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0, 0, "", err
	}
	f := strings.SplitN(string(raw), " ", 3)
	if len(f) != 3 {
		return 0, 0, "", fmt.Errorf("malformed timer %s", file)
	}
	start, err1 := strconv.ParseInt(f[0], 10, 64)
	files, err2 := strconv.Atoi(f[1])
	return start, files, f[2], errors.Join(err1, err2)
}

// stopDirectTimer, after a successful git commit in the timed checkout, records the direct row and clears the timer.
func stopDirectTimer(in *core.Input) error {
	if in.ToolFailed() || !core.GitCommitCmd().MatchString(in.ToolCommand()) {
		return nil
	}
	file := directTimerFile(in.SessionID)
	start, files, root, err := readDirectTimer(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return routeErr("dropped an unreadable direct timer", errors.Join(err, removeDirectTimer(file)))
	}
	committed := shell.EachGit(in.ToolCommand(), in.CWD, func(target, verb string, _ []string) bool {
		top, _ := paths.CheckoutOf(target)
		return verb == "commit" && paths.SamePath(top, root)
	})
	if !committed {
		return nil
	}
	var errs error
	if wall := time.Since(time.Unix(start, 0)); wall < routeTimerMax {
		errs = routeErr("could not record the direct row", lane.AppendRouteTime(lane.RouteDirect, files, wall))
	}
	return errors.Join(errs, routeErr("could not clear the direct timer", removeDirectTimer(file)))
}
