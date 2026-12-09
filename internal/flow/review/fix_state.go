package review

import (
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

// Loop iteration bounds forwarded from the reusable workflow loop orchestrator.
const (
	MinLoopIterations     = workflow.MinLoopIterations
	DefaultLoopIterations = workflow.DefaultLoopIterations
	MaxLoopIterations     = workflow.MaxLoopIterations
)

// ClampLoopIterations bounds review-fix loop iterations to 1..MaxLoopIterations (defaulting <= 0 to 3).
func ClampLoopIterations(n int) int { return workflow.ClampLoopIterations(n) }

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

// LoopResult, LoopHandler, and LoopOrchestrator instantiate workflow's generic state-chaining loop for reviews.
type (
	LoopResult       = workflow.LoopResult[LoopState]
	LoopHandler      = workflow.LoopHandler[LoopState]
	LoopOrchestrator = workflow.LoopOrchestrator[LoopState]
)

// NewLoopOrchestrator binds review-fix state transitions and persistence onto workflow.LoopOrchestrator.
func NewLoopOrchestrator(agentName string, maxIterations int, stateDir string, handler LoopHandler) *LoopOrchestrator {
	return workflow.NewLoopOrchestrator(agentName, maxIterations, handler, workflow.LoopHooks[LoopState]{
		Normalize: normalizeLoopState,
		IsDone:    func(st LoopState) bool { return st.LoopCompleted || len(st.Open) == 0 },
		OnRunning: func(st LoopState, iter int) LoopState {
			st.Iteration, st.Status, st.UpdatedAt = iter, "running", time.Now().UTC()
			return st
		},
		OnComplete: func(st LoopState) LoopState {
			st.LoopCompleted, st.Status, st.UpdatedAt = true, "completed", time.Now().UTC()
			return st
		},
		OnCancel: func(st LoopState, err error) LoopState {
			st.Status, st.Error, st.UpdatedAt = "canceled", err.Error(), time.Now().UTC()
			return st
		},
		OnFailed: func(st LoopState, _ int, err error) LoopState {
			st.Status, st.Error, st.UpdatedAt = "failed", err.Error(), time.Now().UTC()
			return st
		},
		OnMaxIterations: finalizeMaxIterations,
		Persist:         func(st LoopState) error { return WriteLoopState(stateDir, st) },
	})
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
func finalizeMaxIterations(state LoopState) LoopState {
	blocking, nonBlocking := SplitBlockingFindings(state.Open, status.SeverityLow)
	if blocking == nil {
		blocking = []subagents.Finding{}
	}
	state.Open = blocking
	state.Deferred = append(state.Deferred, nonBlocking...)
	state.LoopCompleted = len(blocking) == 0
	state.Status = "max_iterations"
	state.UpdatedAt = time.Now().UTC()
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
	return workflow.WriteStateJSON(LoopStatePath(stateDir, st.PatchID), st)
}

// ReadLoopState loads a persisted async review-fix LoopState; ok is false when absent.
func ReadLoopState(stateDir, patchID string) (LoopState, bool, error) {
	if stateDir == "" || patchID == "" {
		return LoopState{}, false, nil
	}
	return workflow.ReadStateJSON[LoopState](LoopStatePath(stateDir, patchID))
}
