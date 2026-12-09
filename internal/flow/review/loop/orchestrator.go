package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Loop iteration bounds: default 3 rounds for MEDIUM sweeps, clamped to 1..5 rounds.
const (
	MinLoopIterations     = 1
	DefaultLoopIterations = 3
	MaxLoopIterations     = 5
)

// ClampLoopIterations bounds async loop iterations to 1..MaxLoopIterations (defaulting <= 0 to 3).
func ClampLoopIterations(n int) int {
	if n <= 0 {
		return DefaultLoopIterations
	}
	if n > MaxLoopIterations {
		return MaxLoopIterations
	}
	return n
}

// LoopState carries chained state across iterations of a single-agent review-fix loop.
type LoopState struct {
	Schema        int                 `json:"schema"`
	PatchID       string              `json:"patch_id"`
	Repo          string              `json:"repo"`
	Base          string              `json:"base,omitempty"`
	Head          string              `json:"head,omitempty"`
	Lane          string              `json:"lane"`
	WorktreeDir   string              `json:"worktree_dir"`
	Level         string              `json:"level,omitempty"`
	MaxFindings   int                 `json:"max_findings,omitempty"`
	Iteration     int                 `json:"iteration"`
	MaxIterations int                 `json:"max_iterations"`
	Open          []subagents.Finding `json:"open"`
	Resolved      []string            `json:"resolved"`
	Deferred      []subagents.Finding `json:"deferred"`
	Restacked     []string            `json:"restacked,omitempty"`
	LoopCompleted bool                `json:"loop_completed"`
	Status        string              `json:"status"`
	LastCommit    string              `json:"last_commit,omitempty"`
	Error         string              `json:"error,omitempty"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

// LoopResult delivers the final LoopState and error from an asynchronous LoopOrchestrator run.
type LoopResult struct {
	State LoopState
	Err   error
}

// LoopHandler executes one iteration over state and returns the updated state for the next iteration.
type LoopHandler func(ctx context.Context, state LoopState) (LoopState, error)

// LoopOrchestrator runs one fix agent in a bounded state-chaining loop until LoopCompleted or MaxIterations.
type LoopOrchestrator struct {
	agentName     string
	maxIterations int
	stateDir      string
	handler       LoopHandler
	mu            sync.RWMutex
}

// NewLoopOrchestrator constructs a single-agent loop orchestrator clamped to 1..5 rounds (default 3).
func NewLoopOrchestrator(agentName string, maxIterations int, stateDir string, handler LoopHandler) *LoopOrchestrator {
	return &LoopOrchestrator{
		agentName:     agentName,
		maxIterations: ClampLoopIterations(maxIterations),
		stateDir:      stateDir,
		handler:       handler,
	}
}

// SetMaxIterations updates the iteration ceiling for subsequent Dispatch calls (clamped to 1..5).
func (o *LoopOrchestrator) SetMaxIterations(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.maxIterations = ClampLoopIterations(n)
}

// StartAsync runs Dispatch on a background goroutine so sequential callers proceed without blocking.
func (o *LoopOrchestrator) StartAsync(ctx context.Context, initial LoopState) <-chan LoopResult {
	ch := make(chan LoopResult, 1)
	go func() {
		st, err := o.Dispatch(ctx, initial)
		ch <- LoopResult{State: st, Err: err}
		close(ch)
	}()
	return ch
}

// Dispatch executes the single handler across iterations, chaining each output LoopState into the next round.
func (o *LoopOrchestrator) Dispatch(ctx context.Context, initial LoopState) (LoopState, error) {
	o.mu.RLock()
	agentName, maxIter, stateDir, handler := o.agentName, o.maxIterations, o.stateDir, o.handler
	o.mu.RUnlock()
	if handler == nil {
		return initial, errors.New("loop orchestrator: handler is required")
	}
	state := normalizeLoopState(initial, maxIter)
	if len(state.Open) == 0 {
		state.LoopCompleted, state.Status = true, "completed"
		_ = persistLoopState(stateDir, state)
		return state, nil
	}
	for iter := 1; iter <= maxIter; iter++ {
		if ctx.Err() != nil {
			state.Status, state.Error = "canceled", ctx.Err().Error()
			_ = persistLoopState(stateDir, state)
			return state, ctx.Err()
		}
		state.Iteration, state.Status = iter, "running"
		_ = persistLoopState(stateDir, state)
		next, err := handler(ctx, state)
		if err != nil {
			state.Status, state.Error = "failed", err.Error()
			_ = persistLoopState(stateDir, state)
			return state, fmt.Errorf("loop agent %s (iteration %d) failed: %w", agentName, iter, err)
		}
		next = normalizeLoopState(next, maxIter)
		next.Iteration = iter
		if next.LoopCompleted || len(next.Open) == 0 {
			next.LoopCompleted, next.Status = true, "completed"
			_ = persistLoopState(stateDir, next)
			return next, nil
		}
		state = next
		_ = persistLoopState(stateDir, state)
	}
	return finalizeMaxIterations(stateDir, state), nil
}

func normalizeLoopState(st LoopState, maxIter int) LoopState {
	if st.Schema == 0 {
		st.Schema = 1
	}
	st.MaxIterations = maxIter
	if st.Open == nil {
		st.Open = []subagents.Finding{}
	}
	if st.Resolved == nil {
		st.Resolved = []string{}
	}
	if st.Deferred == nil {
		st.Deferred = []subagents.Finding{}
	}
	st.UpdatedAt = time.Now().UTC()
	return st
}

// finalizeMaxIterations defers remaining non-blocking findings past the iteration cap so tasks stay unblocked.
func finalizeMaxIterations(stateDir string, state LoopState) LoopState {
	blocking, nonBlocking := SplitBlockingFindings(state.Open, status.SeverityLow)
	if blocking == nil {
		blocking = []subagents.Finding{}
	}
	state.Open = blocking
	state.Deferred = append(state.Deferred, nonBlocking...)
	state.LoopCompleted = len(blocking) == 0
	state.Status = "max_iterations"
	state.UpdatedAt = time.Now().UTC()
	_ = persistLoopState(stateDir, state)
	return state
}

// LoopStatePath returns the persisted JSON status path for one patch's async review-fix loop.
func LoopStatePath(stateDir, patchID string) string {
	return filepath.Join(stateDir, "reviews", patchID+"-loop.json")
}

// WriteLoopState atomically persists an async review-fix LoopState under <stateDir>/reviews/.
func WriteLoopState(stateDir string, st LoopState) error {
	if stateDir == "" || st.PatchID == "" {
		return nil
	}
	path := LoopStatePath(stateDir, st.PatchID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(raw, '\n'), 0o600)
}

// ReadLoopState loads a persisted async review-fix LoopState; ok is false when absent.
func ReadLoopState(stateDir, patchID string) (LoopState, bool, error) {
	raw, err := os.ReadFile(LoopStatePath(stateDir, patchID))
	if errors.Is(err, os.ErrNotExist) {
		return LoopState{}, false, nil
	}
	if err != nil {
		return LoopState{}, false, err
	}
	var st LoopState
	if err := json.Unmarshal(raw, &st); err != nil {
		return LoopState{}, false, err
	}
	return st, true, nil
}

func persistLoopState(stateDir string, st LoopState) error {
	if stateDir == "" || st.PatchID == "" {
		return nil
	}
	return WriteLoopState(stateDir, st)
}
