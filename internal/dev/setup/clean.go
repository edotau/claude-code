// clean.go is the explicit state sweep: `claude-code clean` applies by default and the
// age-out every target protects against is otherwise a LAZY side effect (update, hooks, install
// each prune only their own path on their own schedule — nothing ever sweeps the rest). --dry-run
// previews without deleting.
//
// Invariants, in order of importance:
//  1. Credentials are NEVER touched: the vault (state/vault.db), settings.json, .credentials.json; paths.Protected refuses state/*.db.
//  2. The memory store (memory/** — the local memory Git repo incl. .git, raw archives)
//     and bank state (state/harness/memory/journal, bank.lock) are NEVER targets. Access state is protected except the two named orphan logs.
//  3. The opt-in `--target sessions` target always requires confirmation before it deletes anything:
//     a [y/N] prompt on a TTY, --yes without one.
package setup

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/review/loop"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// target is one sweepable family.
type target struct {
	name    string
	doc     string
	globs   func() []string
	ageless bool
	// optIn targets run only when named in --target, never in a bare sweep.
	optIn bool
	// keep, when set, is consulted per matched entry before age gating; true protects it from removal.
	keep func(path string) bool
	// note, when set, names why a kept match stays; a dry run lists those as "kept: <reason>".
	note func(path string) string
	// sweep, when set, replaces the glob prune (a target that is not a set of files).
	sweep func(errw io.Writer, apply bool, tot *sweepTotals)
}

// cfgPath and statePath join under the config and state dirs; the target lists below resolve them fresh per call.
func cfgPath(parts ...string) string {
	return filepath.Join(append([]string{paths.ConfigDir()}, parts...)...)
}

func statePath(parts ...string) string {
	return filepath.Join(append([]string{paths.StateDir()}, parts...)...)
}

// targets are the harness's own debris plus Claude Code's per-session state; the repo .gitignore is the inventory.
func targets() []target {
	var all []target
	for _, group := range []func() []target{stateTargets, reviewTargets, benchTargets, daemonTargets, cliSessionTargets, cliCacheTargets} {
		all = append(all, group()...)
	}
	return all
}

// stateTargets are the harness's dispatch, codex, memory and hook state under state/harness.
func stateTargets() []target {
	s := statePath
	return []target{
		{
			name: "dispatch-log", doc: fmt.Sprintf("dispatch records past the newest %d, their logs and diffs", dispatchKeep()),
			globs: func() []string {
				return []string{s("dispatch", "*.json"), s("dispatch", "*.log"),
					s("dispatch", "*"+paths.DispatchEventsSuffix), s("dispatch", "review-*.diff")}
			},
			keep: dispatchKeeper(),
		},
		{
			name: "codex-audit", doc: "codex routing audit logs (routing-*.jsonl)",
			globs: func() []string { return []string{s("codex", "routing-*.jsonl")} },
		},
		{
			name: "codex-homes", doc: "empty or .tmp-only CODEX_HOME dirs (home-*); sessions/auth stay",
			globs:   func() []string { return []string{s("codex", "home-*")} },
			ageless: true, keep: keepCodexHome,
		},
		{
			name: "memory-state", doc: "aged memory session state, worker logs, orphan access logs",
			globs: func() []string {
				return []string{
					s("memory", "update-*.log"), s("memory", "stamp-*"),
					s("memory", "update-result-*"), s("memory", "update-results", "update-result-*"), s("memory", "recall-seen", "*"),
					s("memory", "watch-*"), s("memory", "count-*"), s("memory", "root-*"),
					s("memory", "dream-*.log"), s("memory", "catchup-*.log"),
					s("memory", "access", "global.log"), s("memory", "access", "memories.log"),
				}
			},
			keep: memoryStateKeeper(),
		},
		{
			name: "hook-state", doc: "per-session hook flags and plan records; stale partial locks",
			globs: func() []string {
				return []string{
					s("checkpoint", "*"), s("plans-scratch", "*.dest"), s("stop-format", "*.json"), s("agents-inflight", "*"),
					s("plans-scratch", "*.partial"), s("plans-scratch", "*.partial.lock"), s("hooks", "spawn-mod-ready", "*"),
				}
			},
		},
		{name: "statusline-stamps", doc: "status line memo stamps", globs: func() []string { return []string{s("statusline", "*")} }},
		{
			name: "memory-sandboxes", doc: "leftover `memory sandbox` dirs in the temp dir (seed-commit verified)",
			globs: sandboxGlobs, keep: keepNonSandbox, note: sandboxNote,
		},
	}
}

