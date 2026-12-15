// Package mask implements PostToolUse and Stop output secret masking on top of platform/redact.
package mask

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// ModuleName identifies the output masking hook module.
const ModuleName = "mask"

// DefaultTimeout is the shared deadline for all <StateDir>/mask.sock calls of one Handle pass.
const DefaultTimeout = 250 * time.Millisecond

const maskSocketName = "mask.sock"

// maxRemoteBudget bounds all mask.sock calls of one Handle pass combined, under the engine's 500ms handler budget.
const maxRemoteBudget = 300 * time.Millisecond

// Options configures the PostToolUse and Stop secret-masking hook handler.
type Options struct {
	StateDir string             // state root for mask.sock; defaults to paths.StateDir()
	SockPath string             // explicit unix socket path; defaults to <StateDir>/mask.sock
	Timeout  time.Duration      // shared socket budget per pass; defaults to 250ms, capped at 300ms
	Values   []string           // optional literal values for the local fallback scrubber
	Client   *redact.MaskClient // optional preconfigured mask socket client
	Scrubber *redact.Scrubber   // optional preconfigured local fallback scrubber
}

type handler struct {
	stateDir string
	sockPath string
	timeout  time.Duration
	client   *redact.MaskClient
	scrubber *redact.Scrubber
}

// New constructs the PostToolUse and Stop output masking handler.
func New(opts Options) event.HookHandler {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	sockPath := strings.TrimSpace(opts.SockPath)
	if sockPath == "" && stateDir != "" {
		sockPath = filepath.Join(stateDir, maskSocketName)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := opts.Client
	if client == nil && sockPath != "" {
		client = redact.NewMaskClient(sockPath, timeout)
	}
	scrubber := opts.Scrubber
	if scrubber == nil {
		scrubber = redact.NewScrubber(opts.Values...)
	} else if len(opts.Values) > 0 {
		scrubber = scrubber.WithValues(opts.Values)
	}
	return &handler{
		stateDir: stateDir,
		sockPath: sockPath,
		timeout:  timeout,
		client:   client,
		scrubber: scrubber,
	}
}

func (h *handler) Name() string {
	return ModuleName
}

func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{event.PostToolUse, event.Stop}
}

// Handle masks secrets in ToolResponse or Stop output and trims oversized Bash help output on PostToolUse.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if in.Event != "" && in.Event != event.PostToolUse && in.Event != event.Stop {
		return allow, nil
	}
	m := h.newMasker(ctx)
	defer m.cancel()
	maskedOutput, count := m.maskInput(in)
	candidate := in.ToolResponse
	if count > 0 {
		candidate = maskedOutput
	}
	scrubHint := func(s string) string {
		cleaned, _ := m.maskText(s)
		return cleaned
	}
	trimmedOutput, trimmed := h.trim(ctx, in, candidate, scrubHint)
	if count <= 0 && !trimmed {
		return allow, nil
	}
	if count <= 0 {
		return event.HookDecision{Action: event.ActionRewrite, MaskedOutput: trimmedOutput, Module: ModuleName}, nil
	}
	finalOut := maskedOutput
	if trimmed {
		finalOut = trimmedOutput
	}
	return event.HookDecision{
		Action:        event.ActionNotify,
		MaskedOutput:  finalOut,
		SystemMessage: fmt.Sprintf("mask: redacted %d sensitive value(s) from output", count),
		Module:        ModuleName,
	}, nil
}

// trim shortens oversized output; code mode keeps it exact, as it does for the rtk rewrite.
func (h *handler) trim(ctx context.Context, in event.HookInput, out any, scrubHint func(string) string) (any, bool) {
	if shellwrap.EnvCodeModeOn(os.Getenv) {
		return out, false
	}
	trimmedOutput, trimmed := trimHelpOutput(in, out, defaultHelpMaxLines, defaultHelpMaxBytes, scrubHint)
	if trimmed || in.Event != event.PostToolUse {
		return trimmedOutput, trimmed
	}
	rcfg := statefile.ReadReducers(h.stateDir)
	if !rcfg.Has(statefile.ReducerOutputCompact) {
		return out, false
	}
	return compactVerboseOutputWithSpill(ctx, h.stateDir, in, out, rcfg.CompactMaxLines, rcfg.CompactMaxBytes)
}

