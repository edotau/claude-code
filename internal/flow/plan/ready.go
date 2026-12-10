package plan

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Discovery retains the single plan resolver's snapshot, including explicit, environment and vault overrides.
type Discovery struct{ Paths paths.PlansPaths }

func NewDiscovery(repo, plans, drafts string, vaultEnv map[string]string) Discovery {
	return Discovery{Paths: paths.ResolvePlans(repo, plans, drafts, vaultEnv)}
}

// Discover returns sorted Markdown plan paths; absent plan roots are empty, other I/O errors are reported.
func (d Discovery) Discover(includeDrafts bool) ([]string, error) {
	roots := []string{d.Paths.Plans}
	if includeDrafts {
		roots = append(roots, d.Paths.Drafts)
	}
	found := map[string]bool{}
	for _, root := range roots {
		err := discoverRoot(root, found)
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(found))
	for path := range found {
		out = append(out, path)
	}
	sort.Strings(out)
	return out, nil
}

func discoverRoot(root string, found map[string]bool) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ArchiveDirName {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".md") && entry.Name() != "README.md" {
			found[path] = true
		}
		return nil
	})
}

// Ready preserves declaration order; canceled dependencies never count as completed work.
func Ready(doc PlanDoc) []Task {
	done := map[ids.OrderKey]bool{}
	for _, task := range doc.Tasks {
		done[task.ID] = NormalizeStatus(task.Status) == status.WorkPassed
	}
	var ready []Task
	for _, task := range doc.Tasks {
		if NormalizeStatus(task.Status) != status.WorkPending || task.Hold != "" || task.Manual || task.Inline {
			continue
		}
		if taskReady(task, done, doc.Gates) {
			ready = append(ready, task)
		}
	}
	return ready
}

func taskReady(t Task, done map[ids.OrderKey]bool, gates map[ids.GateKey]status.GateStatus) bool {
	for _, dep := range Dependencies(t) {
		if !done[dep] {
			return false
		}
	}
	for _, gate := range t.Gates {
		if gates[gate] != status.GateAnswered && gates[gate] != status.GateDropped {
			return false
		}
	}
	return true
}

// Dependencies are the tasks t waits on: its `after` list, then its `blocked_by` list.
func Dependencies(t Task) []ids.OrderKey {
	out := append([]ids.OrderKey(nil), t.After...)
	return append(out, t.BlockedBy...)
}
