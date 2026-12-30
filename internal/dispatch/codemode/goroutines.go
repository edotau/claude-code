package codemode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/workflow"
)

// DepsEnv carries JSON-encoded upstream After task outputs into script children of run_goroutines.
const DepsEnv = "CODEMODE_DEPS"

const defaultGoroutinesConcurrency = 8

// GoroutinesTaskSpec defines one node in a single-agent barrier-free goroutines task DAG.
type GoroutinesTaskSpec struct {
	Key          string               `json:"key" jsonschema:"Unique task key referenced by downstream after lists"`
	After        []string             `json:"after,omitempty" jsonschema:"Upstream task keys that must pass before this task starts"`
	Owns         []string             `json:"owns,omitempty" jsonschema:"File or directory paths this task writes; conflicting writers serialize"`
	Reads        []string             `json:"reads,omitempty" jsonschema:"File or directory paths read; shares with readers and serializes around writers"`
	Locks        []string             `json:"locks,omitempty" jsonschema:"Named exclusive mutex keys (e.g. git-index, go-build); tasks sharing a lock serialize"`
	ReadOnly     bool                 `json:"read_only,omitempty" jsonschema:"True when the task makes no file edits"`
	Speculate    bool                 `json:"speculate,omitempty" jsonschema:"Read-only speculative branch runnable alongside gating checks"`
	Language     string               `json:"language,omitempty" jsonschema:"Script language: bash (default), sh, python, javascript, or go"`
	Script       string               `json:"script,omitempty" jsonschema:"Inline script body; upstream outputs arrive as JSON in CODEMODE_DEPS"`
	Call         string               `json:"call,omitempty" jsonschema:"Upstream MCP tool target as <server>.<tool>"`
	Args         map[string]any       `json:"args,omitempty" jsonschema:"JSON arguments passed to call"`
	Slice        *mcpGraphSliceArgs   `json:"slice,omitempty" jsonschema:"In-process codegraph slice query"`
	Read         *GoroutineReadSpec   `json:"read,omitempty" jsonschema:"Zero-fork bounded file or line-range read"`
	Grep         *GoroutineGrepSpec   `json:"grep,omitempty" jsonschema:"Zero-fork regex or literal line scan"`
	Glob         *GoroutineGlobSpec   `json:"glob,omitempty" jsonschema:"Zero-fork file glob walk"`
	Select       *GoroutineSelectSpec `json:"select,omitempty" jsonschema:"Zero-fork in-memory reducer/projector over upstream after outputs"`
	Prompt       string               `json:"prompt,omitempty" jsonschema:"Direct single-agent model prompt without spawning a CLI subagent"`
	SystemPrompt string               `json:"system_prompt,omitempty" jsonschema:"Optional system prompt paired with prompt"`
	Over         string               `json:"over,omitempty" jsonschema:"Upstream key or key.field array to fan out across in one turn"`
	TriggerRule  string               `json:"trigger_rule,omitempty" jsonschema:"Trigger rule: none_failed, all_success, none_failed_min_one_success, all_done, one_failed, one_failed_eager, first_success, or quorum"`
	Quorum       int                  `json:"quorum,omitempty" jsonschema:"Parent pass count threshold when trigger_rule is quorum"`
	RaceGroup    string               `json:"race_group,omitempty" jsonschema:"Scoped race group; cancels losing siblings after first_k winners"`
	FirstK       int                  `json:"first_k,omitempty" jsonschema:"Winner count before canceling remaining tasks in race_group (default 1)"`
	HedgeAfterMS int                  `json:"hedge_after_ms,omitempty" jsonschema:"Launch hedged backup attempt when primary exceeds this duration in ms"`
	DedupeKey    string               `json:"dedupe_key,omitempty" jsonschema:"Singleflight deduplication key across tasks (or auto for canonical read-only hash)"`
	Pool         string               `json:"pool,omitempty" jsonschema:"Resource pool: cpu, io, proc, or llm"`
	Retries      int                  `json:"retries,omitempty" jsonschema:"Bounded retry count on failure (0..5) with exponential backoff"`
	RetryDelayMS int                  `json:"retry_delay_ms,omitempty" jsonschema:"Initial retry backoff delay in milliseconds (default 500)"`
	TimeoutMS    int                  `json:"timeout_ms,omitempty" jsonschema:"Optional per-task timeout in milliseconds"`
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
	Cwd            string               `json:"cwd,omitempty" jsonschema:"Optional working directory for relative paths and scripts (defaults to session cwd)"`
	Concurrency    int                  `json:"concurrency,omitempty" jsonschema:"Initial or fixed concurrent goroutines (default 8)"`
	MaxConcurrency int                  `json:"max_concurrency,omitempty" jsonschema:"Optional adaptive upper bound; defaults to min(16, tasks) when concurrency is unset"`
	PoolLimits     map[string]int       `json:"pool_limits,omitempty" jsonschema:"Optional per-pool concurrency caps (e.g. cpu, io, proc, llm)"`
	Policy         string               `json:"policy,omitempty" jsonschema:"Failure policy: all (default), fail_fast, or best_effort"`
	TimeoutMS      int                  `json:"timeout_ms,omitempty" jsonschema:"Optional overall wall-clock timeout in milliseconds (max 600000)"`
	MaxOutputBytes int                  `json:"max_output_bytes,omitempty" jsonschema:"Inline bytes shared by all task outputs (default 16384, -1 uncut); the rest is indexed into ctx_search"`
	Detach         bool                 `json:"detach,omitempty" jsonschema:"Run asynchronously in background and return future_id immediately"`
	AwaitID        string               `json:"await_id,omitempty" jsonschema:"Await a previously detached future_id and return its result"`
	Tasks          []GoroutinesTaskSpec `json:"tasks,omitempty" jsonschema:"DAG of concurrent tasks (required unless await_id is set)"`
}

