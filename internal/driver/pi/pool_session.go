package pi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

var poolStatusMarker = []byte(`"pool_status"`)

// PoolRunFunc executes one pooled Pi RPC request and streams raw JSONL records to onLine.
type PoolRunFunc func(ctx context.Context, req PoolRequest, onLine func(line []byte) error) error

// PoolSteerFunc delivers a mid-turn steering prompt to an active pooled Pi dispatch.
type PoolSteerFunc func(ctx context.Context, dispatchID, message string) error

type poolSession struct {
	spec      subagents.LaunchSpec
	plans     []subagents.AbilityPlan
	steer     PoolSteerFunc
	events    chan subagents.StreamMsg
	done      chan struct{}
	closed    chan struct{}
	cancel    context.CancelFunc
	closeOnce sync.Once
	mu        sync.Mutex
	cause     status.ErrorKind
	comp      subagents.Completion
}

var _ subagents.SessionHandle = (*poolSession)(nil)

// canUsePool reports whether spec can run on the warm pool; a session id with no file yet starts cold instead.
func canUsePool(d *Driver, spec subagents.LaunchSpec) bool {
	if d.opts.PoolRun == nil || !spec.Route.ViaProxy || spec.Route.Profile == "" {
		return false
	}
	if spec.SessionID != "" && sessionFile(d.opts.SessionDir, spec.SessionID) == "" {
		return false
	}
	code, bound := codeAbility(spec.Abilities)
	if !bound {
		return true
	}
	return d.opts.CodeModeExt == "" && code == subagents.AbilityCodeMode && spec.Tools
}

func poolRouteSurface(r route.Resolved) route.Surface {
	if r.Provider == route.ProviderDatabricks && r.Surface == route.SurfaceGateway {
		return route.SurfaceGateway
	}
	return ""
}

func startPooled(
	ctx context.Context, spec subagents.LaunchSpec, run PoolRunFunc, steer PoolSteerFunc, plans []subagents.AbilityPlan,
) *poolSession {
	runCtx, cancel := context.WithCancel(ctx)
	s := &poolSession{
		spec: spec, plans: plans, steer: steer, cancel: cancel,
		events: make(chan subagents.StreamMsg, 256),
		done:   make(chan struct{}), closed: make(chan struct{}),
	}
	var codeMode string
	if code, bound := codeAbility(spec.Abilities); bound && code == subagents.AbilityCodeMode {
		codeMode = "on"
	}
	req := PoolRequest{
		Provider:        PoolProviderNameForSurface(spec.Route.Wire, spec.Route.Profile, poolRouteSurface(spec.Route)),
		Model:           string(spec.Route.Model),
		Effort:          string(spec.Route.Effort),
		Prompt:          promptFor(spec),
		Workdir:         spec.Workdir,
		Tools:           spec.Tools,
		Schema:          spec.OutputSchema,
		System:          spec.SystemPrompt,
		Dispatch:        string(spec.Trace.Dispatch),
		Owner:           spec.Trace.Owner,
		AgentType:       cmp.Or(strings.TrimSpace(spec.AgentType), string(spec.Route.Agent)),
		Try:             spec.Try,
		CodeMode:        codeMode,
		Session:         spec.SessionID,
		TargetProfile:   "",
		ReadOnly:        spec.ReadOnly,
		AllowedTools:    spec.AllowedTools,
		DisallowedTools: spec.DisallowedTools,
		MaxTurns:        max(spec.MaxTurns, spec.Budget.MaxTurns),
		DeadlineMS:      max(int64(0), spec.Budget.Deadline.Milliseconds()),
		ContextWindow:   spec.Route.ContextWindow,
		MaxOutput:       spec.Route.MaxOutput,
	}
	go s.run(runCtx, run, req)
	return s
}

