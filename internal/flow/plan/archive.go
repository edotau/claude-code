package plan

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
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
	openBoxes, doneBoxes := countCheckboxes(string(src))
	if openBoxes > 0 {
		return doneBoxes, false
	}
	doc, err := Parse("plan.md", src)
	if err == nil && len(doc.Tasks) > 0 {
		doneTasks := 0
		for _, t := range doc.Tasks {
			st := normalizeStatus(t.Status)
			if st != status.WorkPassed && st != status.WorkCanceled {
				return doneTasks, false
			}
			doneTasks++
		}
		return max(doneTasks, doneBoxes), true
	}
	return doneBoxes, doneBoxes > 0
}

func countCheckboxes(raw string) (open, done int) {
	inFence := false
	for line := range strings.SplitSeq(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		m := checkbox.FindStringSubmatch(line)
		if len(m) == 0 {
			continue
		}
		if strings.EqualFold(m[2], "x") {
			done++
		} else {
			open++
		}
	}
	return open, done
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
	dest := uniqueArchiveDest(archiveDir, filepath.Base(clean))
	if err := os.Rename(clean, dest); err != nil {
		return "", fmt.Errorf("archive plan %q: %w", clean, err)
	}
	return dest, nil
}

func uniqueArchiveDest(dir, name string) string {
	dest := filepath.Join(dir, name)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		return dest
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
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
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		return nil, fmt.Errorf("read plans dir: %w", err)
	}
	var out []ArchiveEntry
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "README.md" || filepath.Ext(name) != ".md" {
			continue
		}
		src := filepath.Join(plansDir, name)
		raw, err := os.ReadFile(src)
		if err != nil {
			return out, err
		}
		done, complete := IsCompletelyTicked(raw)
		if !complete {
			continue
		}
		dest := filepath.Join(plansDir, ArchiveDirName, name)
		if !dryRun {
			dest, err = ArchiveFile(src)
			if err != nil {
				return out, err
			}
		}
		out = append(out, ArchiveEntry{From: src, To: dest, Done: done, Archived: !dryRun})
	}
	return out, nil
}