// reviewTargets are the review round ledgers under state/harness/ask/reviews.
func reviewTargets() []target {
	return []target{
		{
			name: "reviews", doc: "review round ledgers (ask/reviews) idle over 7 days, with their locks",
			globs: func() []string { return nil }, sweep: sweepReviews,
		},
	}
}

// benchTargets are the bench build outputs under state/harness/bench.
func benchTargets() []target {
	return []target{
		{
			name: "bench-strays", doc: "bench build outputs (worktrees stay: a live bench owns them)",
			globs: func() []string {
				return []string{statePath("bench", "*", "claude-code"), statePath("bench", "*", "*.test")}
			},
		},
	}
}

// daemonTargets are the proxy and copilot daemon leftovers plus settings backups and stale plugin versions.
func daemonTargets() []target {
	return []target{
		{
			name: "pi-runs", doc: "pi per-dispatch agent dirs (runs/*) whose owner is gone (a day old when the dir name carries no owner pid), and the retired pi/*/agent; sessions stay",
			globs: func() []string {
				return []string{statePath("pi", "*", "runs", "*"), statePath("pi", "*", "agent")}
			},
			ageless: true, keep: keepPiRun,
		},
		{
			name: "pi-packages", doc: "pi package slots the pi record no longer lists, only while no pi run is live",
			globs: piSlotGlobs, ageless: true, keep: keepPiSlot,
		},
		{
			// proxy.json is the DAEMON's live state (removed on exit); only its log is debris, and a live proxy rewrites it.
			name: "proxy-log", doc: "proxy.log and the pre-rename router.log (daemon stdio only)",
			globs: func() []string { return []string{statePath("proxy.log"), statePath("router.log")} },
		},
		{
			// <pid>.json registries in the runtime dir carry a session token; a dead pid's file is garbage at any age.
			name: "copilot-registry", doc: "copilot BYOK registry files of dead pids",
			globs: func() []string {
				if g := paths.CopilotRegistryGlob(); g != "" {
					return []string{g}
				}
				return nil
			},
			ageless: true,
			keep:    paths.CopilotRegistryKeep,
		},
		{
			name: "overlays", doc: "state/harness/overlay-*.json launch settings idle over a day",
			globs:   func() []string { return []string{statePath("overlay-*.json")} },
			ageless: true, keep: keepFreshOverlay,
		},
		{
			name: "settings-backups", doc: "state/harness/backups: setup, temp-dir copies, CLI backups",
			globs: func() []string {
				return append([]string{statePath("backups", "setup", "*"), cfgPath("backups", ".claude.json.backup.*")}, tempBackupGlobs()...)
			}, // the rest of state/harness/backups is the only agent-config history (configure revert)
		},
		{
			// Every plugin update leaves the previous version dir behind
			name: "plugin-versions", doc: "plugin cache versions installed_plugins.json no longer names",
			globs: stalePluginVersions,
		},
	}
}

// cliSessionTargets are the CLI's per-session debris, projections and the session registry.
func cliSessionTargets() []target {
	g := cfgPath
	return []target{
		{
			// jobs/, file-history/, session-env/, paste-cache/, shell-snapshots/, todos/ are Claude Code's own debris.
			name: "cli-state", doc: "CLI per-session debris: jobs, file-history, todos, ...",
			globs: func() []string {
				return []string{
					g("jobs", "*"), g("file-history", "*"), g("session-env", "*"), g("paste-cache", "*"),
					g("shell-snapshots", "*"), g("todos", "*"),
				}
			},
		},
		{
			// Rebuilt by every `agents sync`/install; kept by default because diffing it shows what each agent reads.
			name: "projections", doc: "state/projections: per-vendor agent renders (opt-in)",
			globs: func() []string { return []string{g("state", "projections", "*")} }, ageless: true, optIn: true,
		},
		{
			// A dead pid's registry entry is garbage at any age; live pids and non-numeric names are kept.
			name: "session-registry", doc: "dead sessions/<pid> registry entries (live pids kept)",
			globs: func() []string {
				return []string{g("sessions", "*.json"), g("sessions", "*.key")}
			},
			ageless: true,
			keep:    keepLiveSession,
		},
	}
}