func (s *poolSession) run(ctx context.Context, run PoolRunFunc, req PoolRequest) {
	st := newState()
	coal := deltaCoalescer{emit: s.emit}
	err := run(ctx, req, func(line []byte) error {
		if msg, ok := tryPoolStatus(line, st); ok {
			coal.push(msg)
			return nil
		}
		st.handleEach(line, time.Now(), coal.push)
		return nil
	})
	coal.flush()
	if err != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.markCause(status.ErrTimeout)
		} else {
			s.markCause(status.ErrCanceled)
		}
	}
	s.finish(st, err)
}

// sessionFile returns the file Pi keeps session id in under dir ("<time>_<id>.jsonl"), or "" when there is none.
func sessionFile(dir, id string) string {
	if dir == "" || id == "" || strings.ContainsAny(id, `/\*?[`) {
		return ""
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*_"+id+".jsonl"))
	for _, path := range found {
		if _, rest, ok := strings.Cut(filepath.Base(path), "_"); ok && rest == id+".jsonl" {
			return path
		}
	}
	return ""
}

// tryPoolStatus decodes a pool_status line and records the worker's session id, which a later --session continues.
func tryPoolStatus(line []byte, st *state) (subagents.StreamMsg, bool) {
	if !bytes.Contains(line, poolStatusMarker) {
		return subagents.StreamMsg{}, false
	}
	var meta struct {
		Type    string `json:"type"`
		Warm    bool   `json:"warm"`
		Session string `json:"session"`
	}
	if json.Unmarshal(line, &meta) != nil || meta.Type != "pool_status" {
		return subagents.StreamMsg{}, false
	}
	kind := "cold"
	if meta.Warm {
		kind = "warm"
	}
	st.session = meta.Session
	return subagents.StreamMsg{
		Timestamp: time.Now(), Kind: subagents.StreamStatus, Text: "pi rpc worker: " + kind, SessionID: meta.Session,
	}, true
}

func (s *poolSession) finish(st *state, runErr error) {
	stat, kind, msg := st.verdict()
	s.mu.Lock()
	cause := s.cause
	s.mu.Unlock()
	if stat != status.DispatchOK && cause != "" && !st.settled {
		stat, kind, msg = status.DispatchFailed, cause, "pi run ended by "+string(cause)
		if cause == status.ErrCanceled {
			stat = status.DispatchCanceled
		}
	} else if stat != status.DispatchOK && runErr != nil && !st.settled {
		msg = runErr.Error()
	}
	comp := subagents.Completion{
		Trace: s.spec.Trace, Status: stat, ErrorKind: kind, Error: msg,
		Route: s.spec.Route, Budget: s.spec.Budget, Usage: st.usage, Abilities: s.plans, At: time.Now(),
	}
	comp.Evidence.SetTerminal(st.settled)
	if stat == status.DispatchOK {
		comp.Answer = st.answer()
	} else {
		comp.PartialOutput = st.partial()
		s.emit(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamError, Text: msg})
	}
	s.comp = comp
	close(s.done)
	close(s.events)
}

func (s *poolSession) emit(m subagents.StreamMsg) {
	select {
	case s.events <- m:
	case <-s.closed:
	}
}

func (s *poolSession) markCause(kind status.ErrorKind) {
	s.mu.Lock()
	if s.cause == "" {
		s.cause = kind
	}
	s.mu.Unlock()
}

func (s *poolSession) Events() <-chan subagents.StreamMsg { return s.events }

// Steer delivers msg to the pooled worker running this dispatch's turn through PoolSteer or Pool.Steer.
func (s *poolSession) Steer(ctx context.Context, msg string) error {
	id := string(s.spec.Trace.Dispatch)
	if s.steer != nil {
		return s.steer(ctx, id, msg)
	}
	return steerLivePools(ctx, id, msg)
}

func (s *poolSession) Cancel(_ context.Context, _ status.CancelPhase) error {
	s.markCause(status.ErrCanceled)
	s.cancel()
	return nil
}

func (s *poolSession) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-s.done:
		return s.comp, nil
	case <-ctx.Done():
		return subagents.Completion{Trace: s.spec.Trace, Status: status.DispatchRunning, Route: s.spec.Route}, ctx.Err()
	}
}

func (s *poolSession) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.cancel()
		<-s.done
	})
	return nil
}
