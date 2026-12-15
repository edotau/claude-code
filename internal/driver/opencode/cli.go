package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// configEnv carries inline opencode config; autoApproveEnv notifies hooks when --auto is active.
const (
	configEnv      = "OPENCODE_CONFIG_CONTENT"
	autoApproveEnv = "OPENCODE_AUTO_APPROVE"
)

// cliRun is one standalone `opencode run --format json` child in its own process group.
type cliRun struct {
	*run
	cmd      *exec.Cmd
	stderr   *tail
	loopDone chan struct{}
	failure  string // the last error event's message
}

var _ subagents.SessionHandle = (*cliRun)(nil)

// cliEvent is the part of one `run --format json` line the runner reads.
type cliEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      struct {
		Text   string `json:"text"`
		Reason string `json:"reason"`
		Tool   string `json:"tool"`
		State  struct {
			Status string `json:"status"`
		} `json:"state"`
		Tokens *tokenUsage `json:"tokens"`
	} `json:"part"`
	Error json.RawMessage `json:"error"` // a string or an object; its shape differs across versions
}

// errorText reads an error given as a string, {message}, {data:{message}} or {name}.
func errorText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return truncate(string(raw), errBodyMax)
	}
	return firstOf(obj.Message, obj.Data.Message, obj.Name, obj.Type, truncate(string(raw), errBodyMax))
}

// cliArgv is the standalone run argv: a private server per run, so cancel ends the whole tree.
func cliArgv(spec subagents.LaunchSpec, model *modelRef) []string {
	// --print-logs sends the run's own errors to stderr, where a failed run's reason is read from
	argv := []string{"run", "--standalone", "--format", "json", "--thinking", "--print-logs", "--log-level", "error"}
	if spec.Tools {
		argv = append(argv, "--auto") // headless runs cannot answer permission asks
	}
	if model != nil {
		ref := model.ProviderID + "/" + model.ID
		if model.Variant != "" {
			ref += "#" + model.Variant
		}
		argv = append(argv, "-m", ref) // opencode splits at the first slash only
	}
	if spec.SessionID != "" {
		argv = append(argv, "--session", spec.SessionID)
	}
	return append(argv, promptText(spec))
}

// decodeInlineConfig extracts OPENCODE_CONFIG_CONTENT from env as a mutable JSON object map.
func decodeInlineConfig(env []string) (map[string]any, error) {
	cfg := map[string]any{}
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, configEnv+"="); ok && strings.TrimSpace(v) != "" {
			if err := json.Unmarshal([]byte(v), &cfg); err != nil {
				return nil, fmt.Errorf("opencode: %s is not a JSON object: %w", configEnv, err)
			}
		}
	}
	return cfg, nil
}

// cliEnv stamps OPENCODE_AUTO_APPROVE, enables built-in formatters on writable runs, and writes permission rules.
func cliEnv(env []string, spec subagents.LaunchSpec) ([]string, error) {
	writable := spec.Tools && !spec.ReadOnly
	restricted := !spec.Tools || spec.ReadOnly || len(spec.AllowedTools) > 0 || len(spec.DisallowedTools) > 0
	cfg, err := decodeInlineConfig(env)
	if err != nil {
		return nil, err
	}
	_, hasFmt := cfg["formatter"]
	if !restricted && (!writable || hasFmt) {
		return append(withoutNames(env, autoApproveEnv), autoApproveEnv+"=1"), nil
	}
	if restricted {
		delete(cfg, "permission")
		cfg["permissions"] = toolRules(spec)
	}
	if writable && !hasFmt {
		cfg["formatter"] = map[string]any{}
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("opencode: encode %s: %w", configEnv, err)
	}
	out := append(withoutNames(env, configEnv, autoApproveEnv), configEnv+"="+string(b))
	if spec.Tools {
		out = append(out, autoApproveEnv+"=1")
	}
	return out, nil
}

func (d *Driver) startCLI(ctx context.Context, spec subagents.LaunchSpec, model *modelRef, env []string,
	notes []string) (*cliRun, error) {
	childEnv, err := cliEnv(env, spec)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(d.bin, cliArgv(spec, model)...)
	cmd.Dir, cmd.Env = spec.Workdir, childEnv
	proc.PrepareGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("opencode run: %w", err)
	}
	c := &cliRun{run: newRun(spec), cmd: cmd, stderr: &tail{}, loopDone: make(chan struct{})}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("opencode run: start: %w", err)
	}
	go c.watchContext(ctx)
	go c.loop(bufio.NewScanner(stdout), notes)
	return c, nil
}

