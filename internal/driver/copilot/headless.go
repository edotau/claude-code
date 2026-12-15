package copilot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

type cliHandle struct {
	*handle
	cmd       *exec.Cmd
	usageFile string
	closeOnce sync.Once
}

// DenyFlagsEnv carries serialized --deny-tool/--deny-url flags from PrepareDispatchHop into headless copilot.
const DenyFlagsEnv = "CLAUDE_CODE_COPILOT_DENY_FLAGS"

// startCLI runs `copilot -p ... --output-format json` in its own process group and normalizes events.
func (d *Driver) startCLI(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.cliPath == "" {
		return nil, errors.New("copilot cli: empty cli path")
	}
	usageFile, err := tempUsagePath()
	if err != nil {
		return nil, err
	}
	denyFlags, childEnv := extractDenyFlags(spec.Env)
	args := buildCLIArgs(spec, usageFile, denyFlags)
	cmd := exec.Command(d.cliPath, args...)
	cmd.Dir = spec.Workdir
	cmd.Env = childEnv
	proc.PrepareGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.Remove(usageFile)
		return nil, fmt.Errorf("copilot cli stdout: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = os.Remove(usageFile)
		return nil, fmt.Errorf("copilot cli start: %w", err)
	}
	h := &cliHandle{handle: newHandle(nil, spec), cmd: cmd, usageFile: usageFile}
	go h.pump(stdout, &stderr)
	return h, nil
}

func extractDenyFlags(env []string) ([]string, []string) {
	child := make([]string, 0, len(env))
	var raw string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, DenyFlagsEnv+"="); ok {
			raw = v
			continue
		}
		child = append(child, kv)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, child
	}
	var flags []string
	if json.Unmarshal([]byte(raw), &flags) != nil {
		return nil, child
	}
	return flags, child
}

func buildCLIArgs(spec subagents.LaunchSpec, usageFile string, denyFlags []string) []string {
	args := []string{"-p", effectiveCLIPrompt(spec), "--output-format", "json", "--trust-folder"}
	if spec.Tools {
		args = append(args, "--allow-all")
		args = append(args, denyFlags...)
		if spec.ReadOnly {
			args = append(args, "--deny-tool=write")
		}
	} else {
		args = append(args, "--available-tools", "")
	}
	if model := sessionModel(spec); model != "" {
		args = append(args, "--model", model)
	}
	if spec.Route.Effort != "" {
		args = append(args, "--reasoning-effort", string(spec.Route.Effort))
	}
	if spec.SessionID != "" {
		args = append(args, "--resume="+spec.SessionID)
	}
	if fleetBound(spec.Abilities) {
		args = append(args, "--fleet")
	}
	if usageFile != "" {
		args = append(args, "--usage-output-file", usageFile)
	}
	return args
}

func effectiveCLIPrompt(spec subagents.LaunchSpec) string {
	var parts []string
	if s := strings.TrimSpace(spec.SystemPrompt); s != "" {
		parts = append(parts, s)
	}
	if len(spec.OutputSchema) > 0 {
		parts = append(parts, "Return ONLY valid JSON matching this schema:\n"+string(spec.OutputSchema))
	}
	parts = append(parts, spec.Prompt)
	return strings.Join(parts, "\n\n")
}

func tempUsagePath() (string, error) {
	f, err := os.CreateTemp("", "copilot-usage-*.json")
	if err != nil {
		return "", fmt.Errorf("copilot cli usage file: %w", err)
	}
	name := f.Name()
	_ = f.Close()
	return name, nil
}

func (c *cliHandle) pump(stdout io.ReadCloser, stderr *bytes.Buffer) {
	defer func() { _ = os.Remove(c.usageFile) }()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		c.consumeLine(scanner.Bytes())
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	err := errors.Join(c.cmd.Wait(), scanErr)
	c.loadUsageFile()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		c.finish(status.DispatchFailed, status.ErrFatal, msg, nil)
		return
	}
	c.finish(status.DispatchOK, "", "", nil)
}