func cliCacheTargets() []target {
	g := cfgPath
	return []target{
		{
			// Transcripts feed `claude --resume` and `usage`
			name: "sessions", doc: "projects/<slug> transcripts (opt-in)",
			globs: func() []string {
				return []string{
					g("projects", "*", "*.jsonl"), g("projects", "*", "????????-????-????-????-????????????"),
				}
			},
			optIn: true,
		},
		{
			name: "go-cache", doc: "Go build cache trimmed (entries over 1h old, oldest first) when over the size cap",
			globs: func() []string { return nil }, sweep: sweepGoCache,
		},
		{
			name: "cli-caches", doc: "CLI rebuildable caches and logs: cache, debug, logs, statsig...",
			globs: func() []string {
				return []string{
					g("cache", "*"), g("image-cache", "*"), g("debug", "*"), g("statsig", "*"),
					g("logs", "*"), g("usage-data", "*"), g("stats-cache.json"), g("mcp-needs-auth-cache.json"),
				}
			},
		},
	}
}

// Clean is `claude-code clean`: applies unless --dry-run.
func Clean(args []string, out, errw io.Writer) int {
	fs := helptext.NewFlagSet("clean", helptext.Page{
		Usage: "claude-code clean [flags]",
		About: "Delete caches, run dirs and backups older than --older-than. Credentials,\n" +
			"settings and memory are never touched; --target sessions asks first.\n" +
			"A redundant ~/.claude/.claude is also removed, at any age, unless it holds settings or files to keep.",
	})
	fs.SetOutput(errw)
	want := fs.String("target", "", "comma-separated targets (default: every target except opt-in ones); --list names them")
	olderThan := fs.String("older-than", "30d", "sweep only entries untouched this long (e.g. 30d, 12h); dead-pid registry entries go at any age")
	dryRun := fs.Bool("dry-run", false, "preview only — print what would be removed, delete nothing")
	yesFlag := fs.Bool("yes", false, "skip the --target sessions confirmation prompt (required without a TTY)")
	list := fs.Bool("list", false, "print the targets and exit")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	all := targets()
	if *list {
		for _, t := range all {
			fmt.Fprintf(out, "%-16s %s\n", t.name, t.doc)
		}
		fmt.Fprintln(out, "state/vault.db and state/memory.db are never cleaned.")
		return 0
	}
	return runClean(all, cleanOpts{want: *want, olderThan: *olderThan, apply: !*dryRun, yes: *yesFlag}, errw)
}

type cleanOpts struct {
	want, olderThan string
	apply, yes      bool
}

// runClean resolves the age and targets, confirms sessions, then sweeps the nested dir and every target.
func runClean(all []target, o cleanOpts, errw io.Writer) int {
	age, err := parseAge(o.olderThan)
	if err != nil {
		fmt.Fprintln(errw, "clean:", err)
		return 2
	}
	selected, err := selectTargets(all, o.want)
	if err != nil {
		fmt.Fprintln(errw, "clean:", err)
		return 2
	}
	apply := o.apply
	cutoff := time.Now().Add(-age)
	if apply && !confirmSessions(selected, cutoff, o.olderThan, o.yes, errw) {
		fmt.Fprintln(errw, "clean: sessions not confirmed — nothing deleted")
		return 2
	}
	// The nested config dir is wrong at any age, so it is checked on every run, outside --target/--older-than.
	tot := sweepTotals{}
	reportNested(errw, apply, &tot)
	for _, t := range selected {
		sweepTarget(errw, t, cutoff, apply, &tot)
	}
	printSummary(errw, tot, o.olderThan, len(selected), apply)
	if tot.failed > 0 {
		return 1
	}
	return 0
}

