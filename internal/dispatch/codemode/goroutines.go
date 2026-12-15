package codemode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/workflow"
)

// DepsEnv carries JSON-encoded upstream After task outputs into script children of run_goroutines.
const DepsEnv = "CODEMODE_DEPS"

const defaultGoroutinesConcurrency = 8

// GoroutinesTaskSpec defines one node in a single-agent barrier-free goroutines task DAG.
type GoroutinesTaskSpec struct {
	Key          string             `json:"key" jsonschema:"Unique task key referenced by downstream after lists"`
	After        []string           `json:"after,omitempty" jsonschema:"Upstream task keys that must pass before this task starts"`
	Owns         []string           `json:"owns,omitempty" jsonschema:"File or directory paths this task writes; conflicting writers serialize"`
	ReadOnly     bool               `json:"read_only,omitempty" jsonschema:"True when the task makes no file edits"`
	Language     string             `json:"language,omitempty" jsonschema:"Script language: bash (default), sh, python, javascript, or go"`
	Script       string             `json:"script,omitempty" jsonschema:"Inline script body; upstream outputs arrive as JSON in CODEMODE_DEPS"`
	Call         string             `json:"call,omitempty" jsonschema:"Upstream MCP tool target as <server>.<tool>"`
	Args         map[string]any     `json:"args,omitempty" jsonschema:"JSON arguments passed to call"`
	Slice        *mcpGraphSliceArgs `json:"slice,omitempty" jsonschema:"In-process codegraph slice query"`
	Prompt       string             `json:"prompt,omitempty" jsonschema:"Direct single-agent model prompt without spawning a CLI subagent"`
	SystemPrompt string             `json:"system_prompt,omitempty" jsonschema:"Optional system prompt paired with prompt"`
	TriggerRule  string             `json:"trigger_rule,omitempty" jsonschema:"Trigger rule: none_failed (default), all_success, none_failed_min_one_success, all_done, or one_failed"`
	Retries      int                `json:"retries,omitempty" jsonschema:"Bounded retry count on failure (0..5) with exponential backoff"`
	RetryDelayMS int                `json:"retry_delay_ms,omitempty" jsonschema:"Initial retry backoff delay in milliseconds (default 500)"`
	TimeoutMS    int                `json:"timeout_ms,omitempty" jsonschema:"Optional per-task timeout in milliseconds"`
}