// GoroutinesResult summarizes every task's outcome, DAG concurrency metrics, and auto-format/lint results.
type GoroutinesResult struct {
	Schema      int                             `json:"schema"`
	Status      status.WorkStatus               `json:"status"`
	Description string                          `json:"description,omitempty"`
	FutureID    string                          `json:"future_id,omitempty"`
	DurationMS  int64                           `json:"duration_ms"`
	LimitFinal  int                             `json:"limit_final,omitempty"`
	LimitMax    int                             `json:"limit_max,omitempty"`
	Scaled      int64                           `json:"scaled,omitempty"`
	Metrics     *workflow.DAGMetrics            `json:"metrics,omitempty"`
	Outputs     map[string]any                  `json:"outputs,omitempty"`
	Tasks       []workflow.ConcurrentTaskRecord `json:"tasks"`
	Formatted   []string                        `json:"formatted,omitempty"`
	Lint        []string                        `json:"lint,omitempty"`
	Error       string                          `json:"error,omitempty"`
}

// ExecGoroutines executes req concurrently in Go goroutines on hub, polishing touched repo files once at the end.
func (h *Hub) ExecGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	if strings.TrimSpace(req.AwaitID) != "" {
		return h.awaitDetachedGoroutines(ctx, req.AwaitID, req.TimeoutMS)
	}
	if req.Detach {
		if len(req.Tasks) == 0 {
			return GoroutinesResult{}, errors.New("goroutines request requires at least one task")
		}
		return h.startDetachedGoroutines(ctx, req)
	}
	policy, err := parseGoroutinesPolicy(req.Policy)
	if err != nil {
		return GoroutinesResult{}, err
	}
	if len(req.Tasks) == 0 {
		return GoroutinesResult{}, errors.New("goroutines request requires at least one task")
	}
	cwd := effectiveCwd(req.Cwd)
	tasks, needBridge, mayWrite, err := h.buildGoroutineTasks(cwd, req.Tasks)
	if err != nil {
		return GoroutinesResult{}, err
	}
	var baseEnv []string
	if needBridge {
		if baseEnv, err = h.bridgeEnv(); err != nil {
			return GoroutinesResult{}, err
		}
	}
	return h.runConcurrentAgent(ctx, req, cwd, policy, tasks, baseEnv, mayWrite)
}