// sweepTotals accumulates what a run removed (or would remove) across the nested dir and every target.
type sweepTotals struct {
	files  int
	bytes  int64
	failed int
}

func removeVerb(apply bool) string {
	if apply {
		return "removed"
	}
	return "would remove"
}

// reportKept lists the matches of a target that its note function says stay, with the reason.
func reportKept(errw io.Writer, t target) {
	for _, pattern := range t.globs() {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			if why := t.note(m); why != "" {
				fmt.Fprintf(errw, "  kept: %s %s\n", why, m)
			}
		}
	}
}

// reportNested sweeps the nested config dir when it is safe, or says why it was kept.
func reportNested(errw io.Writer, apply bool, tot *sweepTotals) {
	n := NestedConfig()
	if n.Dir == "" {
		return
	}
	if len(n.Keep) > 0 {
		keep := slices.DeleteFunc(slices.Clone(n.Keep), func(k string) bool { return k == KeepWorktrees })
		if len(keep) == 0 {
			fmt.Fprintf(errw, "%-16s kept %s: holds linked worktrees\n", "nested-config", n.Dir)
			return
		}
		fmt.Fprintf(errw, "%-16s kept %s: move %s into ~/.claude/settings.json by hand, re-run\n",
			"nested-config", n.Dir, strings.Join(keep, ", "))
		return
	}
	hits, size, failed := pruneAgedTo(errw, []string{n.Dir}, time.Now().Add(time.Hour), apply, nil)
	tot.failed += failed
	if len(hits) > 0 {
		tot.files, tot.bytes = len(hits), size
		fmt.Fprintf(errw, "%-16s %s %s\n", "nested-config", removeVerb(apply), n.Dir)
	}
}

// sweepTarget prunes one target past its cutoff (ageless targets go at any age) and reports it.
func sweepTarget(errw io.Writer, t target, cutoff time.Time, apply bool, tot *sweepTotals) {
	if t.sweep != nil {
		t.sweep(errw, apply, tot)
		return
	}
	tcut := cutoff
	if t.ageless {
		tcut = time.Now().Add(time.Hour)
	}
	hits, size, failed := pruneAgedTo(errw, t.globs(), tcut, apply, t.keep)
	tot.failed += failed
	if !apply && t.note != nil {
		reportKept(errw, t)
	}
	if len(hits) == 0 {
		return
	}
	tot.files += len(hits)
	tot.bytes += size
	fmt.Fprintf(errw, "%-16s %s %d entr%s (%s)\n", t.name, removeVerb(apply), len(hits), textutil.PluralWord(len(hits), "y", "ies"), textutil.HumanBytes(size))
	if !apply {
		for _, path := range hits {
			if obsoletePartialLock(path) {
				fmt.Fprintf(errw, "  would remove %s\n", path)
			}
		}
	}
}

// printSummary closes the run: the nothing-to-do line, or the reclaimed / dry-run total.
func printSummary(errw io.Writer, tot sweepTotals, olderThan string, nTargets int, apply bool) {
	switch {
	case tot.files == 0:
		fmt.Fprintf(errw, "clean: nothing older than %s in %d target(s) — already clean\n", olderThan, nTargets)
	case apply:
		fmt.Fprintf(errw, "\nreclaimed %s across %d entries. Credentials, user settings, and the memory bank were not touched.\n",
			textutil.HumanBytes(tot.bytes), tot.files)
	default:
		fmt.Fprintf(errw, "\ndry run — nothing deleted. %s across %d entries would go; re-run without --dry-run to apply.\n",
			textutil.HumanBytes(tot.bytes), tot.files)
	}
}

