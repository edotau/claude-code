package codemode

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	maxDetachedFutures = 16
	futureTTL          = 10 * time.Minute
	futurePollInterval = 40 * time.Millisecond
)

type goroutineFuture struct {
	id        string
	done      chan struct{}
	res       GoroutinesResult
	err       error
	createdAt time.Time
}

type persistedFuture struct {
	Schema    int              `json:"schema"`
	ID        string           `json:"id"`
	PID       int              `json:"pid,omitempty"`
	Start     string           `json:"start,omitempty"`
	CreatedAt int64            `json:"created_at"`
	Done      bool             `json:"done"`
	Result    GoroutinesResult `json:"result"`
	Error     string           `json:"error,omitempty"`
}

func futuresDir() string {
	return filepath.Join(paths.StateDir(), "codemode", "futures")
}

func futureStatePath(id string) string {
	return filepath.Join(futuresDir(), sanitizeFutureID(id)+".json")
}

func futureReqPath(id string) string {
	return filepath.Join(futuresDir(), sanitizeFutureID(id)+".req.json")
}

func futureLockPath(id string) string {
	return filepath.Join(futuresDir(), sanitizeFutureID(id)+".lock")
}

func sanitizeFutureID(id string) string {
	clean := strings.TrimSpace(id)
	return filepath.Base(strings.ReplaceAll(clean, "..", ""))
}

func newFutureID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("fut-%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func (h *Hub) startDetachedGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	if err := h.validateGoroutinesRequest(req); err != nil {
		return GoroutinesResult{}, err
	}
	req.Detach = false
	req.Cwd = effectiveCwd(req.Cwd)
	timeout := detachedTimeout(req.TimeoutMS)
	baseCtx := h.bgCtx
	if baseCtx == nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	now := time.Now()
	id := newFutureID()
	fut := &goroutineFuture{id: id, done: make(chan struct{}), createdAt: now}
	h.mu.Lock()
	if h.futures == nil {
		h.futures = make(map[string]*goroutineFuture)
	}
	h.pruneExpiredFuturesLocked(now)
	h.futures[id] = fut
	h.mu.Unlock()
	prunePersistedFutures(now)
	initRec := persistedFuture{
		Schema: ScriptSchema, ID: id, PID: os.Getpid(), Start: currentProcStart(), CreatedAt: now.UnixMilli(),
		Result: GoroutinesResult{Schema: ScriptSchema, Status: status.WorkRunning, FutureID: id, Description: strings.TrimSpace(req.Description)},
	}
	_ = writePersistedFuture(initRec)
	h.bgWG.Add(1)
	go h.runDetachedFuture(baseCtx, timeout, fut, req, initRec)
	return initRec.Result, nil
}

func (h *Hub) runDetachedFuture(
	baseCtx context.Context, timeout time.Duration, fut *goroutineFuture, req GoroutinesRequest, initRec persistedFuture,
) {
	defer h.bgWG.Done()
	runCtx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()
	res, err := h.PreviewGoroutines(runCtx, req)
	res.FutureID = fut.id
	fut.res, fut.err = res, err
	initRec.Done = true
	initRec.Result = res
	if err != nil {
		initRec.Error = err.Error()
	}
	_ = writePersistedFuture(initRec)
	close(fut.done)
}

func (h *Hub) validateGoroutinesRequest(req GoroutinesRequest) error {
	if len(req.Tasks) == 0 {
		return errors.New("goroutines request requires at least one task")
	}
	if _, err := parseGoroutinesPolicy(req.Policy); err != nil {
		return err
	}
	_, _, _, err := h.buildGoroutineTasks(effectiveCwd(req.Cwd), req.Tasks)
	return err
}

func detachedTimeout(timeoutMS int) time.Duration {
	if timeoutMS > 0 {
		return min(time.Duration(timeoutMS)*time.Millisecond, scriptMaxTimeout)
	}
	return scriptMaxTimeout
}

