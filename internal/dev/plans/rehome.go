package plans

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// refRoots are the config subtrees and files whose Markdown and .dest records may name a plan path.
var refRoots = []string{"memory", "plans", "skills", "rules", "agents", "commands", "docs", "CLAUDE.md"}

// writeRef replaces a reference file atomically; a test swaps it to fail.
var writeRef = paths.AtomicWrite

// rehomeStep is one planned file: what to do with plans/<from>/<name>.
type rehomeStep struct {
	name, from, dest, arch string
	action                 string // move, archive-dest, archive-from, drop-from, skip
	note                   string
}

// Rehome moves plans/<from>/ into plans/<to>/ and repoints references to moved files; a rerun finishes a failed one.
func Rehome(from, to string, dryRun bool) ([]Change, error) {
	if !plainFolder(from) || !plainFolder(to) || from == to {
		return nil, fmt.Errorf("plans: rehome needs two different plain folder names, got %q and %q", from, to)
	}
	root := filepath.Join(paths.ConfigDir(), "plans")
	src, dst := filepath.Join(root, from), filepath.Join(root, to)
	entries, err := os.ReadDir(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if odd := nonRegular(entries); len(odd) > 0 {
		return nil, fmt.Errorf("plans: %s holds subdirectories or symlinks, move them by hand first: %s", src, strings.Join(odd, ", "))
	}
	var changes []Change
	err = paths.WithFileLock(plansLock(), func() (err error) {
		steps := planSteps(entries, src, dst, archiveDirNamed(to))
		if !dryRun {
			if err = rewriteRefs(steps, from, to); err != nil {
				return err
			}
		}
		changes, err = runSteps(steps, src, dryRun)
		return err
	})
	return changes, err
}

// runSteps does every step, then removes the emptied source folder only when none was left behind.
func runSteps(steps []rehomeStep, src string, dryRun bool) ([]Change, error) {
	var changes []Change
	var skipped []string
	for _, st := range steps {
		c, err := runStep(st, dryRun)
		if err != nil {
			return changes, err
		}
		if st.action == "skip" {
			skipped = append(skipped, st.note)
			continue
		}
		changes = append(changes, c)
	}
	if len(skipped) > 0 {
		return changes, fmt.Errorf("plans: left in %s: %s", src, strings.Join(skipped, "; "))
	}
	if dryRun {
		return changes, nil
	}
	return changes, os.Remove(src) // only an emptied folder goes
}

func nonRegular(entries []os.DirEntry) []string {
	var odd []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			odd = append(odd, e.Name())
		}
	}
	return odd
}

// planSteps decides each file's action up front, so references are rewritten only for files that will move.
func planSteps(entries []os.DirEntry, src, dst, arch string) []rehomeStep {
	steps := make([]rehomeStep, 0, len(entries))
	for _, e := range entries {
		st := rehomeStep{name: e.Name(), from: filepath.Join(src, e.Name()), dest: filepath.Join(dst, e.Name()), arch: filepath.Join(arch, e.Name())}
		st.action, st.note = collision(st)
		steps = append(steps, st)
	}
	return steps
}

// collision picks the action for st: a plain move, or the older of two different same-name files archived.
func collision(st rehomeStep) (action, note string) {
	if _, err := os.Lstat(st.dest); err != nil {
		return "move", ""
	}
	a, errA := os.ReadFile(st.from)
	b, errB := os.ReadFile(st.dest)
	if errA != nil || errB != nil {
		return "skip", st.name + " unreadable"
	}
	if string(a) == string(b) {
		return "drop-from", ""
	}
	older, action := st.dest, "archive-dest"
	if mtime(st.from).Before(mtime(st.dest)) {
		older, action = st.from, "archive-from"
	}
	if _, err := os.Lstat(st.arch); err == nil {
		return "skip", st.name + ": archive target exists"
	}
	if openClaim(older) {
		return "skip", st.name + ": the older copy has an open claimed task"
	}
	return action, ""
}