func resolveGoroutinesBounds(req GoroutinesRequest) (minC, initC, maxC int, cooldown time.Duration) {
	procs := runtime.GOMAXPROCS(0)
	initC, maxC = req.Concurrency, req.MaxConcurrency
	if initC <= 0 {
		baseInit := min(max(4, procs), defaultGoroutinesConcurrency)
		initC = min(baseInit, len(req.Tasks))
		if maxC > 0 {
			initC = min(initC, maxC)
		}
		if maxC <= 0 && len(req.Tasks) > 4 {
			maxCap := min(16, max(defaultGoroutinesConcurrency, procs*2))
			maxC = min(maxCap, len(req.Tasks))
		}
	}
	if maxC > initC {
		minC = min(initC, 2)
		cooldown = 25 * time.Millisecond
	}
	return minC, initC, maxC, cooldown
}

func resolveGoroutinesPoolLimits(explicit map[string]int, tasks []goroutineBoundTask) map[string]int {
	hasSubproc := false
	for _, bt := range tasks {
		if strings.TrimSpace(bt.spec.Script) != "" || bt.spec.Pool == "proc" || bt.spec.Pool == "cpu" {
			hasSubproc = true
			break
		}
	}
	if !hasSubproc {
		return explicit
	}
	procCap := min(8, max(4, runtime.GOMAXPROCS(0)/2))
	out := make(map[string]int, len(explicit)+2)
	maps.Copy(out, explicit)
	if out["proc"] <= 0 {
		out["proc"] = procCap
	}
	if out["cpu"] <= 0 {
		out["cpu"] = procCap
	}
	return out
}

func (h *Hub) runConcurrentAgent(
	ctx context.Context, req GoroutinesRequest, cwd string, policy workflow.ParallelPolicy,
	tasks []goroutineBoundTask, baseEnv []string, mayWrite bool,
) (GoroutinesResult, error) {
	agent := h.newGoroutinesAgent(req, policy, tasks, baseEnv)
	started := time.Now()
	st, runErr := agent.Execute(ctx, nil)
	if runErr != nil && len(st.Records) == 0 && ctx.Err() == nil {
		return GoroutinesResult{}, runErr
	}
	res := GoroutinesResult{
		Schema: ScriptSchema, Status: goroutinesWorkStatus(st.Records, runErr),
		Description: strings.TrimSpace(req.Description),
		DurationMS:  time.Since(started).Milliseconds(), Metrics: st.Metrics, Outputs: st.Outputs, Tasks: st.Records,
	}
	if aStats, ok := agent.AdaptiveStats(); ok {
		res.LimitFinal, res.LimitMax, res.Scaled = aStats.Limit, aStats.Max, aStats.Scaled
	}
	if runErr != nil {
		res.Error = runErr.Error()
	}
	if mayWrite && cwd != "" && anyPassedRecord(st.Records) {
		res.Formatted, res.Lint = h.polishGoroutinesRun(ctx, cwd, started, tasks)
	}
	return res, nil
}

func (h *Hub) polishGoroutinesRun(
	ctx context.Context, cwd string, started time.Time, tasks []goroutineBoundTask,
) ([]string, []string) {
	owned := collectExplicitWriteScopes(tasks)
	lockTargets := owned
	if len(lockTargets) == 0 {
		lockTargets = []string{"."}
	}
	relHub, err := h.leases.acquire(ctx, hubLeaseKeys(cwd, lockTargets, nil, false))
	if err != nil {
		return nil, nil
	}
	defer relHub()
	relProc, err := acquireProcessLocks(ctx, cwd, lockTargets)
	if err != nil {
		return nil, nil
	}
	defer relProc()
	return polishTouchedScoped(ctx, cwd, started, owned)
}

func collectExplicitWriteScopes(tasks []goroutineBoundTask) []string {
	var out []string
	for _, bt := range tasks {
		if bt.spec.ReadOnly {
			continue
		}
		found := false
		for _, own := range bt.spec.Owns {
			if strings.HasPrefix(own, workflow.ExclusiveLockPrefix) {
				continue
			}
			if own == "." || own == "" {
				return nil
			}
			found = true
			if !slices.Contains(out, own) {
				out = append(out, own)
			}
		}
		if !found {
			return nil
		}
	}
	return out
}

