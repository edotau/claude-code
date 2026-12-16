package desktop

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// ApplyOptions sets the backup directory and an optional Verify check that must not call Apply or Revert.
type ApplyOptions struct {
	BackupsDirectory string
	Verify           func(View) error
}

// Backup names a private on-disk recovery record, including the original path, presence and permissions.
type Backup struct {
	Path string `json:"path"`
}

// transactions serializes this package's writes; callers must serialize other processes editing the same file.
var transactions sync.Mutex

// Apply rejects stale snapshots, then backs up before replacing; a returned backup remains usable after failure.
func Apply(plan ChangePlan, options ApplyOptions) (Backup, error) {
	transactions.Lock()
	defer transactions.Unlock()
	if plan.path == "" || len(plan.after) == 0 {
		return Backup{}, errors.New("desktop: invalid plan")
	}
	current, err := load(plan.path)
	if err != nil {
		return Backup{}, err
	}
	if !sameSnapshot(current, plan.before) {
		return Backup{}, errors.New("desktop: config changed since planning; plan again")
	}
	backup, err := saveBackup(plan.path, current, options.BackupsDirectory)
	if err != nil {
		return Backup{}, err
	}
	if err := writeAndVerify(plan, options); err != nil {
		restoreErr := revert(backup)
		if restoreErr != nil {
			return backup, errors.Join(err, fmt.Errorf("desktop: rollback failed: %w", restoreErr))
		}
		return backup, err
	}
	return backup, nil
}

func writeAndVerify(plan ChangePlan, options ApplyOptions) error {
	if err := fsx.WriteAtomic(plan.path, plan.after, plan.before.mode); err != nil {
		return err
	}
	current, err := load(plan.path)
	if err != nil {
		return err
	}
	doc, err := decode(current.data)
	if err != nil {
		return err
	}
	if !current.exists || !bytes.Equal(current.data, plan.after) || current.mode != plan.before.mode {
		return errors.New("desktop: written config does not match the plan")
	}
	if options.Verify == nil {
		return nil
	}
	view, err := doc.view()
	if err != nil {
		return err
	}
	return options.Verify(view)
}

func sameSnapshot(a, b snapshot) bool {
	return a.exists == b.exists && a.mode == b.mode && bytes.Equal(a.data, b.data)
}
