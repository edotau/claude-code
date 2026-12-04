// Package mask implements PostToolUse and Stop output secret masking on top of platform/redact.
package mask

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// ModuleName identifies the output masking hook module.
const ModuleName = "mask"

// DefaultTimeout is the tight request deadline for <StateDir>/mask.sock calls.
const DefaultTimeout = 250 * time.Millisecond

const maskSocketName = "mask.sock"

// Options configures the PostToolUse and Stop secret-masking hook handler.
type Options struct {
	StateDir string             // state root for mask.sock; defaults to paths.StateDir()
	SockPath string             // explicit unix socket path; defaults to <StateDir>/mask.sock
	Timeout  time.Duration      // socket request timeout; defaults to DefaultTimeout (250ms)
	Values   []string           // optional literal values for the local fallback scrubber
	Client   *redact.MaskClient // optional preconfigured mask socket client
	Scrubber *redact.Scrubber   // optional preconfigured local fallback scrubber
}

type handler struct {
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

// Handle masks secrets in ToolResponse or Stop output and never emits raw secret values.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	if in.Event != "" && in.Event != event.PostToolUse && in.Event != event.Stop {
		return allow, nil
	}
	maskedOutput, count := h.maskInput(ctx, in)
	if count <= 0 || maskedOutput == "" {
		return allow, nil
	}
	return event.HookDecision{
		Action:        event.ActionNotify,
		MaskedOutput:  maskedOutput,
		SystemMessage: fmt.Sprintf("mask: redacted %d sensitive value(s) from output", count),
		Module:        ModuleName,
	}, nil
}

func (h *handler) maskInput(ctx context.Context, in event.HookInput) (string, int) {
	if in.ToolResponse != nil {
		return h.maskResponseValue(ctx, in.ToolResponse)
	}
	text := extractStopText(in)
	if text == "" {
		return "", 0
	}
	return h.maskText(ctx, text)
}

func (h *handler) maskResponseValue(ctx context.Context, val any) (string, int) {
	switch v := val.(type) {
	case string:
		return h.maskText(ctx, v)
	case []byte:
		return h.maskText(ctx, string(v))
	case json.RawMessage:
		return h.maskText(ctx, string(v))
	default:
		cleaned, count := h.maskStructured(ctx, val)
		if count <= 0 {
			return "", 0
		}
		if s, ok := cleaned.(string); ok {
			return s, count
		}
		encoded, err := json.Marshal(cleaned)
		if err != nil {
			return "", 0
		}
		return string(encoded), count
	}
}

func (h *handler) maskStructured(ctx context.Context, val any) (any, int) {
	switch v := val.(type) {
	case string:
		return h.maskText(ctx, v)
	case map[string]any:
		return h.maskMap(ctx, v)
	case []any:
		return h.maskSlice(ctx, v)
	default:
		raw, err := json.Marshal(val)
		if err != nil {
			return val, 0
		}
		return h.maskText(ctx, string(raw))
	}
}

func (h *handler) maskMap(ctx context.Context, m map[string]any) (map[string]any, int) {
	out := make(map[string]any, len(m))
	total := 0
	for k, v := range m {
		maskedVal, count := h.maskStructured(ctx, v)
		out[k] = maskedVal
		total += count
	}
	return out, total
}

func (h *handler) maskSlice(ctx context.Context, items []any) ([]any, int) {
	out := make([]any, len(items))
	total := 0
	for i, item := range items {
		maskedVal, count := h.maskStructured(ctx, item)
		out[i] = maskedVal
		total += count
	}
	return out, total
}

// maskText queries mask.sock with a tight timeout and always runs the local scrubber as fallback.
func (h *handler) maskText(ctx context.Context, text string) (string, int) {
	if text == "" {
		return "", 0
	}
	current := text
	masked := 0
	if h.client != nil {
		reqCtx, cancel := context.WithTimeout(ctx, h.timeout)
		res, err := h.client.Mask(reqCtx, current)
		cancel()
		if err == nil && res.Masked > 0 {
			current = res.Text
			masked += res.Masked
		}
	}
	if h.scrubber != nil {
		if localHits := h.scrubber.MatchCount(current); localHits > 0 {
			current = h.scrubber.String(current)
			masked += localHits
		}
	}
	if masked == 0 && current == text {
		return text, 0
	}
	if masked == 0 {
		masked = 1
	}
	return current, masked
}

func extractStopText(in event.HookInput) string {
	if len(in.Raw) > 0 {
		var fields map[string]any
		if json.Unmarshal(in.Raw, &fields) == nil {
			if text := firstStringField(fields,
				"output", "response", "last_assistant_message", "message", "content", "text"); text != "" {
				return text
			}
		}
	}
	return in.Prompt
}

func firstStringField(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := fields[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