// confirmSessions gates the opt-in "sessions" target behind an explicit yes
func confirmSessions(selected []target, cutoff time.Time, olderThan string, autoYes bool, errw io.Writer) bool {
	i := slices.IndexFunc(selected, func(t target) bool { return t.name == "sessions" })
	if i < 0 {
		return true
	}
	sess := selected[i]
	hits, size, _ := pruneAgedTo(io.Discard, sess.globs(), cutoff, false, sess.keep)
	if len(hits) == 0 {
		return true
	}
	repos := map[string]bool{}
	for _, h := range hits {
		repos[filepath.Base(filepath.Dir(h))] = true
	}
	fmt.Fprintf(errw, "sessions: %d transcript%s (%s) older\n", len(hits), textutil.PluralWord(len(hits), "", "s"), textutil.HumanBytes(size))
	fmt.Fprintf(errw, "  than %s across %d repo%s\n", olderThan, len(repos), textutil.PluralWord(len(repos), "", "s"))
	if autoYes {
		return true
	}
	if !stdinIsTTY() {
		fmt.Fprintln(errw, "clean: refusing --target sessions without a TTY; pass --yes to confirm")
		return false
	}
	fmt.Fprint(errw, "delete them? [y/N] ")
	line, _ := bufio.NewReader(promptIn).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

// Test seams for the sessions [y/N] prompt.
var (
	stdinIsTTY           = tui.StdinIsTerminal
	promptIn   io.Reader = os.Stdin
)

var pidAlive = func(pid int) bool { return pid > 0 && (!proc.Alive(os.Getpid()) || proc.Alive(pid)) }

// keepLiveSession protects a sessions/<pid>.json|.key registry entry whose process is still running
func keepLiveSession(p string) bool {
	if filepath.Base(filepath.Dir(p)) != "sessions" {
		return false
	}
	name, _, _ := strings.Cut(filepath.Base(p), ".")
	pid, err := strconv.Atoi(name)
	if err != nil {
		return true
	}
	return pidAlive(pid)
}

// overlayFreshWindow spares an overlay a launch just rewrote; the process table exposes no argv to match --settings.
const overlayFreshWindow = 24 * time.Hour

// keepFreshOverlay protects a recently written overlay and anything that is not a regular file.
func keepFreshOverlay(p string) bool {
	fi, err := os.Lstat(p)
	return err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < overlayFreshWindow
}

var dispatchKeep = agent.DispatchKeep

// dispatchKeeper protects the files of the newest dispatchKeep() records; an unreadable dir protects all.
func dispatchKeeper() func(string) bool {
	var keep map[string]bool
	var readable, checked bool
	return func(p string) bool {
		if !checked {
			keep, readable = newestDispatches(paths.DispatchDir())
			checked = true
		}
		return !readable || keep[dispatchStem(p)]
	}
}

// newestDispatches returns the stems of the newest dispatchKeep() records in dir; false when dir is unreadable.
func newestDispatches(dir string) (map[string]bool, bool) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, true
	}
	if err != nil {
		return nil, false
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // ids lead with a UTC timestamp, so name order is age order
	keep := map[string]bool{}
	for i := len(names) - 1; i >= 0 && len(keep) < dispatchKeep(); i-- {
		keep[dispatchStem(names[i])] = true
	}
	return keep, true
}

// dispatchStem is the record id a dispatch file belongs to: its name without the record, log or events suffix.
func dispatchStem(p string) string {
	name := filepath.Base(p)
	for _, suffix := range []string{".json", ".log", paths.DispatchEventsSuffix} {
		if stem, ok := strings.CutSuffix(name, suffix); ok {
			return stem
		}
	}
	return name
}

// pruneAgedTo removes every glob match older than cutoff (a directory whole, by its newest mtime).
func pruneAgedTo(errw io.Writer, patterns []string, cutoff time.Time, apply bool, keep func(string) bool) (hit []string, size int64, failed int) {
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			if paths.Protected(m) {
				fmt.Fprintf(errw, "refused: %s is protected\n", m)
				continue
			}
			sz, ok, err := pruneMatch(m, cutoff, apply, keep)
			if err != nil {
				fmt.Fprintf(errw, "clean: could not remove %s: %v\n", m, err)
				failed++
			} else if ok {
				size += sz
				hit = append(hit, m)
			}
		}
	}
	sort.Strings(hit)
	return hit, size, failed
}

