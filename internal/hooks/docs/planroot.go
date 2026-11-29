package docs

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Quiet time before the Stop sweep files a root draft: an hour, or a day once a .dest record shows a live plan session.
var (
	sweepMinAge      = time.Hour
	sweepRecordedAge = 24 * time.Hour
)

// SweepRoot files every stale undated *.md left at the plans root into its dated home and deletes the draft.
func SweepRoot(in *core.Input) {
	entries, err := os.ReadDir(plansRoot())
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(plansRoot(), e.Name())
		if !e.Type().IsRegular() || !isUndatedDraft(p) {
			continue
		}
		fi, err := e.Info()
		content, rerr := os.ReadFile(p)
		age := sweepMinAge
		if _, recorded := plans.ReadRecordedDest(e.Name()); recorded {
			age = sweepRecordedAge
		}
		if err != nil || rerr != nil || time.Since(fi.ModTime()) < age {
			continue
		}
		if _, err := fileRootDraft(in, p, content, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "plan-sweep: %v\n", err)
		}
	}
}

// fileRootDraft moves a root draft to its dated home and deletes it; the note tells the model where the plan lives.
func fileRootDraft(in *core.Input, path string, content []byte, stderr io.Writer) (note string, err error) {
	err = paths.WithFileLockWithin(filepath.Join(paths.StateDir(), "plan-mirror"), hookLockWait, func() error {
		var e error
		note, e = moveRootDraft(in, path, content, stderr)
		return e
	})
	return note, err
}

func moveRootDraft(in *core.Input, path string, content []byte, stderr io.Writer) (string, error) {
	base := filepath.Base(path)
	template := len(missingTemplate(string(content))) == 0
	title := draftTitle(base, content)
	dest, err := fileTarget(in, path, content, template, title, stderr)
	if err != nil {
		return "", err
	}
	if cur, err := os.ReadFile(path); err == nil && !bytes.Equal(cur, content) {
		fmt.Fprintf(stderr, "plan-mirror: %s changed while filing; keeping it\n", path)
		return "", nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	dropRecord(plans.DestRecordPath(base), stderr)
	note := "plan filed at " + dest + "; " + path + " was removed, so edit " + dest
	if dest == "" {
		note = path + " was already filed in its dated plan home and removed"
	}
	fmt.Fprintf(stderr, "plan-mirror: %s\n", note)
	if template && dest != "" {
		archiveStrayCopies(in, title, dest, stderr)
	}
	return note, nil
}

// fileTarget writes the draft to its dated file and returns it; "" means nothing needed writing.
func fileTarget(in *core.Input, path string, content []byte, template bool, title string, stderr io.Writer) (string, error) {
	dest, recorded := plans.ReadRecordedDest(filepath.Base(path))
	switch {
	case len(bytes.TrimSpace(content)) == 0, !recorded && alreadyFiled(planHome(in, in.CWD), content, template):
		return "", nil
	case recorded:
		return dest, writeMirroredDraft(in, path, content)
	}
	dest, _ = planDestination(in, title, content, false)
	if !writeVerifiedPlan(dest, content, stderr) {
		return "", fmt.Errorf("could not file %s", path)
	}
	return dest, nil
}

// draftTitle is the plan title when the draft has headings or a slug line, else its file name slug.
func draftTitle(base string, content []byte) string {
	if len(planHeadings(content)) == 0 && !planSlugLine().Match(content) {
		return paths.Slug(strings.TrimSuffix(base, filepath.Ext(base)), "-", 60, "plan")
	}
	return planTitle(content)
}

// alreadyFiled reports whether a dated file in home holds content (a filed plan may carry the added task list).
func alreadyFiled(home string, content []byte, template bool) bool {
	entries, err := os.ReadDir(home)
	if err != nil {
		return false
	}
	var withList []byte
	if template {
		withList = withTasks(content)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !undatedNameRe().MatchString(e.Name()) {
			continue
		}
		got, err := os.ReadFile(filepath.Join(home, e.Name()))
		if err == nil && (bytes.Equal(got, content) || template && bytes.Equal(got, withList)) {
			return true
		}
	}
	return false
}

// archiveStrayCopies archives same-titled dated plans from the folder this checkout's folder name would have made.
func archiveStrayCopies(in *core.Input, title, dest string, stderr io.Writer) {
	root := planRoot(in, in.CWD)
	home := filepath.Dir(dest)
	alias := paths.CheckoutFolderName(root)
	if title == "plan" || alias == "" || alias == filepath.Base(home) {
		return
	}
	dir := filepath.Join(filepath.Dir(home), alias)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !sameTitle(e.Name(), title) {
			continue
		}
		if err := plans.ArchiveStray(root, filepath.Join(dir, e.Name())); err != nil {
			fmt.Fprintf(stderr, "plan-mirror: archive %s: %v\n", e.Name(), err)
		}
	}
}

// sameTitle reports whether name is <date>-<title>.md or <date>-<title>-<n>.md.
func sameTitle(name, title string) bool {
	if !undatedNameRe().MatchString(name) || !strings.HasSuffix(name, ".md") {
		return false
	}
	rest, ok := strings.CutPrefix(strings.TrimSuffix(name, ".md")[len("2006-01-02-"):], title)
	if !ok || rest == "" {
		return ok
	}
	n, ok := strings.CutPrefix(rest, "-")
	return ok && n != "" && strings.Trim(n, "0123456789") == ""
}