// openClaim reports whether the plan at p has a task that is claimed and neither done nor struck.
func openClaim(p string) bool {
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(parseBytes(p, b).Tasks, func(t Task) bool { return t.Claim != "" && !t.Done && !t.Dropped })
}

func runStep(st rehomeStep, dryRun bool) (Change, error) {
	c := Change{Time: now(), Plan: st.from, Action: "rehome", Rule: "plan folder is the repo name",
		Evidence: "moved to " + st.dest, Reopen: fmt.Sprintf("mv %s %s", st.dest, st.from)}
	switch st.action {
	case "move":
		return c, doMove(c, st.dest, dryRun)
	case "drop-from":
		c.Evidence, c.Reopen = "identical copy kept at "+st.dest, fmt.Sprintf("cp %s %s", st.dest, st.from)
		if dryRun {
			return c, nil
		}
		if err := os.Remove(st.from); err != nil {
			return c, err
		}
		return c, appendAuditLog(c)
	case "archive-from":
		c.Action, c.Evidence, c.Reopen = "archive", "older copy; newer kept at "+st.dest, fmt.Sprintf("mv %s %s", st.arch, st.from)
		return c, doMove(c, st.arch, dryRun)
	case "archive-dest":
		a := Change{Time: c.Time, Plan: st.dest, Action: "archive", Rule: c.Rule, Evidence: "older copy; newer arrives from " + st.from,
			Reopen: fmt.Sprintf("mv %s %s", st.arch, st.dest)}
		if err := doMove(a, st.arch, dryRun); err != nil {
			return a, err
		}
		return c, doMove(c, st.dest, dryRun)
	}
	return c, nil
}

func doMove(c Change, to string, dryRun bool) error {
	if dryRun {
		return nil
	}
	return movePlan(c, to)
}

func mtime(p string) time.Time {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func plainFolder(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

// rewriteRefs repoints references to each moving file's exact path in .md and .dest files under refRoots.
func rewriteRefs(steps []rehomeStep, from, to string) error {
	var pairs []string
	for _, st := range steps {
		if st.action != "skip" {
			pairs = append(pairs, "plans/"+from+"/"+st.name, "plans/"+to+"/"+st.name)
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	repl := strings.NewReplacer(pairs...)
	roots := []string{ScratchDir()}
	for _, r := range refRoots {
		roots = append(roots, filepath.Join(paths.ConfigDir(), r))
	}
	var edits []refEdit // read and plan every rewrite first, so a read error stops before anything is written
	for _, r := range roots {
		more, err := collectRefs(r, repl)
		if err != nil {
			return err
		}
		edits = append(edits, more...)
	}
	for _, e := range edits {
		if err := writeRef(e.path, e.data, e.mode); err != nil {
			return err
		}
		if err := os.Chtimes(e.path, e.mod, e.mod); err != nil { // keeps a rerun's newer/older collision decision
			return err
		}
	}
	return nil
}

type refEdit struct {
	path string
	data []byte
	mode os.FileMode
	mod  time.Time
}

// collectRefs lists the rewrites under root; a root that does not exist holds none, any other error stops the run.
func collectRefs(root string, repl *strings.Replacer) ([]refEdit, error) {
	var edits []refEdit
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return filepath.SkipDir
		case !d.Type().IsRegular() || !strings.HasSuffix(p, ".md") && !strings.HasSuffix(p, ".dest"):
			return nil
		}
		e, ok, err := refEditOf(p, d, repl)
		if ok {
			edits = append(edits, e)
		}
		return err
	})
	if _, serr := os.Lstat(root); errors.Is(err, fs.ErrNotExist) && errors.Is(serr, fs.ErrNotExist) {
		return nil, nil
	}
	return edits, err
}

func refEditOf(p string, d fs.DirEntry, repl *strings.Replacer) (refEdit, bool, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return refEdit{}, false, err
	}
	out := repl.Replace(string(b))
	fi, err := d.Info()
	if err != nil || out == string(b) {
		return refEdit{}, false, err
	}
	return refEdit{p, []byte(out), fi.Mode().Perm(), fi.ModTime()}, true, nil
}
