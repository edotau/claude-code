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

// sweepAbandonedAge is how long a recorded draft sits quiet before the sweep reports it.
var sweepAbandonedAge = 24 * time.Hour

// SweepRoot reports unowned and day-abandoned root drafts once; it never writes a plan.
func SweepRoot() (note string) {
	entries, err := os.ReadDir(plansRoot())
	if err != nil {
		return ""
	}
	var left []string
	live := map[string]bool{}
	for _, e := range entries {
		live[seenMarker(e.Name())] = true
	}
	defer pruneSeen(live)
	for _, e := range entries {
		if p := filepath.Join(plansRoot(), e.Name()); e.Type().IsRegular() && isUndatedDraft(p) && reportable(e) && firstSighting(e.Name()) {
			left = append(left, p)
		}
	}
	if len(left) == 0 {
		return ""
	}
	note = "plans root holds drafts not filed, left in place: " + strings.Join(left, ", ") +
		"; file each under its repo's folder in the plans home, or delete it"
	return note
}

// reportable is an unowned draft, or a recorded one quiet for sweepAbandonedAge.
func reportable(e os.DirEntry) bool {
	if _, recorded := plans.ReadRecordedDest(e.Name()); !recorded {
		return true
	}
	fi, err := e.Info()
	return err == nil && time.Since(fi.ModTime()) >= sweepAbandonedAge
}

// firstSighting records name as reported and says whether this is the first time.
func firstSighting(name string) bool {
	marker := filepath.Join(paths.StateDir(), "plan-sweep-seen", seenMarker(name))
	if os.MkdirAll(filepath.Dir(marker), 0o700) != nil {
		return false
	}
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // only the creator reports
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// seenMarker is the marker name for the root file name as it is now: "<name>-<mtime>".
func seenMarker(name string) string {
	if fi, err := os.Stat(filepath.Join(plansRoot(), name)); err == nil {
		return fmt.Sprintf("%s-%d", name, fi.ModTime().UnixNano())
	}
	return name
}

// pruneSeen drops every marker that is not a live file's current marker, so an edited draft keeps one.
func pruneSeen(live map[string]bool) {
	dir := filepath.Join(paths.StateDir(), "plan-sweep-seen")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !live[e.Name()] {
			_ = os.Remove(filepath.Join(dir, e.Name()))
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
	if len(bytes.TrimSpace(content)) == 0 {
		return "", nil // nothing to file: keep the draft and claim nothing
	}
	base := filepath.Base(path)
	template := len(missingTemplate(string(content))) == 0
	title := draftTitle(base, content)
	dest, err := fileTarget(in, path, content, template, title, stderr)
	if err != nil {
		return "", err
	}
	cur, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("could not re-read %s before removing it: %w", path, err)
	}
	if err == nil && !bytes.Equal(cur, content) {
		if dest != "" {
			_ = plans.RecordDest(base, dest)
		}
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
	return note, nil
}

// fileTarget writes the draft to its dated file and returns it; "" means nothing needed writing.
func fileTarget(in *core.Input, path string, content []byte, template bool, title string, stderr io.Writer) (string, error) {
	dest, recorded := plans.ReadRecordedDest(filepath.Base(path))
	switch {
	case !recorded && alreadyFiled(planHome(in, in.CWD), content, template):
		return "", nil
	case recorded:
		if err := writeMirroredDraft(in, path, content); err != nil {
			return "", err
		}
		if !fileHolds(dest, content, template) {
			return "", fmt.Errorf("could not verify %s holds %s", dest, path)
		}
		return dest, nil
	}
	dest, _ = planDestination(in, title, content, false) // it reuses the last name when all are taken
	if dest == "" {
		return "", fmt.Errorf("no dated plan name for %q under %s", title, planHome(in, in.CWD))
	}
	if holdsOther(dest, content) {
		return "", fmt.Errorf("every dated name for %q is taken; %s holds another plan", title, dest)
	}
	if !writeVerifiedPlan(dest, content, stderr) {
		return "", fmt.Errorf("could not file %s", path)
	}
	return dest, nil
}

// holdsOther is true when dest has content that is not content (a claim is empty).
func holdsOther(dest string, content []byte) bool {
	cur, err := os.ReadFile(dest)
	return err == nil && len(cur) > 0 && !bytes.Equal(cur, content)
}

// fileHolds is true when dest holds content (a filed plan may carry the added task list).
func fileHolds(dest string, content []byte, template bool) bool {
	got, err := os.ReadFile(dest)
	return err == nil && (bytes.Equal(got, content) || template && bytes.Equal(got, withTasks(content)))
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