// watchContext treats the start context ending as a cancel.
func (c *cliRun) watchContext(ctx context.Context) {
	select {
	case <-ctx.Done():
		c.note(c.Cancel(context.Background(), status.CancelCanceling))
	case <-c.loopDone:
	}
}

func (c *cliRun) loop(sc *bufio.Scanner, notes []string) {
	defer close(c.loopDone)
	for _, note := range notes {
		c.emitKind(subagents.StreamStatus, note, nil)
	}
	sc.Buffer(make([]byte, 0, 64<<10), lineMax)
	for sc.Scan() {
		var ev cliEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Type == "" {
			// not an event; kept with stderr so a failed run can say why
			_, _ = c.stderr.Write(append(sc.Bytes(), '\n')) // tail.Write never fails
			continue
		}
		c.handle(ev, []byte(sc.Text()))
	}
	scanErr := sc.Err()
	waitErr := c.cmd.Wait()
	c.settle(errors.Join(scanErr, waitErr))
}

func (c *cliRun) handle(ev cliEvent, raw []byte) {
	if ev.SessionID != "" {
		c.sessionID = ev.SessionID
	}
	switch ev.Type {
	case "text":
		c.addText(joinPart(c.text.Len(), ev.Part.Text), raw)
	case "reasoning":
		c.addThinking(joinPart(c.reasoning.Len(), ev.Part.Text), raw)
	case "tool_use", "tool":
		c.terminal = false
		kind := subagents.StreamToolUse
		switch ev.Part.State.Status {
		case "completed", "error", "failed":
			kind = subagents.StreamToolResult
		}
		c.emit(subagents.StreamMsg{Kind: kind, ToolName: ev.Part.Tool, Text: ev.Part.State.Status, Raw: raw})
	case "step_start":
		c.terminal = false
		c.emitKind(subagents.StreamStatus, "step started", raw)
	case "step_finish":
		c.terminal = ev.Part.Reason != "tool-calls" && ev.Part.Reason != "tool-use"
		if ev.Part.Tokens != nil {
			c.addUsage(ev.Part.Tokens.meter(), raw)
		}
	case "error":
		c.terminal = true
		c.failure = firstOf(errorText(ev.Error), "opencode reported an error event without a message")
	}
}

// joinPart separates whole parts with a newline; the run stream sends each part complete, not as deltas.
func joinPart(have int, text string) string {
	if have == 0 {
		return text
	}
	return "\n" + text
}

func (c *cliRun) settle(err error) {
	switch {
	case c.canceled.Load():
		c.finish(status.DispatchCanceled, status.ErrCanceled, "canceled", "")
	case c.failure != "":
		c.finish(status.DispatchFailed, classify(0, c.failure), c.failure, "")
	case err != nil:
		c.finish(status.DispatchFailed, classify(0, c.stderr.String()),
			fmt.Sprintf("opencode run: %v: %s", err, truncate(c.stderr.String(), errBodyMax)), "")
	case !c.terminal:
		c.finish(status.DispatchFailed, status.ErrSchema, "opencode run ended without a final step", "")
	default:
		c.finish(status.DispatchOK, "", "", c.text.String())
	}
}

// Steer is not offered by a one-shot run; the serve runner takes steering.
func (c *cliRun) Steer(context.Context, string) error {
	return errors.New("opencode cli runner: a one-shot run takes no steering; use the serve runner")
}

// Cancel ends the run's process group: TERM now, KILL after a grace if it is still running.
func (c *cliRun) Cancel(context.Context, status.CancelPhase) error {
	c.canceled.Store(true)
	err := proc.SignalGroup(c.cmd.Process, false)
	go func() {
		select {
		case <-c.loopDone:
		case <-time.After(3 * time.Second):
			c.note(proc.SignalGroup(c.cmd.Process, true))
		}
	}()
	return err
}

// Close kills a still-running group and waits for the reader to finish.
func (c *cliRun) Close() error {
	c.markClosed()
	var err error
	select {
	case <-c.loopDone:
	default:
		c.canceled.Store(true)
		err = proc.SignalGroup(c.cmd.Process, true)
		<-c.loopDone
	}
	return errors.Join(err, c.lastErr())
}
