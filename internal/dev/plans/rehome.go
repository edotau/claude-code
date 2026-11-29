package plans

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// refRoots are the config subtrees and files whose Markdown and .dest records may name a plan path.
var refRoots = []string{"memory", "plans", "skills", "rules", "agents", "commands", "docs", "CLAUDE.md"}

// Rehome moves plans/<from>/ into plans/<to>/ and repoints references; a same-name file's older copy is archived.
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
	var changes []Change
	err = paths.WithFileLock(plansLock(), func() error {
		for _, e := range entries {
			if !e.Type().IsRegular() {
				continue
			}
			c, err := rehomeFile(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), to, dryRun)
			if err != nil {
				return err
			}
			changes = append(changes, c)
		}
		if dryRun {
			return nil
		}
		_ = os.Remove(src) // only an emptied folder goes
		return rewriteRefs("plans/"+from+"/", "plans/"+to+"/")
	})
	return changes, err
}

// rehomeFile moves one plan to dest; when dest exists the older file goes to the archive and the newer takes dest.
func rehomeFile(from, dest, to string, dryRun bool) (Change, error) {
	c := Change{Time: now(), Plan: from, Action: "rehome", Rule: "plan folder is the repo name",
		Evidence: "moved to " + dest, Reopen: fmt.Sprintf("mv %s %s", dest, from)}
	_, err := os.Lstat(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return c, doMove(c, dest, dryRun)
	}
	if err != nil {
		return c, err
	}
	older, newer := dest, from
	if mtime(from).Before(mtime(dest)) {
		older, newer = from, dest
	}
	arch := filepath.Join(archiveDirNamed(to), filepath.Base(from))
	if _, err := os.Lstat(arch); err == nil {
		return c, fmt.Errorf("plans: archive target exists: %s", arch)
	}
	c.Plan, c.Action, c.Evidence = older, "archive", "older copy of "+filepath.Base(from)+" (newer kept at "+dest+")"
	c.Reopen = fmt.Sprintf("mv %s %s", arch, older)
	if err := doMove(c, arch, dryRun); err != nil {
		return c, err
	}
	if newer == from { // the incoming copy is newer: it takes the freed name
		return c, doMove(Change{Plan: from, Action: "rehome", Rule: c.Rule, Time: c.Time, Evidence: "moved to " + dest,
			Reopen: fmt.Sprintf("mv %s %s", dest, from)}, dest, dryRun)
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

// rewriteRefs replaces old with repl in every .md and .dest file under refRoots and the plan scratch records.
func rewriteRefs(old, repl string) error {
	cfg := paths.ConfigDir()
	roots := []string{ScratchDir()}
	for _, r := range refRoots {
		roots = append(roots, filepath.Join(cfg, r))
	}
	for _, r := range roots {
		err := filepath.WalkDir(r, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // a missing root or unreadable subtree holds no reference to fix
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if !d.Type().IsRegular() || !strings.HasSuffix(p, ".md") && !strings.HasSuffix(p, ".dest") {
				return nil
			}
			return replaceInFile(p, old, repl)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func replaceInFile(p, old, repl string) error {
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), old) {
		return nil
	}
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.ReplaceAll(string(b), old, repl)), fi.Mode().Perm())
}