// PrepareDetachedCLI validates req and persists its request and initial state for a detached CLI worker process.
func PrepareDetachedCLI(req GoroutinesRequest, hub *Hub) (string, string, GoroutinesResult, error) {
	if err := hub.validateGoroutinesRequest(req); err != nil {
		return "", "", GoroutinesResult{}, err
	}
	req.Detach = false
	req.Cwd = effectiveCwd(req.Cwd)
	now := time.Now()
	prunePersistedFutures(now)
	id := newFutureID()
	if err := os.MkdirAll(futuresDir(), 0o700); err != nil {
		return "", "", GoroutinesResult{}, err
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		return "", "", GoroutinesResult{}, err
	}
	reqFile := futureReqPath(id)
	if err := fsx.WriteAtomic(reqFile, rawReq, 0o600); err != nil {
		return "", "", GoroutinesResult{}, err
	}
	initRes := GoroutinesResult{
		Schema: ScriptSchema, Status: status.WorkRunning, FutureID: id, Description: strings.TrimSpace(req.Description),
	}
	rec := persistedFuture{Schema: ScriptSchema, ID: id, CreatedAt: now.UnixMilli(), Result: initRes}
	if err := writePersistedFuture(rec); err != nil {
		_ = os.Remove(reqFile)
		return "", "", GoroutinesResult{}, err
	}
	return id, reqFile, initRes, nil
}

// RecordDetachedWorkerPID stores the spawned detached worker's PID and start token unless it already finished.
func RecordDetachedWorkerPID(id string, pid int) {
	if strings.TrimSpace(id) == "" || pid <= 0 {
		return
	}
	start, _ := proc.StartTime(pid)
	_ = withFutureLock(id, func() error {
		rec, ok := readPersistedFuture(id)
		if !ok || rec.Done {
			return nil
		}
		rec.PID, rec.Start = pid, start
		return writePersistedFutureUnlocked(rec)
	})
}

// RunDetachedWorker executes one persisted detached CLI request and writes its terminal GoroutinesResult to disk.
func RunDetachedWorker(ctx context.Context, id string, hub *Hub) error {
	reqFile := futureReqPath(id)
	raw, err := os.ReadFile(reqFile)
	_ = os.Remove(reqFile)
	if err != nil {
		return err
	}
	var req GoroutinesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return finishDetachedWorker(id, GoroutinesResult{Schema: ScriptSchema, Status: status.WorkFailed, FutureID: id, Error: err.Error()}, err)
	}
	RecordDetachedWorkerPID(id, os.Getpid())
	runCtx, cancel := context.WithTimeout(ctx, detachedTimeout(req.TimeoutMS))
	defer cancel()
	req.Detach = false
	res, runErr := hub.PreviewGoroutines(runCtx, req)
	res.FutureID = id
	if runErr != nil && res.Error == "" {
		res.Error = runErr.Error()
	}
	if res.Status == "" {
		res.Status = status.WorkFailed
	}
	return finishDetachedWorker(id, res, runErr)
}

func finishDetachedWorker(id string, res GoroutinesResult, runErr error) error {
	return withFutureLock(id, func() error {
		rec, ok := readPersistedFuture(id)
		if !ok {
			rec = persistedFuture{Schema: ScriptSchema, ID: id, CreatedAt: time.Now().UnixMilli()}
		}
		rec.Done, rec.Result = true, res
		if runErr != nil {
			rec.Error = runErr.Error()
		}
		return writePersistedFutureUnlocked(rec)
	})
}

