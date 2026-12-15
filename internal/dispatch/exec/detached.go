package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

const (
	// maxTrackedDetached caps finished entries retained in daemon memory; active runs are never evicted.
	maxTrackedDetached   = 256
	detachedRecordWait   = 2 * time.Second
	detachedCancelGrace  = 10 * time.Second
	detachedFallbackPoll = 250 * time.Millisecond
)

type detachedEntry struct {
	info  daemon.DetachedInfo
	owner string // the host session that started it
	cmd   *exec.Cmd
	done  chan struct{}
}

// DetachedManager supervises daemon-owned background dispatches and wakes Wait callers without disk polling.
type DetachedManager struct {
	exe     string
	dir     string
	onEnd   func(owner string, run daemon.DetachedInfo) // told of each run's end; nil tells no one
	mu      sync.Mutex
	entries map[ids.DispatchID]*detachedEntry
}

var _ daemon.DispatchManager = (*DetachedManager)(nil)

// NewDetachedManager returns a manager spawning exe and storing records under dir.
func NewDetachedManager(exe, dir string) *DetachedManager {
	return &DetachedManager{exe: exe, dir: dir, entries: make(map[ids.DispatchID]*detachedEntry)}
}

// OnEnd sets who is told when a run ends, with the host session that started it.
func (m *DetachedManager) OnEnd(tell func(owner string, run daemon.DetachedInfo)) *DetachedManager {
	m.onEnd = tell
	return m
}

// Start spawns a detached child dispatch, tracks it until exit, and waits briefly for <id>.json to appear.
func (m *DetachedManager) Start(ctx context.Context, req daemon.DetachedStart) (daemon.DetachedInfo, error) {
	if !req.ID.IsValid() || len(req.Args) == 0 {
		return daemon.DetachedInfo{}, errors.New("detached: valid dispatch id and args are required")
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return daemon.DetachedInfo{}, fmt.Errorf("detached: mkdir: %w", err)
	}
	logPath := filepath.Join(m.dir, string(req.ID)+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return daemon.DetachedInfo{}, fmt.Errorf("detached: open log: %w", err)
	}
	cmd := exec.Command(m.exe, req.Args...)
	cmd.Dir = req.Workdir
	cmd.Stdin = strings.NewReader(req.Task)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = detachedChildEnv(req)
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return daemon.DetachedInfo{}, fmt.Errorf("detached: start: %w", err)
	}
	entry := &detachedEntry{
		info: daemon.DetachedInfo{
			ID: req.ID, Agent: req.Agent, Model: req.Model, Status: status.DispatchRunning,
			PID: cmd.Process.Pid, LogPath: logPath, RecordPath: m.recordPath(req.ID), StartedAt: time.Now().UTC(),
		},
		owner: req.Owner,
		cmd:   cmd,
		done:  make(chan struct{}),
	}
	initial := entry.info
	m.mu.Lock()
	m.entries[req.ID] = entry
	m.mu.Unlock()
	go m.watch(entry, logFile)
	m.waitForRecord(ctx, entry)
	return m.entryInfo(req.ID, initial), nil
}

