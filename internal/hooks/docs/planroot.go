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

// sweepAbandonedAge is how long a recorded draft sits quiet before the Stop sweep treats its session as gone.
var sweepAbandonedAge = 24 * time.Hour

// SweepRoot re-files abandoned drafts that have a .dest record (their owner) and names unowned root files once.
func SweepRoot(in *core.Input) (note string) {
	entries, err := os.ReadDir(plansRoot())
	if err != nil {
		return ""
	}
	var unowned []string
	for _, e := range entries {
		if p := filepath.Join(plansRoot(), e.Name()); e.Type().IsRegular() && isUndatedDraft(p) && sweepOne(in, e, p) {
			unowned = append(unowned, p)
		}
	}
	if len(unowned) == 0 {
		return ""
	}
	note = "plans root holds files with no recorded owner, left in place: " + strings.Join(unowned, ", ") +
		"; move each to its repo's plans folder or run `claude-code plan rehome`"
	fmt.Fprintln(os.Stderr, "plan-sweep: "+note)
	return note
}

// sweepOne files an abandoned recorded draft; it reports a draft with no owner not yet reported.
func sweepOne(in *core.Input, e os.DirEntry, p string) (newlyUnowned bool) {
	if _, recorded := plans.ReadRecordedDest(e.Name()); !recorded {
		return firstSighting(e.Name())
	}
	fi, err := e.Info()
	content, rerr := os.ReadFile(p)
	if err != nil || rerr != nil || time.Since(fi.ModTime()) < sweepAbandonedAge {
		return false
	}
	if _, err := fileRootDraft(in, p, content, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "plan-sweep: %v\n", err)
	}
	return false
}

// firstSighting records name as reported and says whether this is the first time.
func firstSighting(name string) bool {
	marker := filepath.Join(paths.StateDir(), "plan-sweep-seen", name)
	if _, err := os.Stat(marker); err == nil {
		return false
	}
	if os.MkdirAll(filepath.Dir(marker), 0o700) != nil {
		return false
	}
	return os.WriteFile(marker, nil, 0o600) == nil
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
