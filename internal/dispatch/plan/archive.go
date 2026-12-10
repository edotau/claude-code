package plan

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// ArchiveDirName is the subdirectory under a plans root holding completely ticked-off plans.
const ArchiveDirName = "archive"

// ArchiveEntry records one completed plan archived (or eligible under dry-run).
type ArchiveEntry struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Done     int    `json:"done"`
	Archived bool   `json:"archived"`
}

// IsCompletelyTicked reports whether src has at least one task/checkbox and zero open or in-progress items.
func IsCompletelyTicked(src []byte) (int, bool) {
	openBoxes, doneBoxes, _ := tally(string(src))
	if openBoxes > 0 {
		return doneBoxes, false
	}
	doc, err := Parse("plan.md", src)
	if err != nil {
		// A plan the task parser rejects (an old attribute, two YAML documents) is still done when every box is ticked.
		return doneBoxes, doneBoxes > 0
	}
	if len(doc.Tasks) > 0 {
		doneTasks := 0
		for _, t := range doc.Tasks {
			st := NormalizeStatus(t.Status)
			if st != status.WorkPassed && st != status.WorkCanceled {
				return doneTasks, false
			}
			doneTasks++
		}
		return max(doneTasks, doneBoxes), true
	}
	return doneBoxes, doneBoxes > 0
}

// tally counts the task checkboxes outside fenced blocks; next is the first open one's line.
func tally(raw string) (open, done int, next string) {
	walk(strings.SplitSeq(unix(raw), "\n"), func(_ int, line string, fenced bool) {
		m := checkbox.FindStringSubmatch(line)
		switch {
		case fenced || len(m) == 0:
		case strings.EqualFold(m[2], "x"):
			done++
		default:
			if open++; next == "" {
				next = strings.TrimSpace(line)
			}
		}
	})
	return open, done, next
}

// planFiles lists the top-level plans of dir in name order, which is date order; README.md is the index, not a plan.
func planFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read plans dir: %w", err)
	}
	var out []string
	for _, entry := range entries {
		if name := entry.Name(); !entry.IsDir() && name != "README.md" && filepath.Ext(name) == ".md" {
			out = append(out, filepath.Join(dir, name))
		}
	}
	return out, nil
}

// ArchiveFile moves a plan file into <dir>/archive/<base>; a file already under archive/ is left in place.
func ArchiveFile(path string) (string, error) {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	if filepath.Base(dir) == ArchiveDirName {
		return clean, nil
	}
	archiveDir := filepath.Join(dir, ArchiveDirName)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return "", fmt.Errorf("create plan archive dir: %w", err)
	}
	dest, err := uniqueArchiveDest(archiveDir, filepath.Base(clean))
	if err != nil {
		return "", err
	}
	if err := os.Rename(clean, dest); err != nil {
		return "", fmt.Errorf("archive plan %q: %w", clean, err)
	}
	name, archived := filepath.Base(clean), filepath.Join(ArchiveDirName, filepath.Base(dest))
	if err := repointIndex(dir, name, archived); err != nil {
		return dest, err
	}
	return dest, repointLinks(dir, name, dest)
}

// planLink is a relative Markdown link to a .md file, with an optional fragment.
var planLink = regexp.MustCompile(`\]\(([^)#\s:]+\.md)(#[^)]*)?\)`)