// UnmarshalJSON accepts string script, top-level code alias, or nested script {language, code} objects.
func (s *GoroutinesTaskSpec) UnmarshalJSON(data []byte) error {
	type plain GoroutinesTaskSpec
	var wire struct {
		plain
		Code      string          `json:"code,omitempty"`
		RawScript json.RawMessage `json:"script,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = GoroutinesTaskSpec(wire.plain)
	if len(wire.RawScript) > 0 && string(wire.RawScript) != "null" {
		if wire.RawScript[0] == '{' {
			var obj struct {
				Language string `json:"language"`
				Code     string `json:"code"`
				Script   string `json:"script"`
			}
			if err := json.Unmarshal(wire.RawScript, &obj); err != nil {
				return err
			}
			s.Script = cmp.Or(obj.Code, obj.Script)
			s.Language = cmp.Or(s.Language, obj.Language)
		} else if err := json.Unmarshal(wire.RawScript, &s.Script); err != nil {
			return err
		}
	}
	if s.Script == "" && wire.Code != "" {
		s.Script = wire.Code
	}
	return nil
}

// GoroutinesRequest runs a barrier-free task DAG concurrently in Go goroutines for a single agent without subagents.
type GoroutinesRequest struct {
	Description    string               `json:"description,omitempty" jsonschema:"Short label for the run (3-5 words), shown in the run's status line"`
	Concurrency    int                  `json:"concurrency,omitempty" jsonschema:"Initial or fixed concurrent goroutines (default 8)"`
	MaxConcurrency int                  `json:"max_concurrency,omitempty" jsonschema:"Optional adaptive upper bound; defaults to min(16, tasks) when concurrency is unset"`
	Policy         string               `json:"policy,omitempty" jsonschema:"Failure policy: all (default), fail_fast, or best_effort"`
	TimeoutMS      int                  `json:"timeout_ms,omitempty" jsonschema:"Optional overall wall-clock timeout in milliseconds"`
	Tasks          []GoroutinesTaskSpec `json:"tasks" jsonschema:"Non-empty DAG of concurrent tasks"`
}

// GoroutinesResult summarizes every task's outcome plus auto-format and lint results over touched repo files.
type GoroutinesResult struct {
	Schema     int                             `json:"schema"`
	Status     status.WorkStatus               `json:"status"`
	DurationMS int64                           `json:"duration_ms"`
	LimitFinal int                             `json:"limit_final,omitempty"`
	LimitMax   int                             `json:"limit_max,omitempty"`
	Scaled     int64                           `json:"scaled,omitempty"`
	Outputs    map[string]any                  `json:"outputs,omitempty"`
	Tasks      []workflow.ConcurrentTaskRecord `json:"tasks"`
	Formatted  []string                        `json:"formatted,omitempty"`
	Lint       []string                        `json:"lint,omitempty"`
	Error      string                          `json:"error,omitempty"`
}

// ExecGoroutines executes req concurrently in Go goroutines on hub, polishing touched repo files once at the end.
func (h *Hub) ExecGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	policy, err := parseGoroutinesPolicy(req.Policy)
	if err != nil {
		return GoroutinesResult{}, err
	}
	if len(req.Tasks) == 0 {
		return GoroutinesResult{}, errors.New("goroutines request requires at least one task")
	}
	tasks, needBridge, mayWrite, err := h.buildGoroutineTasks(req.Tasks)
	if err != nil {
		return GoroutinesResult{}, err
	}
	var baseEnv []string
	if needBridge {
		if baseEnv, err = h.bridgeEnv(); err != nil {
			return GoroutinesResult{}, err
		}
	}
	return h.runConcurrentAgent(ctx, req, policy, tasks, baseEnv, mayWrite)
}

func resolveGoroutinesBounds(req GoroutinesRequest) (minC, initC, maxC int, cooldown time.Duration) {
	initC = req.Concurrency
	maxC = req.MaxConcurrency
	if initC <= 0 {
		initC = min(defaultGoroutinesConcurrency, len(req.Tasks))
		if maxC > 0 {
			initC = min(initC, maxC)
		}
		if maxC <= 0 && len(req.Tasks) > 4 {
			maxC = min(16, len(req.Tasks))
		}
	}
	if maxC > initC {
		minC = min(initC, 2)
		cooldown = 250 * time.Millisecond
	}
	return minC, initC, maxC, cooldown
}

func (h *Hub) runConcurrentAgent(
	ctx context.Context, req GoroutinesRequest, policy workflow.ParallelPolicy,
	tasks []goroutineBoundTask, baseEnv []string, mayWrite bool,
) (GoroutinesResult, error) {
	minC, conc, maxC, cooldown := resolveGoroutinesBounds(req)
	var timeout time.Duration
	if req.TimeoutMS > 0 {
		timeout = min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	}
	wfTasks := make([]workflow.ConcurrentTask, len(tasks))
	for i, bt := range tasks {
		wfTasks[i] = bt.toWorkflowTask(baseEnv)
	}
	agent := workflow.NewConcurrentAgent("codemode-goroutines", workflow.ConcurrentAgentConfig{
		Policy:         policy,
		MinConcurrency: minC,
		Concurrency:    conc,
		MaxConcurrency: maxC,
		Cooldown:       cooldown,
		Timeout:        timeout,
		Capabilities:   workflow.HandlerCapabilities{LLM: h.opts.Prompt},
	}, wfTasks...)
	started := time.Now()
	var cwd string
	if mayWrite {
		cwd, _ = os.Getwd()
	}
	st, runErr := agent.Execute(ctx, nil)
	if runErr != nil && len(st.Records) == 0 && ctx.Err() == nil {
		return GoroutinesResult{}, runErr
	}
	res := GoroutinesResult{
		Schema:     ScriptSchema,
		Status:     goroutinesWorkStatus(st.Records, runErr),
		DurationMS: time.Since(started).Milliseconds(),
		Outputs:    st.Outputs,
		Tasks:      st.Records,
	}
	if aStats, ok := agent.AdaptiveStats(); ok {
		res.LimitFinal, res.LimitMax, res.Scaled = aStats.Limit, aStats.Max, aStats.Scaled
	}
	if runErr != nil {
		res.Error = runErr.Error()
	}
	if mayWrite && cwd != "" && anyPassedRecord(st.Records) {
		res.Formatted, res.Lint = polishTouched(ctx, cwd, started)
	}
	return res, nil
}

type goroutineBoundTask struct {
	spec GoroutinesTaskSpec
	hub  *Hub
}

func (h *Hub) buildGoroutineTasks(specs []GoroutinesTaskSpec) ([]goroutineBoundTask, bool, bool, error) {
	out := make([]goroutineBoundTask, len(specs))
	needBridge, mayWrite := false, false
	for i, sp := range specs {
		sp.Key = cmp.Or(strings.TrimSpace(sp.Key), fmt.Sprintf("task-%d", i+1))
		if countTaskActions(sp) != 1 {
			return nil, false, false, fmt.Errorf("task %q must set exactly one of script, call, slice, or prompt", sp.Key)
		}
		rule, err := workflow.ParseTriggerRule(sp.TriggerRule)
		if err != nil {
			return nil, false, false, fmt.Errorf("task %q: %w", sp.Key, err)
		}
		if sp.Retries < 0 {
			return nil, false, false, fmt.Errorf("task %q: retries must be >= 0", sp.Key)
		}
		sp.TriggerRule = string(rule)
		hasScript := strings.TrimSpace(sp.Script) != ""
		if hasScript {
			needBridge = true
			if !sp.ReadOnly {
				mayWrite = true
			}
		} else if call := strings.TrimSpace(sp.Call); call != "" {
			if !sp.ReadOnly && !h.isReadOnlyCall(call) {
				mayWrite = true
			}
		} else if len(sp.Owns) == 0 {
			sp.ReadOnly = true
		}
		out[i] = goroutineBoundTask{spec: sp, hub: h}
	}
	return out, needBridge, mayWrite, nil
}

func (h *Hub) isReadOnlyCall(target string) bool {
	srv, tool, ok := strings.Cut(target, ".")
	if !ok {
		return false
	}
	srv = strings.TrimPrefix(strings.TrimSpace(srv), "mcp:")
	h.mu.Lock()
	c := h.conns[srv]
	h.mu.Unlock()
	if c == nil {
		return false
	}
	fn, ok := c.tools[strings.TrimSpace(tool)]
	return ok && fn.Spec().Access == capability.AccessRead
}

func countTaskActions(sp GoroutinesTaskSpec) int {
	n := 0
	if strings.TrimSpace(sp.Script) != "" {
		n++
	}
	if strings.TrimSpace(sp.Call) != "" {
		n++
	}
	if sp.Slice != nil {
		n++
	}
	if strings.TrimSpace(sp.Prompt) != "" {
		n++
	}
	return n
}

func (bt goroutineBoundTask) toWorkflowTask(baseEnv []string) workflow.ConcurrentTask {
	sp := bt.spec
	return workflow.ConcurrentTask{
		Key:        sp.Key,
		After:      sp.After,
		Owns:       sp.Owns,
		ReadOnly:   sp.ReadOnly,
		Trigger:    workflow.TriggerRule(sp.TriggerRule),
		Retries:    sp.Retries,
		RetryDelay: time.Duration(sp.RetryDelayMS) * time.Millisecond,
		Run: func(ctx context.Context, in workflow.ConcurrentTaskInput) (any, error) {
			return bt.exec(ctx, in, baseEnv)
		},
	}
}

func (bt goroutineBoundTask) exec(
	ctx context.Context, in workflow.ConcurrentTaskInput, baseEnv []string,
) (any, error) {
	sp := bt.spec
	if sp.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, min(time.Duration(sp.TimeoutMS)*time.Millisecond, scriptMaxTimeout))
		defer cancel()
	}
	switch {
	case strings.TrimSpace(sp.Script) != "":
		return execGoroutineScript(ctx, sp, in.Deps, baseEnv)
	case strings.TrimSpace(sp.Call) != "":
		srv, tool, ok := strings.Cut(strings.TrimSpace(sp.Call), ".")
		if !ok || srv == "" || tool == "" {
			return nil, fmt.Errorf("invalid call %q (want <server>.<tool>)", sp.Call)
		}
		args := map[string]any{}
		for k, v := range sp.Args {
			args[k] = v
		}
		if len(in.Deps) > 0 && args["_deps"] == nil {
			args["_deps"] = in.Deps
		}
		return bt.hub.callTool(ctx, srv, tool, args)
	case sp.Slice != nil:
		return execSlice(ctx, *sp.Slice)
	default:
		if in.Caps == nil || in.Caps.LLM == nil {
			return nil, errors.New("prompt task requires an active PromptCaller")
		}
		prompt := sp.Prompt + formatPromptDeps(in.Deps)
		ans, err := in.Caps.LLM.Prompt(ctx, sp.SystemPrompt, prompt)
		if err != nil {
			return nil, err
		}
		return map[string]any{"answer": ans}, nil
	}
}

func execGoroutineScript(
	ctx context.Context, sp GoroutinesTaskSpec, deps map[string]any, baseEnv []string,
) (any, error) {
	env, cleanup, err := prepareScriptDeps(deps, baseEnv)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	res, err := execScriptRaw(ctx, ScriptRequest{
		Schema: ScriptSchema, Language: sp.Language, Script: sp.Script, TimeoutMS: sp.TimeoutMS,
	}, env, false)
	if err != nil {
		return res, err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(cmp.Or(res.Stderr, res.Stdout))
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return res, fmt.Errorf("exit %d: %s", res.ExitCode, cmp.Or(msg, "script failed"))
	}
	return res, nil
}

func parseGoroutinesPolicy(raw string) (workflow.ParallelPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(workflow.ParallelAllMustPass):
		return workflow.ParallelAllMustPass, nil
	case string(workflow.ParallelFailFast), "fail-fast":
		return workflow.ParallelFailFast, nil
	case string(workflow.ParallelBestEffort), "best-effort":
		return workflow.ParallelBestEffort, nil
	default:
		return "", fmt.Errorf("invalid goroutines policy %q (want all|fail_fast|best_effort)", raw)
	}
}

func goroutinesWorkStatus(records []workflow.ConcurrentTaskRecord, runErr error) status.WorkStatus {
	if runErr != nil {
		return status.WorkFailed
	}
	for _, r := range records {
		if r.Status == status.WorkFailed || r.Status == status.WorkCanceled {
			return status.WorkFailed
		}
	}
	return status.WorkPassed
}

func anyPassedRecord(records []workflow.ConcurrentTaskRecord) bool {
	for _, r := range records {
		if r.Status == status.WorkPassed {
			return true
		}
	}
	return false
}

func registerGoroutinesTool(s *mcp.Server, hub *Hub) {
	tool := &mcp.Tool{
		Name: "run_goroutines",
		Description: "Run non-sequential tasks concurrently in Go goroutines as a barrier-free DAG inside this single agent " +
			"(no subagent cold-start overhead). Tasks declare key, optional after dependencies, optional owns path locks, " +
			"and one action: script (bash/sh/python/javascript/go, reading upstream outputs from CODEMODE_DEPS), " +
			"call (<server>.<tool>), slice (codegraph), or prompt.",
	}
	mcp.AddTool(s, tool, func(
		ctx context.Context, _ *mcp.CallToolRequest, in GoroutinesRequest,
	) (*mcp.CallToolResult, GoroutinesResult, error) {
		res, err := hub.ExecGoroutines(ctx, in)
		if err != nil {
			return nil, GoroutinesResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatGoroutinesResult(res)}},
			IsError: res.Status == status.WorkFailed,
		}, res, nil
	})
}

func formatGoroutinesResult(res GoroutinesResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "goroutines: status=%s tasks=%d duration_ms=%d", res.Status, len(res.Tasks), res.DurationMS)
	if res.Scaled > 0 && res.LimitMax > 0 {
		fmt.Fprintf(&b, " limit=%d/%d", res.LimitFinal, res.LimitMax)
	}
	if len(res.Formatted) > 0 {
		fmt.Fprintf(&b, " formatted=%s", strings.Join(res.Formatted, ","))
	}
	b.WriteByte('\n')
	for _, t := range res.Tasks {
		if t.Attempts > 1 {
			fmt.Fprintf(&b, "--- [%s] status=%s attempts=%d (%dms) ---\n", t.Key, t.Status, t.Attempts, t.DurationMS)
		} else {
			fmt.Fprintf(&b, "--- [%s] status=%s (%dms) ---\n", t.Key, t.Status, t.DurationMS)
		}
		if t.Error != "" {
			fmt.Fprintf(&b, "error: %s\n", t.Error)
		}
		appendTaskSummary(&b, t.Output)
	}
	return strings.TrimRight(b.String(), "\n")
}

func appendTaskSummary(b *strings.Builder, out any) {
	switch v := out.(type) {
	case nil:
	case ScriptResult:
		if s := strings.TrimSpace(v.Stdout); s != "" {
			b.WriteString(s + "\n")
		}
		if s := strings.TrimSpace(v.Stderr); s != "" {
			b.WriteString("[stderr] " + s + "\n")
		}
	default:
		raw, err := json.Marshal(v)
		if err == nil && len(raw) > 0 && string(raw) != "null" {
			b.WriteString(string(raw) + "\n")
		}
	}
}

func (h *Hub) handleRPCGoroutines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req GoroutinesRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := h.ExecGoroutines(r.Context(), req)
	if err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, res)
}
