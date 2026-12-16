package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// eventBuffer bounds the public stream; overflow drops stream events but never the accumulated answer.
const eventBuffer = 1024

// handle owns one SDK client and session; the SDK read loop feeds it through on.
type handle struct {
	client      *sdk.Client
	session     *sdk.Session
	closeBridge func() error
	spec        subagents.LaunchSpec
	events      chan subagents.StreamMsg
	done        chan struct{}
	closeMu     sync.Once

	mu        sync.Mutex
	finished  bool
	comp      subagents.Completion
	usage     meter.Usage
	msgs      []string // finished assistant messages; the last is the answer
	pending   strings.Builder
	thinking  strings.Builder
	streamed  map[string]bool // message or reasoning ids already emitted as deltas
	toolNames map[string]string
	started   time.Time
}

func newHandle(client *sdk.Client, spec subagents.LaunchSpec) *handle {
	return &handle{
		client: client, spec: spec, started: time.Now(),
		events: make(chan subagents.StreamMsg, eventBuffer), done: make(chan struct{}),
		streamed: map[string]bool{}, toolNames: map[string]string{},
	}
}

// attach subscribes before the prompt is sent so no event is missed.
func (h *handle) attach(s *sdk.Session) {
	h.mu.Lock()
	h.session = s
	h.mu.Unlock()
	s.On(h.onEvent)
}

// send starts a turn, or fleet orchestration when a bound fan_out plan applies the rpc switch.
func (h *handle) send(ctx context.Context, spec subagents.LaunchSpec) error {
	if fleetBound(spec.Abilities) {
		prompt := spec.Prompt
		res, err := h.session.RPC.Fleet.Start(ctx, &rpc.FleetStartRequest{Prompt: &prompt})
		if err != nil {
			return fmt.Errorf("copilot fleet start: %w", err)
		}
		if !res.Started {
			return errors.New("copilot fleet start: runtime did not activate fleet mode")
		}
		return nil
	}
	opts := sdk.MessageOptions{Prompt: spec.Prompt}
	if len(spec.OutputSchema) > 0 && spec.Route.Wire == route.WireOpenAI {
		opts.Prompt += "\n\nWhen the work is done, end with one JSON object of this shape:\n" + textx.SchemaShape(spec.OutputSchema)
	} else if len(spec.OutputSchema) > 0 {
		schema, err := responseSchema(spec)
		if err == nil {
			err = json.Unmarshal(schema, &opts.ResponseSchema)
		}
		if err != nil {
			return fmt.Errorf("copilot output schema: %w", err)
		}
	}
	if _, err := h.session.Send(ctx, opts); err != nil {
		return fmt.Errorf("copilot send: %w", err)
	}
	return nil
}

// responseSchema is the output schema in the form the route's wire accepts: OpenAI models take only strict ones.
func responseSchema(spec subagents.LaunchSpec) ([]byte, error) {
	if spec.Route.Wire != route.WireResponses {
		return spec.OutputSchema, nil
	}
	return textx.StrictSchema(spec.OutputSchema)
}

// fleetBound reports a bound fan_out plan whose switch is the SDK fleet call.
func fleetBound(plans []subagents.AbilityPlan) bool {
	for _, p := range plans {
		if p.Ability == subagents.AbilityFanOut && p.Applied && p.Switch != nil && p.Switch.Name == fleetMethod {
			return true
		}
	}
	return false
}

// Events is the normalized stream; it closes after the done message.
func (h *handle) Events() <-chan subagents.StreamMsg { return h.events }

// Steer queues a message into the running turn.
func (h *handle) Steer(ctx context.Context, msg string) error {
	if _, err := h.session.Send(ctx, sdk.MessageOptions{Prompt: msg, Mode: "immediate"}); err != nil {
		return fmt.Errorf("copilot steer: %w", err)
	}
	return nil
}

// Cancel aborts the turn and ends the run as canceled at once; the phase only changes how loud the abort is.
func (h *handle) Cancel(ctx context.Context, phase status.CancelPhase) error {
	var err error
	if phase == status.CancelCanceling {
		if aerr := h.session.Abort(ctx); aerr != nil {
			err = fmt.Errorf("copilot abort: %w", aerr)
		}
	}
	h.finish(status.DispatchCanceled, status.ErrCanceled, "canceled", nil)
	if h.client != nil {
		h.client.ForceStop()
	}
	if h.closeBridge != nil {
		err = errors.Join(err, h.closeBridge())
	}
	return err
}

// Wait blocks for the terminal completion; a ctx end returns a partial snapshot, never a success.
func (h *handle) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-h.done:
		return h.snapshot(), nil
	case <-ctx.Done():
		c := h.snapshot()
		if c.Status == status.DispatchRunning {
			c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrTimeout, "wait ended before completion"
		}
		return c, ctx.Err()
	}
}

// Close ends the session and the CLI child; it is safe to call more than once.
func (h *handle) Close() error {
	var err error
	h.closeMu.Do(func() {
		h.finish(status.DispatchCanceled, status.ErrCanceled, "closed before completion", nil)
		if h.session != nil {
			if derr := h.session.Disconnect(); derr != nil && h.snapshot().Status != status.DispatchCanceled {
				err = errors.Join(err, derr)
			}
		}
		if h.client != nil {
			if serr := h.client.Stop(); serr != nil {
				err = errors.Join(err, serr)
			}
		}
		if h.closeBridge != nil {
			if berr := h.closeBridge(); berr != nil {
				err = errors.Join(err, berr)
			}
		}
	})
	return err
}
