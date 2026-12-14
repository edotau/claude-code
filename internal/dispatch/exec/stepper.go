package exec

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// StepDeps wires driver lookup, trace/depth stamping, and hop preparation into StepRunner without upward imports.
type StepDeps struct {
	Dir     string
	Open    func() (Drivers, func(), error)
	Stamp   func(context.Context, subagents.LaunchSpec) subagents.LaunchSpec
	Prepare PrepareFunc
}

// StepRunner lazily opens a driver registry on the first agent stage and bridges live driver events.
type StepRunner struct {
	deps     StepDeps
	mu       sync.Mutex
	reg      Drivers
	closeReg func()
}

var _ subagents.StepExecutor = (*StepRunner)(nil)

// NewStepRunner builds a StepRunner backed by deps.
func NewStepRunner(deps StepDeps) *StepRunner {
	return &StepRunner{deps: deps}
}

func (r *StepRunner) drivers() (Drivers, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reg != nil {
		return r.reg, nil
	}
	reg, closeReg, err := r.deps.Open()
	if err != nil {
		return nil, err
	}
	r.reg, r.closeReg = reg, closeReg
	return reg, nil
}

// Close releases the lazily opened driver registry, if any.
func (r *StepRunner) Close() {
	r.mu.Lock()
	fn := r.closeReg
	r.reg, r.closeReg = nil, nil
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// RunStep executes one workflow agent step without streaming callbacks.
func (r *StepRunner) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return r.RunStepStream(ctx, spec, nil)
}

// RunStepStream executes one workflow agent step and forwards live stream events to onMsg while active.
func (r *StepRunner) RunStepStream(
	ctx context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	reg, err := r.drivers()
	if err != nil {
		return subagents.Completion{}, err
	}
	if r.deps.Stamp != nil {
		spec = r.deps.Stamp(ctx, spec)
	}
	var sink Sink
	var finished atomic.Bool
	defer finished.Store(true)
	if onMsg != nil {
		sink = func(env event.StreamEnvelope) {
			if !finished.Load() {
				onMsg(env.StreamMsg)
			}
		}
	}
	sup := New(r.deps.Dir, reg, sink)
	if r.deps.Prepare != nil {
		sup = sup.WithPrepare(r.deps.Prepare)
	}
	res, err := sup.Run(ctx, spec, []route.Resolved{spec.Route})
	return res.Completion, err
}