// repointLinks keeps links whole across the move: siblings and archived plans that cite name, and name's own links.
func repointLinks(dir, name, dest string) error {
	archiveDir := filepath.Dir(dest)
	moved := filepath.Base(dest)
	for _, folder := range []string{dir, archiveDir} {
		files, err := filepath.Glob(filepath.Join(folder, "*.md"))
		if err != nil {
			return err
		}
		for _, file := range files {
			if err := rewriteLinks(file, func(target string) string {
				switch {
				case file == dest:
					return fromArchive(dir, archiveDir, target)
				case folder == dir && path.Clean(target) == name: // "./name" is the same sibling
					return ArchiveDirName + "/" + moved
				case folder == archiveDir && path.Clean(target) == "../"+name:
					return moved
				}
				return target
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// fromArchive rebases one link of a plan now in the archive; the target it had from its old directory wins.
func fromArchive(dir, archiveDir, target string) string {
	if rest, ok := strings.CutPrefix(target, ArchiveDirName+"/"); ok {
		return rest
	}
	if _, err := os.Stat(filepath.Join(dir, target)); err != nil {
		return target // nothing there before the move: a plan archived beside this one, or a link already broken
	}
	rel, err := filepath.Rel(archiveDir, filepath.Join(dir, target))
	if err != nil {
		return target
	}
	return filepath.ToSlash(rel)
}

// rewriteLinks maps every relative .md link target in file through to and writes the file only when one changed.
func rewriteLinks(file string, to func(target string) string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read plan for link repair: %w", err)
	}
	next := proseOnly(string(raw), func(prose string) string {
		return planLink.ReplaceAllStringFunc(prose, func(link string) string {
			m := planLink.FindStringSubmatch(link)
			return "](" + to(m[1]) + m[2] + ")"
		})
	})
	if next == string(raw) {
		return nil
	}
	return fsx.WriteAtomic(file, []byte(next), 0o644)
}

// inlineCode is a code span; a link written inside one is an example, not a link.
var inlineCode = regexp.MustCompile("`[^`\n]*`")

// proseOnly applies edit to the Markdown outside fenced blocks and code spans and returns the text put back together.
func proseOnly(src string, edit func(string) string) string {
	var out strings.Builder
	walk(strings.SplitAfterSeq(src, "\n"), func(_ int, line string, fenced bool) {
		if fenced {
			out.WriteString(line)
			return
		}
		last := 0
		for _, span := range inlineCode.FindAllStringIndex(line, -1) {
			out.WriteString(edit(line[last:span[0]]))
			out.WriteString(line[span[0]:span[1]])
			last = span[1]
		}
		out.WriteString(edit(line[last:]))
	})
	return out.String()
}

// repointIndex rewrites the README row of an archived plan, so the index never lists a file that has moved.
func repointIndex(dir, name, archived string) error {
	index := filepath.Join(dir, "README.md")
	raw, err := os.ReadFile(index)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read plan index: %w", err)
	}
	archived = filepath.ToSlash(archived)
	next := strings.ReplaceAll(string(raw), "["+name+"]("+name+")", "["+archived+"]("+archived+")")
	if next == string(raw) {
		return nil
	}
	return fsx.WriteAtomic(index, []byte(next), 0o644)
}

// ArchiveSingle archives one named plan when no task is open: a record with no task boxes moves because it was named.
func ArchiveSingle(path string, dryRun bool) (ArchiveEntry, bool, error) {
	clean := filepath.Clean(path)
	raw, err := os.ReadFile(clean)
	if err != nil {
		return ArchiveEntry{}, false, err
	}
	done, complete := IsCompletelyTicked(raw)
	if open, ticked, _ := tally(string(raw)); !complete && open+ticked > 0 {
		return ArchiveEntry{}, false, nil
	}
	entry, err := archive(clean, done, dryRun)
	return entry, err == nil, err
}

// archive moves one plan, or under dryRun names where it would go.
func archive(src string, done int, dryRun bool) (ArchiveEntry, error) {
	dest, err := uniqueArchiveDest(filepath.Join(filepath.Dir(src), ArchiveDirName), filepath.Base(src))
	if err == nil && !dryRun {
		dest, err = ArchiveFile(src)
	}
	if err != nil {
		return ArchiveEntry{}, err
	}
	return ArchiveEntry{From: src, To: dest, Done: done, Archived: !dryRun}, nil
}

func uniqueArchiveDest(dir, name string) (string, error) {
	dest := filepath.Join(dir, name)
	_, err := os.Stat(dest)
	if os.IsNotExist(err) {
		return dest, nil
	}
	if err != nil {
		return "", fmt.Errorf("stat archive destination %q: %w", dest, err)
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		_, err := os.Stat(cand)
		if os.IsNotExist(err) {
			return cand, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat archive destination %q: %w", cand, err)
		}
	}
}

// ArchiveIfComplete archives path when every task/checkbox is ticked off.
func ArchiveIfComplete(path string) (string, bool, error) {
	clean := filepath.Clean(path)
	if filepath.Base(filepath.Dir(clean)) == ArchiveDirName {
		return clean, false, nil
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return "", false, err
	}
	if _, complete := IsCompletelyTicked(raw); !complete {
		return "", false, nil
	}
	dest, err := ArchiveFile(clean)
	if err != nil {
		return "", false, err
	}
	return dest, true, nil
}

// ArchiveCompleted scans top-level plan files in plansDir and archives every completely ticked-off plan.
func ArchiveCompleted(plansDir string, dryRun bool) ([]ArchiveEntry, error) {
	files, err := planFiles(plansDir)
	if err != nil {
		return nil, err
	}
	var out []ArchiveEntry
	for _, src := range files {
		raw, err := os.ReadFile(src)
		if err != nil {
			return out, err
		}
		done, complete := IsCompletelyTicked(raw)
		if !complete {
			continue
		}
		entry, err := archive(src, done, dryRun)
		if err != nil {
			return out, err
		}
		out = append(out, entry)
	}
	return out, nil
}

// Outstanding is one active plan that still has open tasks; Next is its first open task line.
type Outstanding struct {
	Path string `json:"path"`
	Open int    `json:"open"`
	Done int    `json:"done"`
	Next string `json:"next,omitempty"`
	// Problem is why `plan ready` and `plan tick` cannot read the plan; its boxes are then edited by hand.
	Problem string `json:"problem,omitempty"`
}

// Backlog lists the top-level plans in plansDir with an open checkbox, in name order, which is date order.
func Backlog(plansDir string) ([]Outstanding, error) {
	files, err := planFiles(plansDir)
	if err != nil {
		return nil, err
	}
	var out []Outstanding
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			return out, err
		}
		row := Outstanding{Path: path}
		if row.Open, row.Done, row.Next = tally(string(raw)); row.Open == 0 {
			continue
		}
		if _, err := Parse(path, raw); err != nil {
			row.Problem = err.Error()
		}
		out = append(out, row)
	}
	return out, nil
}