func (h *Hub) newGoroutinesAgent(
	req GoroutinesRequest, policy workflow.ParallelPolicy, tasks []goroutineBoundTask, baseEnv []string,
) *workflow.ConcurrentAgent {
	minC, conc, maxC, cooldown := resolveGoroutinesBounds(req)
	poolLimits := resolveGoroutinesPoolLimits(req.PoolLimits, tasks)
	var timeout time.Duration
	if req.TimeoutMS > 0 {
		timeout = min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	}
	wfTasks := make([]workflow.ConcurrentTask, len(tasks))
	limits := newGoroutineLimits(req, poolLimits, conc, maxC)
	for i, bt := range tasks {
		bt.limits = limits
		wfTasks[i] = bt.toWorkflowTask(baseEnv)
	}
	return workflow.NewConcurrentAgent("codemode-goroutines", workflow.ConcurrentAgentConfig{
		Policy: policy, MinConcurrency: minC, Concurrency: conc, MaxConcurrency: maxC,
		PoolLimits: poolLimits, Cooldown: cooldown, Timeout: timeout,
		Capabilities: workflow.HandlerCapabilities{LLM: h.opts.Prompt},
	}, wfTasks...)
}

type goroutineBoundTask struct {
	spec   GoroutinesTaskSpec
	hub    *Hub
	cwd    string
	limits *goroutineLimits
}

type goroutineLimits struct {
	total chan struct{}
	pools map[string]chan struct{}
}

func newGoroutineLimits(req GoroutinesRequest, pools map[string]int, initial, upper int) *goroutineLimits {
	limit := max(initial, upper, 1)
	if req.Concurrency <= 0 {
		limit = max(limit, defaultGoroutinesConcurrency)
		if req.MaxConcurrency > 0 {
			limit = min(limit, req.MaxConcurrency)
		}
	}
	out := &goroutineLimits{total: make(chan struct{}, limit), pools: make(map[string]chan struct{}, len(pools))}
	for key, n := range pools {
		if n > 0 {
			out.pools[key] = make(chan struct{}, n)
		}
	}
	return out
}

func (l *goroutineLimits) acquire(ctx context.Context, pool string) (func(), error) {
	if l == nil {
		return func() {}, ctx.Err()
	}
	relPool, err := acquireGoroutineSlot(ctx, l.pools[pool])
	if err != nil {
		return nil, err
	}
	relTotal, err := acquireGoroutineSlot(ctx, l.total)
	if err != nil {
		relPool()
		return nil, err
	}
	return func() { relTotal(); relPool() }, nil
}

func acquireGoroutineSlot(ctx context.Context, sem chan struct{}) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sem == nil {
		return func() {}, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	}
}

func (h *Hub) buildGoroutineTasks(cwd string, specs []GoroutinesTaskSpec) ([]goroutineBoundTask, bool, bool, error) {
	out := make([]goroutineBoundTask, len(specs))
	needBridge, mayWrite := false, false
	for i, sp := range specs {
		sp.Key = cmp.Or(strings.TrimSpace(sp.Key), fmt.Sprintf("task-%d", i+1))
		if countTaskActions(sp) != 1 {
			return nil, false, false, fmt.Errorf("task %q must set exactly one of script, call, slice, read, grep, glob, select, or prompt", sp.Key)
		}
		rule, err := workflow.ParseTriggerRule(sp.TriggerRule)
		if err != nil {
			return nil, false, false, fmt.Errorf("task %q: %w", sp.Key, err)
		}
		if sp.Retries < 0 {
			return nil, false, false, fmt.Errorf("task %q: retries must be >= 0", sp.Key)
		}
		sp.TriggerRule = string(rule)
		autoDeriveReads(&sp)
		writes := classifyTaskAccess(&sp, h, &needBridge)
		if sp.Speculate && writes {
			return nil, false, false, fmt.Errorf("speculative task %q must be read-only", sp.Key)
		}
		sp.Owns, sp.Reads = normalizeTaskLeases(cwd, sp.Owns, sp.Reads, sp.Locks, writes)
		if writes {
			mayWrite = true
		}
		if strings.EqualFold(strings.TrimSpace(sp.DedupeKey), "auto") && sp.ReadOnly {
			sp.DedupeKey = autoDedupeKey(sp)
		}
		out[i] = goroutineBoundTask{spec: sp, hub: h, cwd: cwd}
	}
	return out, needBridge, mayWrite, nil
}