func obsoletePartialLock(path string) bool {
	return filepath.Dir(path) == statePath("plans-scratch") && strings.HasSuffix(path, ".partial.lock")
}

// pruneMatch removes (when apply) one glob match that is old enough and not protected; ok is false when it was skipped.
func pruneMatch(m string, cutoff time.Time, apply bool, keep func(string) bool) (size int64, ok bool, err error) {
	if strings.HasSuffix(m, ".lock") {
		if !obsoletePartialLock(m) {
			return 0, false, nil
		}
		cutoff = time.Now().Add(-24 * time.Hour)
	}
	mt, sz, found := newestMTime(m)
	if !found || !mt.Before(cutoff) {
		return 0, false, nil
	}
	if protected(m) || (keep != nil && keep(m)) {
		return 0, false, nil // live bookkeeping, memory stores/migration state, live sessions: never debris
	}
	if apply {
		if err := os.RemoveAll(m); err != nil {
			return 0, false, err
		}
		_ = os.Remove(m + ".lock") // a flock sidecar means nothing once its file is gone
	}
	return sz, true, nil
}

// underLinkedDir reports a symlinked dir between the config dir and p: a glob through it reaches outside.
func underLinkedDir(p string) bool {
	root := filepath.Clean(paths.ConfigDir())
	for d := filepath.Dir(p); filepath.Clean(d) != root && paths.Within(d, root); d = filepath.Dir(d) {
		if fi, err := os.Lstat(d); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// protected guards the vault, the memory store and anything reached through a symlinked dir behind the sweep globs.
func protected(p string) bool {
	if underLinkedDir(p) || paths.Protected(p) {
		return true
	}
	p = filepath.Clean(p)
	if p == filepath.Clean(memory.BankLockPath()) {
		return true
	}
	if paths.Within(p, memory.AccessStateDir()) {
		return !orphanAccessLog(p)
	}
	for _, root := range []string{paths.MemoryStoreDir(), journalDir()} {
		if paths.Within(p, root) {
			return true
		}
	}
	return false
}

// journalDir is the retired commit-journal folder; pending files in it are owner data and stay.
func journalDir() string { return filepath.Join(paths.MemoryStateDir(), "journal") }

// parseAge accepts Go durations plus a `d` (days) suffix, which time.ParseDuration lacks.
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	bad := fmt.Errorf("bad --older-than %q (want e.g. 30d or 12h)", s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 || time.Duration(n) > math.MaxInt64/(24*time.Hour) {
			return 0, bad
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, bad
	}
	return d, nil
}

// selectTargets resolves --target.
func selectTargets(all []target, want string) ([]target, error) {
	if strings.TrimSpace(want) == "" {
		var out []target
		for _, t := range all {
			if !t.optIn {
				out = append(out, t)
			}
		}
		return out, nil
	}
	byName := map[string]target{}
	for _, t := range all {
		byName[t.name] = t
	}
	var out []target
	for _, name := range textutil.SplitCSV(want) {
		t, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown target %q (see `claude-code clean --list`)", name)
		}
		if !slices.ContainsFunc(out, func(o target) bool { return o.name == name }) {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("--target named no targets")
	}
	return out, nil
}

// newestMTime is the newest mtime at or under p plus summed file sizes; ok is false when any entry cannot be scanned.
func newestMTime(p string) (time.Time, int64, bool) {
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}, 0, false
	}
	if !st.IsDir() {
		return st.ModTime(), st.Size(), true
	}
	newest := st.ModTime()
	var size int64
	err = filepath.WalkDir(p, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !d.IsDir() {
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return time.Time{}, 0, false
	}
	return newest, size, true
}

// stalePluginVersions lists plugin cache version dirs that installed_plugins.json no longer points at.
func stalePluginVersions() []string {
	root := filepath.Join(paths.ConfigDir(), "plugins")
	raw, err := os.ReadFile(filepath.Join(root, "installed_plugins.json"))
	if err != nil {
		return nil
	}
	var manifest struct {
		Plugins map[string][]struct {
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	if json.Unmarshal(raw, &manifest) != nil || len(manifest.Plugins) == 0 {
		return nil
	}
	live := map[string]bool{}
	for _, entries := range manifest.Plugins {
		for _, e := range entries {
			live[filepath.Clean(e.InstallPath)] = true
		}
	}
	versions, _ := filepath.Glob(filepath.Join(root, "cache", "*", "*", "*"))
	var stale []string
	for _, v := range versions {
		if fi, err := os.Stat(v); err == nil && fi.IsDir() && !live[filepath.Clean(v)] {
			stale = append(stale, v)
		}
	}
	return stale
}

// Nested is <config dir>/.claude: a session started in the config repo reads it as PROJECT scope over user scope.
type Nested struct {
	Dir   string   // empty when there is no nested dir
	Files []string // entries in Dir, relative
	Keep  []string // why it cannot be removed safely: uncovered settings keys or non-settings entries
}

// nestedLocal is the "always allow" file Claude Code writes into the nested dir; disposable, swept every session.
const nestedLocal = "settings.local.json"

// KeepWorktrees is the Keep reason for Claude Code's own worktree dir: legitimate, never a settings leak.
const KeepWorktrees = "worktrees (linked git worktrees — never swept)"

// OnlyWorktrees reports a nested dir that holds nothing but linked worktrees — doctor passes it.
func (n Nested) OnlyWorktrees() bool {
	return len(n.Keep) == 1 && n.Keep[0] == KeepWorktrees && len(n.Files) == 1
}

// NestedConfig inspects the nested dir
func NestedConfig() Nested {
	dir := filepath.Join(paths.ConfigDir(), ".claude")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Nested{}
	}
	n := Nested{Dir: dir}
	user := readJSON(filepath.Join(paths.ConfigDir(), "settings.json"))
	for _, e := range entries {
		n.Files = append(n.Files, e.Name())
		n.Keep = append(n.Keep, nestedKeepReasons(dir, e, user)...)
	}
	sort.Strings(n.Keep)
	return n
}

// nestedKeepReasons lists why one nested-dir entry cannot be removed
func nestedKeepReasons(dir string, e os.DirEntry, user map[string]any) []string {
	if e.IsDir() && e.Name() == "worktrees" {
		return []string{KeepWorktrees}
	}
	if e.Name() == nestedLocal {
		return nil
	}
	if e.IsDir() || !strings.HasPrefix(e.Name(), "settings") || filepath.Ext(e.Name()) != ".json" {
		return []string{e.Name() + " (not a settings file)"}
	}
	local := readJSON(filepath.Join(dir, e.Name()))
	if local == nil {
		return []string{e.Name() + " (unreadable JSON)"}
	}
	return unmatchedKeys(e.Name(), local, user)
}

// unmatchedKeys lists "<file>:<key>" for each key of local that user settings do not hold at the same value.
func unmatchedKeys(file string, local, user map[string]any) []string {
	var keep []string
	for k, v := range local {
		if uv, ok := user[k]; !ok || !reflect.DeepEqual(uv, v) {
			keep = append(keep, file+":"+k)
		}
	}
	return keep
}

// readJSON returns a file's top-level object, or nil when it is missing or not an object.
func readJSON(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// keepCodexHome protects a codex home holding anything but codex's .tmp plugin clone, or under a day old.
func keepCodexHome(p string) bool {
	entries, err := os.ReadDir(p)
	if err != nil || youngDir(p) {
		return true
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != ".tmp" })
}

// youngDir protects an entry touched in the last day: a live run's dir.
func youngDir(p string) bool {
	fi, err := os.Stat(p)
	return err != nil || time.Since(fi.ModTime()) < 24*time.Hour
}

// keepPiRun protects a run dir whose owner pid, named in the dir (run-<pid>-<random>), is alive; else it goes by age.
func keepPiRun(p string) bool {
	if filepath.Base(p) == "agent" {
		return false // the retired shared per-profile dir: no owner pid, never live
	}
	if parts := strings.Split(filepath.Base(p), "-"); len(parts) == 3 {
		if pid, err := strconv.Atoi(parts[1]); err == nil {
			return pidAlive(pid)
		}
	}
	return youngDir(p)
}

func piSlotGlobs() []string {
	return []string{statePath("pi", "packages", "npm-*"), statePath("pi", "packages", "git-*")}
}

// keepPiSlot keeps every slot while any pi run dir is kept as live: a launch loads its slots without a lock on them.
func keepPiSlot(p string) bool {
	runs, _ := filepath.Glob(statePath("pi", "*", "runs", "*"))
	return slices.ContainsFunc(runs, keepPiRun) || pi.KeepSlot(p)
}

// tempBackupGlobs match mirrored backups of files that lived in a temp dir (test runs): their source is long gone.
func tempBackupGlobs() []string {
	tmp := filepath.Dir(paths.BackupPath(filepath.Join(os.TempDir(), "x"), time.Time{}))
	return []string{filepath.Join(tmp, "*"), statePath("backups", "*", "claude-code-test-*")}
}

// reviewRetention is how long a review ledger stays, whatever its stop state; no other target has a fixed age.
const reviewRetention = 7 * 24 * time.Hour

type reviewGone struct {
	path, id, stop string
	days           int
	size           int64
	unparsed       bool
}

// reviewCandidates lists regular ledger files and orphan locks in dir idle past the retention.
func reviewCandidates(dir string, now time.Time) []reviewGone {
	entries, _ := os.ReadDir(dir)
	var out []reviewGone
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.Type().IsRegular() {
			continue
		}
		if g, ok := reviewIdle(filepath.Join(dir, e.Name()), info, now); ok {
			out = append(out, g)
		}
	}
	return out
}

// reviewIdle judges one file: a ledger by its updated time (mtime when unreadable), a lock without ledger by mtime.
func reviewIdle(path string, info os.FileInfo, now time.Time) (reviewGone, bool) {
	g := reviewGone{path: path, size: info.Size()}
	updated := info.ModTime()
	switch {
	case strings.HasSuffix(path, ".json.lock"):
		if _, err := os.Lstat(strings.TrimSuffix(path, ".lock")); err == nil {
			return g, false
		}
		g.id, g.stop = strings.TrimSuffix(filepath.Base(path), ".json.lock"), "orphan lock"
	case strings.HasSuffix(path, ".json"):
		u, stop, ok := loop.ReviewLedgerInfo(path)
		if ok && !u.IsZero() {
			updated = u
		}
		g.id, g.stop, g.unparsed = strings.TrimSuffix(filepath.Base(path), ".json"), stop, !ok
		if lk, err := os.Lstat(path + ".lock"); err == nil && lk.Mode().IsRegular() {
			g.size += lk.Size()
		}
	default:
		return g, false
	}
	g.days = int(now.Sub(updated) / (24 * time.Hour))
	return g, now.Sub(updated) >= reviewRetention
}

// sweepReviews removes idle review ledgers and their locks; only regular files directly in the dir are touched.
func sweepReviews(errw io.Writer, apply bool, tot *sweepTotals) {
	gone := reviewCandidates(statePath("ask", "reviews"), time.Now())
	var size int64
	var bad, removed int
	for _, g := range gone {
		if apply {
			if err := os.Remove(g.path); err != nil {
				fmt.Fprintf(errw, "clean: could not remove %s: %v\n", g.path, err)
				tot.failed++
				continue
			}
			if strings.HasSuffix(g.path, ".json") {
				_ = os.Remove(g.path + ".lock")
			}
		} else {
			stop := g.stop
			if g.unparsed {
				stop = "unparseable"
			}
			fmt.Fprintf(errw, "  would remove %s (%dd, %s)\n", g.id, g.days, stop)
		}
		removed++
		size += g.size
		if g.unparsed {
			bad++
		}
	}
	if removed == 0 {
		return
	}
	tot.files += removed
	tot.bytes += size
	fmt.Fprintf(errw, "%-16s %s %d entr%s (%s), %d unparseable\n", "reviews", removeVerb(apply), removed,
		textutil.PluralWord(removed, "y", "ies"), textutil.HumanBytes(size), bad)
}