func (c *cliHandle) consumeLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	var ev sdk.SessionEvent
	if err := json.Unmarshal(trimmed, &ev); err == nil && ev.Data != nil {
		c.onEvent(ev)
		return
	}
	if txt := extractJSONLineText(trimmed); txt != "" {
		c.appendMessageText(txt)
		return
	}
	if trimmed[0] != '{' {
		c.appendMessageText(string(trimmed))
	}
}

func (c *cliHandle) appendMessageText(txt string) {
	c.mu.Lock()
	c.msgs = append(c.msgs, txt)
	c.mu.Unlock()
	c.emit(subagents.StreamMsg{Kind: subagents.StreamText, Text: txt})
}

func extractJSONLineText(raw []byte) string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	for _, key := range []string{"content", "text", "result", "answer"} {
		if s, ok := obj[key].(string); ok && s != "" {
			return s
		}
	}
	if data, ok := obj["data"].(map[string]any); ok {
		for _, key := range []string{"content", "deltaContent", "text"} {
			if s, ok := data[key].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func (c *cliHandle) loadUsageFile() {
	if c.usageFile == "" {
		return
	}
	raw, err := os.ReadFile(c.usageFile)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	c.mu.Lock()
	hasUsage := c.usage.Requests > 0
	c.mu.Unlock()
	if hasUsage {
		return
	}
	u := parseUsageFile(raw)
	if u.Requests == 0 {
		return
	}
	c.mu.Lock()
	c.usage = c.usage.Add(u)
	c.mu.Unlock()
	c.emit(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamUsage, Usage: &u})
}

func parseUsageFile(raw []byte) meter.Usage {
	var doc struct {
		InputTokens     int64 `json:"inputTokens"`
		OutputTokens    int64 `json:"outputTokens"`
		CacheReadTokens int64 `json:"cacheReadTokens"`
		ReasoningTokens int64 `json:"reasoningTokens"`
		Totals          *struct {
			InputTokens     int64 `json:"inputTokens"`
			OutputTokens    int64 `json:"outputTokens"`
			CacheReadTokens int64 `json:"cacheReadTokens"`
			ReasoningTokens int64 `json:"reasoningTokens"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return meter.Usage{}
	}
	inTok, outTok, cacheTok, reasonTok := doc.InputTokens, doc.OutputTokens, doc.CacheReadTokens, doc.ReasoningTokens
	if doc.Totals != nil {
		inTok, outTok = doc.Totals.InputTokens, doc.Totals.OutputTokens
		cacheTok, reasonTok = doc.Totals.CacheReadTokens, doc.Totals.ReasoningTokens
	}
	if inTok == 0 && outTok == 0 && cacheTok == 0 && reasonTok == 0 {
		return meter.Usage{}
	}
	return meter.Usage{
		Requests: 1, InputTokens: max(inTok-cacheTok, 0), OutputTokens: outTok,
		CacheReadTokens: cacheTok, ReasoningTokens: reasonTok,
	}
}

func (c *cliHandle) Steer(_ context.Context, _ string) error {
	return errors.New("copilot cli: steer is not supported in one-shot prompt mode")
}

func (c *cliHandle) Cancel(_ context.Context, _ status.CancelPhase) error {
	c.finish(status.DispatchCanceled, status.ErrCanceled, "canceled", nil)
	c.stopProcess()
	return nil
}

func (c *cliHandle) Close() error {
	c.closeOnce.Do(func() {
		c.finish(status.DispatchCanceled, status.ErrCanceled, "closed before completion", nil)
		c.stopProcess()
		_ = os.Remove(c.usageFile)
	})
	return nil
}

func (c *cliHandle) stopProcess() {
	if c.cmd == nil || c.cmd.Process == nil {
		return
	}
	_ = proc.SignalGroup(c.cmd.Process, false)
}
