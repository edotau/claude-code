package cli

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/eval"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/docsweep"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/web"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	webCacheTTL      = 5 * time.Minute
	sharedToolCacheN = 128
)

var (
	sharedToolsOnce sync.Once
	sharedToolsReg  *toolset.Registry
)

// sharedToolRegistry returns the singleton lazy-loaded toolset.Registry shared across CLI and workflows.
func sharedToolRegistry() *toolset.Registry {
	sharedToolsOnce.Do(func() {
		reg := toolset.NewRegistry(
			toolset.WithTimeout(agents.SharedToolTimeout),
			toolset.WithMaxConcurrentTools(agents.SharedToolMaxConc),
			toolset.WithToolCaching(webCacheTTL, sharedToolCacheN),
			toolset.WithMiddleware(toolset.WithRetry(2, 200*time.Millisecond)),
		)
		registerSharedTools(reg)
		sharedToolsReg = reg
	})
	return sharedToolsReg
}

func registerSharedTools(reg *toolset.Registry) {
	pool := &webSearcherPool{entries: map[string]web.Searcher{}}
	registerLazyFuncTool(reg, web.NewSearchTool(nil).Spec(), func() (capability.FunctionTool, error) {
		return providerWebSearchTool{pool: pool}, nil
	})
	registerLazyFuncTool(reg, web.NewResearchTool(nil, nil).Spec(), func() (capability.FunctionTool, error) {
		return providerWebResearchTool{pool: pool}, nil
	})
	registerLazyFuncTool(reg, web.NewFetchTool(nil).Spec(), func() (capability.FunctionTool, error) {
		return web.NewFetchTool(nil), nil
	})
	registerLazyFuncTool(reg, browser.NewStatusTool().Spec(), func() (capability.FunctionTool, error) {
		return browser.NewStatusTool(), nil
	})
	registerLazyFuncTool(reg, browser.NewProbeTool().Spec(), func() (capability.FunctionTool, error) {
		return browser.NewProbeTool(), nil
	})
	registerLazyFuncTool(reg, browser.NewOpenTool().Spec(), func() (capability.FunctionTool, error) {
		return browser.NewOpenTool(), nil
	})
	registerSharedMemoryAndAnalyzeTools(reg)
}

func registerSharedMemoryAndAnalyzeTools(reg *toolset.Registry) {
	registerLazyFuncTool(reg, bank.NewRecallTool(nil).Spec(), func() (capability.FunctionTool, error) {
		return bank.NewRecallTool(workflow.MemoryFromContext), nil
	})
	registerLazyFuncTool(reg, bank.NewReindexTool().Spec(), func() (capability.FunctionTool, error) {
		return bank.NewReindexTool(), nil
	})
	registerLazyFuncTool(reg, bank.NewStaleTool().Spec(), func() (capability.FunctionTool, error) {
		return bank.NewStaleTool(workflow.MemoryFromContext), nil
	})
	registerLazyFuncTool(reg, bank.NewRememberTool(nil).Spec(), func() (capability.FunctionTool, error) {
		return bank.NewRememberTool(workflow.WorkingMemoryFromContext), nil
	})
	registerLazyFuncTool(reg, bank.NewArchiveTool().Spec(), func() (capability.FunctionTool, error) {
		return bank.NewArchiveTool(), nil
	})
	registerLazyFuncTool(reg, analyze.NewCheckMarkdownTool().Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewCheckMarkdownTool(), nil
	})
	registerLazyFuncTool(reg, analyze.NewBenchTool(nil).Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewBenchTool(benchHostProbe), nil
	})
	registerLazyFuncTool(reg, analyze.NewVerifyTool().Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewVerifyTool(), nil
	})
	registerLazyFuncTool(reg, analyze.NewScanCommentsTool().Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewScanCommentsTool(), nil
	})
	registerLazyFuncTool(reg, analyze.NewCheckCommentsTool().Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewCheckCommentsTool(), nil
	})
	registerLazyFuncTool(reg, plan.NewCheckPlansTool().Spec(), func() (capability.FunctionTool, error) {
		return plan.NewCheckPlansTool(), nil
	})
}

func registerLazyFuncTool(
	reg *toolset.Registry, spec capability.ToolSpec, loader func() (capability.FunctionTool, error),
) {
	_ = reg.RegisterLazy(spec, loader)
}

type providerWebSearchTool struct{ pool *webSearcherPool }

func (providerWebSearchTool) Name() string              { return web.ToolNameSearch }
func (providerWebSearchTool) Spec() capability.ToolSpec { return web.NewSearchTool(nil).Spec() }
func (providerWebSearchTool) InputSchema() map[string]any {
	return web.NewSearchTool(nil).InputSchema()
}
func (t providerWebSearchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	provider, _ := args["provider"].(string)
	searcher, err := t.pool.Get(ctx, provider)
	if err != nil {
		return nil, err
	}
	return web.NewSearchTool(searcher).Call(ctx, args)
}

type providerWebResearchTool struct{ pool *webSearcherPool }

