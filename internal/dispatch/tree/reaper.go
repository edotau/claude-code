package tree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

type Change struct {
	ID     ids.DispatchID        `json:"id"`
	Trace  subagents.Trace       `json:"trace"`
	From   status.DispatchStatus `json:"from"`
	To     status.DispatchStatus `json:"to"`
	Reason string                `json:"reason"`
}

type ReapResult struct {
	Changed []Change `json:"changed"`
	Issues  []Issue  `json:"issues,omitempty"`
}

type Reaper struct {
	reader *Reader
}

func NewReaper(dir string) *Reaper {
	return &Reaper{reader: NewReader(dir)}
}

// Reap never waits for a writer lock or signals a process; callers decide how to act on owning-step changes.
func (r *Reaper) Reap() ReapResult {
	read := r.reader.Read()
	result := ReapResult{Changed: []Change{}, Issues: read.Issues}
	for _, record := range read.Records {
		if record.Dispatch == nil {
			result.Issues = append(result.Issues, Issue{File: record.File, Reason: record.Error})
			continue
		}
		d := record.Dispatch
		if d.Status != status.DispatchRunning {
			continue
		}
		if d.PID <= 0 || d.PIDStart == "" {
			result.Issues = append(result.Issues, Issue{File: record.File, Reason: "process identity is incomplete"})
			continue
		}
		if proc.Alive(d.PID, d.PIDStart) {
			continue
		}
		change, err := reapRecord(record)
		if change != nil {
			result.Changed = append(result.Changed, *change)
		}
		if err != nil {
			result.Issues = append(result.Issues, Issue{File: record.File, Reason: err.Error()})
		}
	}
	return result
}

// <record>.lock serializes concurrent sweeps; the record names its only writer, which is dead when a sweep gets here.
func reapRecord(record Record) (change *Change, err error) {
	lock, err := tryRecordLock(record.File + ".lock")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	info, err := os.Lstat(record.File)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular dispatch record")
	}
	current, raw, err := loadDispatch(record.File)
	if err != nil {
		return nil, err
	}
	if current.Status != status.DispatchRunning {
		return nil, nil
	}
	if current.PID != record.Dispatch.PID || current.PIDStart != record.Dispatch.PIDStart {
		return nil, errors.New("process identity changed during sweep; retry on next pass")
	}
	if err := writeLost(record.File, raw, info); err != nil {
		return nil, err
	}
	return &Change{ID: current.ID, Trace: current.Trace, From: status.DispatchRunning,
		To: status.DispatchLost, Reason: "process is dead or its PID start token changed"}, nil
}

// Editing only status keeps unknown record fields and partial output intact for future readers.
func writeLost(path string, raw []byte, info os.FileInfo) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("decode record fields: %w", err)
	}
	fields["status"] = json.RawMessage(`"lost"`)
	data, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode lost record: %w", err)
	}
	if err := unchanged(path, info); err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(data, '\n'), info.Mode().Perm())
}