func (h *Hub) awaitDetachedGoroutines(ctx context.Context, id string, timeoutMS int) (GoroutinesResult, error) {
	id = strings.TrimSpace(id)
	waitCtx := ctx
	if timeoutMS > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, min(time.Duration(timeoutMS)*time.Millisecond, scriptMaxTimeout))
		defer cancel()
	}
	h.mu.Lock()
	fut := h.futures[id]
	h.mu.Unlock()
	if fut != nil {
		select {
		case <-fut.done:
			res := fut.res
			res.Tasks = slices.Clone(fut.res.Tasks)
			res.FutureID = fut.id
			return res, fut.err
		case <-waitCtx.Done():
			return GoroutinesResult{}, waitCtx.Err()
		}
	}
	return awaitPersistedFuture(waitCtx, id)
}

func awaitPersistedFuture(ctx context.Context, id string) (GoroutinesResult, error) {
	for {
		rec, ok := readPersistedFuture(id)
		if !ok {
			return GoroutinesResult{}, fmt.Errorf("unknown or expired future_id %q", id)
		}
		if rec.Done {
			return persistedFutureResult(id, rec)
		}
		if workerDead(rec) {
			time.Sleep(20 * time.Millisecond)
			if latest, exists := readPersistedFuture(id); exists && latest.Done {
				return persistedFutureResult(id, latest)
			}
			return GoroutinesResult{}, fmt.Errorf("detached future %q worker (pid %d) exited unexpectedly", id, rec.PID)
		}
		timer := time.NewTimer(futurePollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return GoroutinesResult{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func persistedFutureResult(id string, rec persistedFuture) (GoroutinesResult, error) {
	res := rec.Result
	res.FutureID = cmp.Or(res.FutureID, id)
	if rec.Error != "" && len(res.Tasks) == 0 {
		return res, errors.New(rec.Error)
	}
	return res, nil
}

func workerDead(rec persistedFuture) bool {
	if rec.PID <= 0 {
		return false
	}
	if rec.Start != "" {
		return !proc.Alive(rec.PID, rec.Start)
	}
	return !proc.PIDAlive(rec.PID)
}

func currentProcStart() string {
	s, _ := proc.StartTime(os.Getpid())
	return s
}

func withFutureLock(id string, fn func() error) error {
	if err := os.MkdirAll(futuresDir(), 0o700); err != nil {
		return err
	}
	return fsx.WithFileLock(futureLockPath(id), fn)
}

func writePersistedFuture(rec persistedFuture) error {
	return withFutureLock(rec.ID, func() error { return writePersistedFutureUnlocked(rec) })
}

func writePersistedFutureUnlocked(rec persistedFuture) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(futureStatePath(rec.ID), raw, 0o600)
}

func readPersistedFuture(id string) (persistedFuture, bool) {
	raw, err := os.ReadFile(futureStatePath(id))
	if err != nil {
		return persistedFuture{}, false
	}
	var rec persistedFuture
	if json.Unmarshal(raw, &rec) != nil || rec.ID == "" {
		return persistedFuture{}, false
	}
	return rec, true
}

func prunePersistedFutures(now time.Time) {
	entries, err := os.ReadDir(futuresDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err == nil && now.Sub(info.ModTime()) > futureTTL {
			_ = os.Remove(filepath.Join(futuresDir(), e.Name()))
		}
	}
}

// pruneExpiredFuturesLocked drops finished results, the oldest first past the cap; a running one is never dropped.
func (h *Hub) pruneExpiredFuturesLocked(now time.Time) {
	for id, fut := range h.futures {
		select {
		case <-fut.done:
			if now.Sub(fut.createdAt) > futureTTL {
				delete(h.futures, id)
			}
		default:
		}
	}
	for len(h.futures) >= maxDetachedFutures {
		var oldestDoneID string
		var oldestDoneAt time.Time
		for id, fut := range h.futures {
			select {
			case <-fut.done:
				if oldestDoneID == "" || fut.createdAt.Before(oldestDoneAt) {
					oldestDoneID, oldestDoneAt = id, fut.createdAt
				}
			default:
			}
		}
		if oldestDoneID == "" {
			return
		}
		delete(h.futures, oldestDoneID)
	}
}