func (providerWebResearchTool) Name() string { return web.ToolNameResearch }
func (providerWebResearchTool) Spec() capability.ToolSpec {
	return web.NewResearchTool(nil, nil).Spec()
}
func (providerWebResearchTool) InputSchema() map[string]any {
	return web.NewResearchTool(nil, nil).InputSchema()
}
func (t providerWebResearchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	provider, _ := args["provider"].(string)
	searcher, err := t.pool.Get(ctx, provider)
	if err != nil {
		return nil, err
	}
	return web.NewResearchTool(searcher, nil).Call(ctx, args)
}

// defaultWorkflowBuiltins binds workflow-native typed stages; FunctionTools resolve directly via Engine.Tools.
func defaultWorkflowBuiltins(gb GraphBackend) *workflow.Registry {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	reg := workflow.NewRegistry()
	workflow.RegisterGraphBuiltins(reg, gb)
	lane.RegisterBuiltins(reg)
	plan.RegisterBuiltins(reg, resolvePlanPaths, withPreflight)
	review.RegisterBuiltins(reg, review.BuiltinDeps{
		Querier: gb,
		Loop: func(ctx context.Context, cfg review.Config, want int, pre *review.Preflight) (subagents.Review, error) {
			return execReviewLoopWith(ctx, cfg, want, gb, pre)
		},
	})
	workflow.RegisterTyped(reg, "review.async_loop",
		"spawn detached single-agent review-fix loop in one reused worktree without blocking sequential tasks",
		runReviewAsyncLoopBuiltin)
	registerFunctionToolBuiltin(reg, analyze.NewBenchTool(benchHostProbe))
	registerFunctionToolBuiltin(reg, analyze.NewVerifyTool())
	workflow.RegisterTyped(reg, "analyze.snapshot", "record the working tree as a git tree before a benchmark edit", analyze.Snapshot)
	workflow.RegisterTyped(reg, "analyze.settle",
		"keep a benchmark edit the gate proved better, else save it as a patch and undo it", analyze.Settle)
	registerFunctionToolBuiltin(reg, analyze.NewScanCommentsTool())
	registerFunctionToolBuiltin(reg, analyze.NewCheckCommentsTool())
	docsweep.RegisterBuiltins(reg, gb)
	doctor.RegisterValidateBuiltins(reg)
	eval.RegisterBuiltins(reg, eval.BuiltinDeps{
		Tools:    sharedToolRegistry(),
		Resolve:  gateway.ResolveOverlay,
		Builtins: func() map[string]workflow.Handler { return reg.Handlers() },
		NewExec: func() (workflow.Executor, func()) {
			sr := newStepRunner()
			return sr, sr.Close
		},
		Programs: builtinWorkflowPrograms,
	})
	return reg
}

func builtinWorkflowPrograms() []*skilldoc.Doc {
	return []*skilldoc.Doc{
		workflow.BenchmarkProgram(),
		lane.CodegraphProgram(),
		workflow.DocSweepProgram(),
		review.EvaluateProgram(),
		workflow.ValidateProgram(),
	}
}

func loadWorkflowProgram(target string) (*skilldoc.Doc, error) {
	return workflow.LoadDocWith(target, builtinWorkflowPrograms()...)
}

func registerFunctionToolBuiltin(reg *workflow.Registry, t capability.FunctionTool) {
	reg.Register(t.Name(), t.Spec().Description, func(ctx context.Context, _ skilldoc.Stage, in workflow.Vars) (any, error) {
		return t.Call(ctx, map[string]any(in))
	})
}

type workflowBuiltinItem struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Source  string `json:"source"`
}

// listAllWorkflowBuiltins unions workflow-native builtins with registered FunctionTools on sharedToolRegistry().
func listAllWorkflowBuiltins(gb GraphBackend) []workflowBuiltinItem {
	byName := map[string]workflowBuiltinItem{}
	for _, it := range defaultWorkflowBuiltins(gb).List() {
		byName[it.Name] = workflowBuiltinItem{Name: it.Name, Summary: it.Summary, Source: "go"}
	}
	for _, spec := range sharedToolRegistry().List() {
		if existing, exists := byName[spec.Name]; exists {
			existing.Source = "go (shadows tool)"
			byName[spec.Name] = existing
			continue
		}
		byName[spec.Name] = workflowBuiltinItem{Name: spec.Name, Summary: spec.Description, Source: "tool"}
	}
	out := slices.Collect(maps.Values(byName))
	slices.SortFunc(out, func(a, b workflowBuiltinItem) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// webSearcherPool caches provider client construction only; TTL response caching lives solely in toolset.Registry.
type webSearcherPool struct {
	mu      sync.Mutex
	entries map[string]web.Searcher
}

func (p *webSearcherPool) Get(ctx context.Context, provider string) (web.Searcher, error) {
	key := strings.ToLower(strings.TrimSpace(provider))
	if key == "" {
		key = "auto"
	}
	p.mu.Lock()
	c, ok := p.entries[key]
	p.mu.Unlock()
	if ok {
		return c, nil
	}
	created, err := gateway.NewWebSearcher(ctx, key)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if existing, exists := p.entries[key]; exists {
		p.mu.Unlock()
		return existing, nil
	}
	p.entries[key] = created
	p.mu.Unlock()
	return created, nil
}