// masker is one Handle pass; every mask.sock call shares remoteCtx so the whole pass fits one remote budget.
type masker struct {
	h         *handler
	remoteCtx context.Context
	cancel    context.CancelFunc
	remoteOff bool // set after the first remote failure so later leaves skip the socket and use local masking
}

// newMasker caps the shared remote budget at maxRemoteBudget, well inside the engine's 500ms handler deadline.
func (h *handler) newMasker(ctx context.Context) *masker {
	rctx, cancel := context.WithTimeout(ctx, min(h.timeout, maxRemoteBudget))
	return &masker{h: h, remoteCtx: rctx, cancel: cancel, remoteOff: h.client == nil}
}

func (m *masker) maskInput(in event.HookInput) (any, int) {
	if in.ToolResponse != nil {
		if text, ok := in.ToolResponse.([]byte); ok {
			return m.maskText(string(text))
		}
		return m.maskStructured(in.ToolResponse)
	}
	text := extractStopText(in)
	if text == "" {
		return "", 0
	}
	return m.maskText(text)
}

// maskStructured recurses into strings, maps and slices; JSON scalars keep their original type untouched.
func (m *masker) maskStructured(val any) (any, int) {
	switch v := val.(type) {
	case string:
		return m.maskText(v)
	case map[string]any:
		return m.maskMap(v)
	case []any:
		return m.maskSlice(v)
	case nil, bool, float64, float32, int, int64, int32, uint, uint64, uint32, json.Number:
		return val, 0
	default:
		return m.maskGeneric(val)
	}
}

// maskGeneric round-trips an unknown Go value through JSON so its strings are masked and scalars keep JSON types.
func (m *masker) maskGeneric(val any) (any, int) {
	raw, err := json.Marshal(val)
	if err != nil {
		return val, 0
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if dec.Decode(&generic) != nil {
		return val, 0
	}
	switch generic.(type) {
	case string, map[string]any, []any:
		cleaned, count := m.maskStructured(generic)
		if count <= 0 {
			return val, 0
		}
		return cleaned, count
	default:
		return val, 0
	}
}

func (m *masker) maskMap(in map[string]any) (map[string]any, int) {
	out := make(map[string]any, len(in))
	total := 0
	for k, v := range in {
		maskedVal, count := m.maskStructured(v)
		out[k] = maskedVal
		total += count
	}
	return out, total
}

func (m *masker) maskSlice(items []any) ([]any, int) {
	out := make([]any, len(items))
	total := 0
	for i, item := range items {
		maskedVal, count := m.maskStructured(item)
		out[i] = maskedVal
		total += count
	}
	return out, total
}

// maskText scrubs locally first so the sanitized fallback exists before any socket call can stall.
func (m *masker) maskText(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	current, masked := text, 0
	if s := m.h.scrubber; s != nil {
		if scrubbed, hits := s.Scrub(current); hits > 0 {
			current, masked = scrubbed, hits
		}
	}
	if remote, hits := m.remoteMask(current); hits > 0 {
		current, masked = remote, masked+hits
	}
	if masked == 0 && current != text {
		masked = 1
	}
	return current, masked
}

// remoteMask asks mask.sock for vault-aware masking of already-scrubbed text; any failure disables later calls.
func (m *masker) remoteMask(text string) (string, int) {
	if m.remoteOff || m.remoteCtx.Err() != nil {
		return text, 0
	}
	res, err := m.h.client.Mask(m.remoteCtx, text)
	if err != nil {
		m.remoteOff = true
		return text, 0
	}
	if res.Masked <= 0 {
		return text, 0
	}
	// Re-scrub the remote reply so a misbehaving socket cannot reintroduce a locally known secret.
	if s := m.h.scrubber; s != nil {
		return s.String(res.Text), res.Masked
	}
	return res.Text, res.Masked
}

func extractStopText(in event.HookInput) string {
	if text := in.StopText(); text != "" {
		return text
	}
	return in.Prompt
}
