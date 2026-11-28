package worktree

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// ReadQueueForReport avoids the migration performed by LandQueueFile.
func ReadQueueForReport(main string) ([]QueuedLane, error) {
	dir := filepath.Join(paths.StateDir(), "worktree")
	file := filepath.Join(dir, "land-queue.json")
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		file = filepath.Join(dir, "merge-queue.json")
	} else if err != nil {
		return nil, err
	}
	q, err := readQueue(file)
	if err != nil {
		return nil, err
	}
	var rows []QueuedLane
	for _, lane := range q.Lanes {
		if main == "" || paths.SamePath(lane.Repo, main) {
			rows = append(rows, lane)
		}
	}
	return rows, nil
}