func autoDeriveReads(sp *GoroutinesTaskSpec) {
	if len(sp.Reads) > 0 {
		return
	}
	switch {
	case sp.Read != nil:
		if p := strings.TrimSpace(sp.Read.Path); p != "" && p != "$item" {
			sp.Reads = []string{p}
		} else if strings.TrimSpace(sp.Over) != "" {
			sp.Reads = []string{"."}
		}
	case sp.Grep != nil:
		if len(sp.Grep.Paths) > 0 {
			sp.Reads = slices.Clone(sp.Grep.Paths)
		} else {
			sp.Reads = []string{"."}
		}
	case sp.Glob != nil:
		sp.Reads = []string{cmp.Or(strings.TrimSpace(sp.Glob.Path), ".")}
	case sp.Slice != nil:
		sp.Reads = []string{cmp.Or(strings.TrimSpace(sp.Slice.Root), ".")}
	}
}

func classifyTaskAccess(sp *GoroutinesTaskSpec, h *Hub, needBridge *bool) bool {
	if strings.TrimSpace(sp.Script) != "" {
		*needBridge = true
		return !sp.ReadOnly
	}
	if call := strings.TrimSpace(sp.Call); call != "" {
		if sp.ReadOnly || h.isReadOnlyCall(call) {
			sp.ReadOnly = true
			return false
		}
		return true
	}
	if len(sp.Owns) == 0 {
		sp.ReadOnly = true
		return false
	}
	return !sp.ReadOnly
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
	for _, set := range []bool{
		strings.TrimSpace(sp.Script) != "",
		strings.TrimSpace(sp.Call) != "",
		sp.Slice != nil,
		sp.Read != nil,
		sp.Grep != nil,
		sp.Glob != nil,
		sp.Select != nil,
		strings.TrimSpace(sp.Prompt) != "",
	} {
		if set {
			n++
		}
	}
	return n
}

func defaultWeightAndPool(sp GoroutinesTaskSpec) (int, string) {
	switch {
	case strings.TrimSpace(sp.Prompt) != "":
		return 10, cmp.Or(strings.TrimSpace(sp.Pool), "llm")
	case strings.TrimSpace(sp.Script) != "":
		return 5, cmp.Or(strings.TrimSpace(sp.Pool), "proc")
	case strings.TrimSpace(sp.Call) != "":
		return 3, cmp.Or(strings.TrimSpace(sp.Pool), "io")
	default:
		return 1, cmp.Or(strings.TrimSpace(sp.Pool), "io")
	}
}