func detachedChildEnv(req daemon.DetachedStart) []string {
	env := append([]string(nil), os.Environ()...)
	env = setEnv(env, DetachedEnv, "1")
	if req.Owner != "" {
		env = setEnv(env, "CLAUDE_CODE_SESSION_ID", req.Owner)
	}
	if req.Parent != "" {
		env = setEnv(env, subagents.DispatchIDEnv, string(req.Parent))
	}
	return env
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func (m *DetachedManager) watch(entry *detachedEntry, logFile *os.File) {
	waitErr := entry.cmd.Wait()
	_ = logFile.Close()
	rec, _ := readRecordFile(entry.info.RecordPath)
	now := time.Now().UTC()
	st, errMsg := settleExitedRecord(entry.info.RecordPath, rec, waitErr)
	m.mu.Lock()
	entry.info.Status = st
	entry.info.DoneAt = now
	entry.info.Error = errMsg
	ended := entry.info
	m.pruneLocked()
	m.mu.Unlock()
	if m.onEnd != nil {
		m.onEnd(entry.owner, ended)
	}
	close(entry.done)
}

// settleExitedRecord ensures a crashed child never stays running on disk until a manual --reap.
func settleExitedRecord(path string, rec *subagents.Dispatch, waitErr error) (status.DispatchStatus, string) {
	if rec != nil && rec.Status.Terminal() {
		return rec.Status, rec.Error
	}
	errMsg := "detached process exited before writing a terminal record"
	if waitErr != nil {
		errMsg = waitErr.Error()
	}
	st := status.DispatchLost
	if waitErr == nil && rec != nil {
		st = status.DispatchOK
		errMsg = ""
	}
	if rec != nil {
		rec.Status = st
		if rec.Error == "" {
			rec.Error = errMsg
		}
		if data, err := json.MarshalIndent(rec, "", "  "); err == nil {
			_ = fsx.WriteAtomicNoSync(path, data, 0o600)
		}
	}
	return st, errMsg
}

func (m *DetachedManager) waitForRecord(ctx context.Context, entry *detachedEntry) {
	deadline := time.NewTimer(detachedRecordWait)
	defer deadline.Stop()
	delay := time.Millisecond
	wait := time.NewTimer(delay)
	defer wait.Stop()
	for {
		if _, err := os.Stat(entry.info.RecordPath); err == nil {
			return
		}
		select {
		case <-entry.done:
			return
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-wait.C:
			delay = min(delay*2, 25*time.Millisecond)
			wait.Reset(delay)
		}
	}
}

// Get returns the current snapshot from daemon state and <id>.json on disk.
func (m *DetachedManager) Get(_ context.Context, id ids.DispatchID) (daemon.DetachedSnapshot, error) {
	m.mu.Lock()
	entry := m.entries[id]
	var info daemon.DetachedInfo
	if entry != nil {
		info = entry.info
	}
	m.mu.Unlock()
	rec, err := readRecordFile(m.recordPath(id))
	if entry == nil && err != nil {
		return daemon.DetachedSnapshot{}, daemon.ErrDispatchNotFound
	}
	return buildSnapshot(id, info, rec, m.recordPath(id)), nil
}

// Wait blocks on the entry's done channel until settlement, or falls back to disk for pre-restart dispatches.
func (m *DetachedManager) Wait(ctx context.Context, id ids.DispatchID) (daemon.DetachedSnapshot, error) {
	m.mu.Lock()
	entry := m.entries[id]
	m.mu.Unlock()
	if entry != nil {
		select {
		case <-entry.done:
			return m.Get(ctx, id)
		case <-ctx.Done():
			return daemon.DetachedSnapshot{}, ctx.Err()
		}
	}
	return m.waitDisk(ctx, id)
}

func (m *DetachedManager) waitDisk(ctx context.Context, id ids.DispatchID) (daemon.DetachedSnapshot, error) {
	tick := time.NewTicker(detachedFallbackPoll)
	defer tick.Stop()
	for {
		rec, err := readRecordFile(m.recordPath(id))
		if err != nil {
			return daemon.DetachedSnapshot{}, daemon.ErrDispatchNotFound
		}
		if rec.Status != status.DispatchRunning || !proc.Alive(rec.PID, rec.PIDStart) {
			return buildSnapshot(id, daemon.DetachedInfo{}, rec, m.recordPath(id)), nil
		}
		select {
		case <-ctx.Done():
			return daemon.DetachedSnapshot{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// Cancel signals a live daemon-owned child with SIGTERM and waits briefly for its terminal snapshot.
func (m *DetachedManager) Cancel(ctx context.Context, id ids.DispatchID) (daemon.DetachedSnapshot, error) {
	m.mu.Lock()
	entry := m.entries[id]
	m.mu.Unlock()
	if entry == nil {
		return daemon.DetachedSnapshot{}, daemon.ErrDispatchNotFound
	}
	select {
	case <-entry.done:
		return m.Get(ctx, id)
	default:
	}
	if entry.cmd != nil {
		_ = proc.TerminateProcess(entry.cmd.Process)
	}
	waitCtx, cancel := context.WithTimeout(ctx, detachedCancelGrace)
	defer cancel()
	select {
	case <-entry.done:
	case <-waitCtx.Done():
	}
	return m.Get(ctx, id)
}

// List returns daemon-tracked active and recently finished dispatches, newest first.
func (m *DetachedManager) List(_ context.Context) ([]daemon.DetachedInfo, error) {
	m.mu.Lock()
	out := make([]daemon.DetachedInfo, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, e.info)
	}
	m.mu.Unlock()
	slices.SortFunc(out, func(a, b daemon.DetachedInfo) int {
		if a.StartedAt.Equal(b.StartedAt) {
			return strings.Compare(string(b.ID), string(a.ID))
		}
		if a.StartedAt.After(b.StartedAt) {
			return -1
		}
		return 1
	})
	return out, nil
}

// Active reports how many daemon-owned dispatches are currently running.
func (m *DetachedManager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.entries {
		if e.info.Status == status.DispatchRunning {
			n++
		}
	}
	return n
}

// Stream replays and follows <id>.events.jsonl as JSONL; if settled with no events file, emits <id>.json's Answer.
func (m *DetachedManager) Stream(ctx context.Context, id ids.DispatchID, onLine func(line []byte) error) error {
	m.mu.Lock()
	entry := m.entries[id]
	m.mu.Unlock()
	evPath := filepath.Join(m.dir, string(id)+".events.jsonl")
	rec, recErr := readRecordFile(m.recordPath(id))
	if entry == nil && recErr != nil {
		if _, err := os.Stat(evPath); err != nil {
			return daemon.ErrDispatchNotFound
		}
	}
	if _, err := os.Stat(evPath); errors.Is(err, os.ErrNotExist) && entry == nil && rec != nil && rec.Status.Terminal() {
		return emitRecordFallback(rec, onLine)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if entry != nil {
		go m.cancelAfterDone(streamCtx, cancel, entry.done)
	}
	follow := entry != nil || (rec != nil && rec.Status == status.DispatchRunning)
	es := TailEvents(streamCtx, evPath, TailOptions{Follow: follow})
	emitted, err := forwardEventStream(es, onLine)
	if err != nil {
		return err
	}
	if !emitted {
		if latest, rerr := readRecordFile(m.recordPath(id)); rerr == nil && latest.Status.Terminal() {
			return emitRecordFallback(latest, onLine)
		}
	}
	if err := es.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (m *DetachedManager) cancelAfterDone(ctx context.Context, cancel context.CancelFunc, done <-chan struct{}) {
	select {
	case <-done:
		time.Sleep(2 * defaultTailPoll) // let the tailer flush final lines written right before process exit
		cancel()
	case <-ctx.Done():
	}
}

func forwardEventStream(es *EventStream, onLine func([]byte) error) (bool, error) {
	emitted := false
	for env := range es.Chunks() {
		raw, err := json.Marshal(env)
		if err != nil {
			return emitted, err
		}
		if err := onLine(raw); err != nil {
			es.Cancel()
			return emitted, err
		}
		emitted = true
	}
	return emitted, nil
}

func emitRecordFallback(rec *subagents.Dispatch, onLine func([]byte) error) error {
	text := rec.Answer
	if text == "" {
		text = rec.PartialOutput
	}
	if text != "" {
		raw, err := json.Marshal(event.StreamEnvelope{
			Schema:    event.StreamSchema,
			Trace:     rec.Trace,
			StreamMsg: subagents.StreamMsg{Timestamp: rec.Time, Kind: subagents.StreamText, Text: text},
		})
		if err != nil {
			return err
		}
		if err := onLine(raw); err != nil {
			return err
		}
	}
	doneRaw, err := json.Marshal(event.StreamEnvelope{
		Schema:    event.StreamSchema,
		Trace:     rec.Trace,
		StreamMsg: subagents.StreamMsg{Timestamp: time.Now().UTC(), Kind: subagents.StreamDone},
		Result: &subagents.Envelope{
			Evidence: rec.Evidence,
			Schema:   event.StreamSchema, Trace: rec.Trace, Status: rec.Status,
			ErrorKind: rec.ErrorKind, Error: rec.Error, Route: rec.Route, Answer: rec.Answer, PartialOutput: rec.PartialOutput,
			FirstTokenMS: rec.FirstTokenMS, DurationMS: rec.DurationMS,
		},
	})
	if err != nil {
		return err
	}
	return onLine(doneRaw)
}

func (m *DetachedManager) recordPath(id ids.DispatchID) string {
	return filepath.Join(m.dir, string(id)+".json")
}

func (m *DetachedManager) entryInfo(id ids.DispatchID, fallback daemon.DetachedInfo) daemon.DetachedInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[id]; ok {
		return e.info
	}
	return fallback
}

func (m *DetachedManager) pruneLocked() {
	var finished []*detachedEntry
	for _, e := range m.entries {
		if e.info.Status != status.DispatchRunning {
			finished = append(finished, e)
		}
	}
	if len(finished) <= maxTrackedDetached {
		return
	}
	slices.SortFunc(finished, func(a, b *detachedEntry) int {
		if a.info.DoneAt.Before(b.info.DoneAt) {
			return -1
		}
		if a.info.DoneAt.After(b.info.DoneAt) {
			return 1
		}
		return 0
	})
	for _, e := range finished[:len(finished)-maxTrackedDetached] {
		delete(m.entries, e.info.ID)
	}
}

func readRecordFile(path string) (*subagents.Dispatch, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec subagents.Dispatch
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func buildSnapshot(id ids.DispatchID, info daemon.DetachedInfo, rec *subagents.Dispatch, recPath string) daemon.DetachedSnapshot {
	if info.ID == "" {
		info.ID = id
		info.RecordPath = recPath
	}
	if rec != nil {
		if info.Agent == "" {
			info.Agent = rec.Route.Agent
		}
		if info.Model == "" {
			info.Model = rec.Route.Model
		}
		if info.Status == "" || rec.Status.Terminal() {
			info.Status = rec.Status
		}
		if info.PID == 0 {
			info.PID = rec.PID
		}
		if info.Error == "" {
			info.Error = rec.Error
		}
	}
	return daemon.DetachedSnapshot{Info: info, Dispatch: rec}
}