func (bt goroutineBoundTask) toWorkflowTask(baseEnv []string) workflow.ConcurrentTask {
	sp := bt.spec
	weight, pool := defaultWeightAndPool(sp)
	var taskTimeout time.Duration
	if sp.TimeoutMS > 0 {
		taskTimeout = min(time.Duration(sp.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	}
	return workflow.ConcurrentTask{
		Key:        sp.Key,
		After:      sp.After,
		Owns:       sp.Owns,
		Reads:      sp.Reads,
		ReadOnly:   sp.ReadOnly,
		Trigger:    workflow.TriggerRule(sp.TriggerRule),
		Quorum:     sp.Quorum,
		Weight:     weight,
		Pool:       pool,
		RaceGroup:  sp.RaceGroup,
		FirstK:     sp.FirstK,
		HedgeAfter: time.Duration(max(0, sp.HedgeAfterMS)) * time.Millisecond,
		DedupeKey:  sp.DedupeKey,
		Retries:    sp.Retries,
		RetryDelay: time.Duration(sp.RetryDelayMS) * time.Millisecond,
		Timeout:    taskTimeout,
		Run: func(ctx context.Context, in workflow.ConcurrentTaskInput) (any, error) {
			return bt.exec(ctx, in, baseEnv)
		},
	}
}

func (bt goroutineBoundTask) exec(
	ctx context.Context, in workflow.ConcurrentTaskInput, baseEnv []string,
) (any, error) {
	sp := bt.spec
	lreq := hubLeaseKeys(bt.cwd, sp.Owns, sp.Reads, sp.ReadOnly)
	relHub, err := bt.hub.leases.acquire(ctx, lreq)
	if err != nil {
		return nil, err
	}
	defer relHub()
	if len(lreq.writes) > 0 {
		relProc, err := acquireProcessLocks(ctx, bt.cwd, lreq.writes)
		if err != nil {
			return nil, err
		}
		defer relProc()
	}
	if strings.TrimSpace(sp.Over) != "" {
		workers := defaultGoroutinesConcurrency
		if bt.limits != nil {
			workers = cap(bt.limits.total)
		}
		return execOverItems(ctx, sp.Over, in.Deps, workers, func(c context.Context, idx int, item any) (any, error) {
			return bt.execSingle(c, in, baseEnv, item, idx)
		})
	}
	return bt.execSingle(ctx, in, baseEnv, nil, -1)
}

func (bt goroutineBoundTask) execSingle(
	ctx context.Context, in workflow.ConcurrentTaskInput, baseEnv []string, item any, idx int,
) (any, error) {
	_, pool := defaultWeightAndPool(bt.spec)
	release, err := bt.limits.acquire(ctx, pool)
	if err != nil {
		return nil, err
	}
	defer release()
	return bt.execAction(ctx, in, baseEnv, item, idx)
}

func (bt goroutineBoundTask) execAction(
	ctx context.Context, in workflow.ConcurrentTaskInput, baseEnv []string, item any, idx int,
) (any, error) {
	sp := bt.spec
	switch {
	case strings.TrimSpace(sp.Script) != "":
		env := baseEnv
		if idx >= 0 {
			raw, _ := json.Marshal(item)
			env = append(append([]string(nil), baseEnv...), "CODEMODE_ITEM="+string(raw))
		}
		return execGoroutineScript(ctx, bt.cwd, sp, in.Deps, env)
	case strings.TrimSpace(sp.Call) != "":
		return bt.execCall(ctx, in, item, idx)
	case strings.TrimSpace(sp.Prompt) != "":
		return execPromptAction(ctx, sp, in, item, idx)
	}
	return bt.execBuiltin(ctx, in, item)
}

func (bt goroutineBoundTask) execBuiltin(ctx context.Context, in workflow.ConcurrentTaskInput, item any) (any, error) {
	release, err := proc.AcquireWorker(ctx, paths.StateDir())
	if err != nil {
		return nil, err
	}
	defer release()
	sp := bt.spec
	switch {
	case sp.Slice != nil:
		sl := *sp.Slice
		if strings.TrimSpace(sl.Root) == "" {
			sl.Root = bt.cwd
		}
		return execSlice(ctx, sl)
	case sp.Read != nil:
		return execGoroutineRead(bt.cwd, *sp.Read, item)
	case sp.Grep != nil:
		return execGoroutineGrep(ctx, bt.cwd, *sp.Grep, item)
	case sp.Glob != nil:
		return execGoroutineGlob(ctx, bt.cwd, *sp.Glob)
	case sp.Select != nil:
		return execGoroutineSelect(*sp.Select, in.Deps)
	default:
		return nil, errors.New("missing goroutine action")
	}
}

func (bt goroutineBoundTask) execCall(
	ctx context.Context, in workflow.ConcurrentTaskInput, item any, idx int,
) (any, error) {
	srv, tool, ok := strings.Cut(strings.TrimSpace(bt.spec.Call), ".")
	if !ok || srv == "" || tool == "" {
		return nil, fmt.Errorf("invalid call %q (want <server>.<tool>)", bt.spec.Call)
	}
	args := make(map[string]any, len(bt.spec.Args)+2)
	maps.Copy(args, bt.spec.Args)
	if len(in.Deps) > 0 && args["_deps"] == nil {
		args["_deps"] = in.Deps
	}
	if idx >= 0 && args["item"] == nil {
		args["item"] = item
	}
	return bt.hub.callTool(ctx, srv, tool, args)
}

func execPromptAction(
	ctx context.Context, sp GoroutinesTaskSpec, in workflow.ConcurrentTaskInput, item any, idx int,
) (any, error) {
	if in.Caps == nil || in.Caps.LLM == nil {
		return nil, errors.New("prompt task requires an active PromptCaller")
	}
	prompt := sp.Prompt + formatPromptDeps(in.Deps)
	if idx >= 0 {
		raw, _ := json.Marshal(item)
		prompt += "\n\nItem:\n" + string(raw)
	}
	ans, err := in.Caps.LLM.Prompt(ctx, sp.SystemPrompt, prompt)
	if err != nil {
		return nil, err
	}
	return map[string]any{"answer": ans}, nil
}

func execGoroutineScript(
	ctx context.Context, cwd string, sp GoroutinesTaskSpec, deps map[string]any, baseEnv []string,
) (any, error) {
	env, cleanup, err := prepareScriptDeps(deps, baseEnv)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	res, err := execScriptRaw(ctx, ScriptRequest{
		Schema: ScriptSchema, Language: sp.Language, Script: sp.Script, Cwd: cwd, TimeoutMS: sp.TimeoutMS,
	}, env, false)
	if err != nil {
		return res, err
	}
	if res.ExitCode != 0 {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		msg := cmp.Or(strings.TrimSpace(strings.TrimSpace(res.Stdout)+"\n"+res.Stderr), "script failed")
		msg = strings.ReplaceAll(strings.ReplaceAll(msg, "\r\n", "\n"), "\r", "\n")
		lines := strings.Split(msg, "\n")
		prefix := fmt.Sprintf("exit %d: ", res.ExitCode)
		budget := scriptOutputCap - len(prefix)
		msg = strings.Join(lines[tailScriptLines(lines, budget):], "; ")
		if len(msg) > budget {
			msg = strings.ToValidUTF8(msg[len(msg)-budget:], "")
		}
		return res, errors.New(prefix + msg)
	}
	return res, nil
}

// tailScriptLines returns the start index of the trailing lines that fit budget bytes, keeping at least 20.
func tailScriptLines(lines []string, budget int) int {
	start := max(0, len(lines)-20)
	size := 0
	for _, line := range lines[start:] {
		size += len(line) + 2
	}
	for start > 0 && size+len(lines[start-1])+2 <= budget {
		size += len(lines[start-1]) + 2
		start--
	}
	return start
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
		Description: "Run 2+ independent reads, searches, slices, checks or disjoint-file steps together as goroutines in this " +
			"single agent, with no subagent. Each task has a key, optional after/owns/reads/locks, and one of read, grep, glob, " +
			"select, slice, script, call or prompt. Patterns: race_group+first_k, over+select for map-reduce, hedge_after_ms or " +
			"trigger_rule one_failed_eager for slow tasks, trigger_rule quorum, reads/owns RW path leases, named locks mutexes, " +
			"dedupe_key, pool_limits, and detach/await_id for slow checks.",
	}
	mcp.AddTool(s, tool, func(
		ctx context.Context, req *mcp.CallToolRequest, in GoroutinesRequest,
	) (*mcp.CallToolResult, GoroutinesResult, error) {
		in.Cwd = mcpCallCwd(ctx, req, in.Cwd)
		res, err := hub.PreviewGoroutines(ctx, in)
		if err != nil {
			return nil, GoroutinesResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: FormatGoroutines(res)}},
			IsError: res.Status == status.WorkFailed,
		}, res, nil
	})
}

// FormatGoroutines renders a run as a status line and one text block per task.
func FormatGoroutines(res GoroutinesResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "goroutines: status=%s tasks=%d duration_ms=%d", res.Status, len(res.Tasks), res.DurationMS)
	if res.Description != "" {
		fmt.Fprintf(&b, " description=%q", res.Description)
	}
	if res.Scaled > 0 && res.LimitMax > 0 {
		fmt.Fprintf(&b, " limit=%d/%d", res.LimitFinal, res.LimitMax)
	}
	if res.FutureID != "" {
		fmt.Fprintf(&b, " future_id=%s", res.FutureID)
	}
	if res.Metrics != nil && len(res.Tasks) > 1 {
		fmt.Fprintf(&b, " parallelism=%.2fx crit_ms=%d", res.Metrics.Parallelism, res.Metrics.CriticalPathMS)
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
		if text := taskText(t.Output); text != "" {
			b.WriteString(text + "\n")
		}
	}
	if len(res.Lint) > 0 {
		fmt.Fprintf(&b, "[lint]\n%s\n", strings.Join(res.Lint, "\n"))
	}
	return strings.TrimRight(b.String(), "\n")
}
