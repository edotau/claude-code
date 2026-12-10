package cli

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/dispatch/gitx"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/web"
	"github.com/edotau/claude-code/internal/verb"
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
	registerLazyFuncTool(reg, analyze.NewCheckPlansTool().Spec(), func() (capability.FunctionTool, error) {
		return analyze.NewCheckPlansTool(), nil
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
	registerGraphBuiltins(reg, gb)
	registerLaneBuiltins(reg)
	registerPlanBuiltins(reg)
	registerReviewBuiltins(reg, gb)
	return reg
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

type graphSplitIn struct {
	Root     string     `json:"root"`
	Paths    stringList `json:"paths"`
	Targets  stringList `json:"targets"`
	By       string     `json:"by"`
	MaxParts int        `json:"max_parts"`
	MaxWaves int        `json:"max_waves"`
}

type graphSplitOut struct {
	Waves          int              `json:"waves"`
	IntraWaveEdges int              `json:"intra_wave_edges"`
	Parts          []graph.Part     `json:"parts"`
	Slices         []workflow.Slice `json:"slices"`
}

type graphImpactIn struct {
	Root    string     `json:"root"`
	Targets stringList `json:"targets"`
	Depth   int        `json:"depth"`
	Tests   bool       `json:"tests"`
}

type graphImpactOut struct {
	Hits       []graph.Hit `json:"hits"`
	Unresolved []string    `json:"unresolved,omitempty"`
	Notes      []string    `json:"notes,omitempty"`
}

type graphOverlapsIn struct {
	Root  string           `json:"root"`
	Tasks []graph.TaskOwns `json:"tasks"`
}

type graphOverlapsOut struct {
	Overlaps []graph.Overlap `json:"overlaps"`
	Count    int             `json:"count"`
}

type graphCheckIn struct {
	Root   string `json:"root"`
	Rules  string `json:"rules"`
	Waived bool   `json:"waived"`
}

type graphCheckOut struct {
	Passed     bool              `json:"passed"`
	Violations []graph.Violation `json:"violations,omitempty"`
	Waived     int               `json:"waived"`
}

type graphChunksIn struct {
	Root        string     `json:"root"`
	Targets     stringList `json:"targets"`
	TargetLines int        `json:"target_lines"`
}

type graphChunksOut struct {
	Chunks []graph.Chunk `json:"chunks"`
	Count  int           `json:"count"`
}

func resolveRepoOrErr(root string) (string, error) {
	if strings.TrimSpace(root) != "" {
		return root, nil
	}
	return paths.RepoRoot("")
}

func registerGraphBuiltins(reg *workflow.Registry, gb GraphBackend) {
	workflow.RegisterTyped(reg, "graph.split", "partition repository scope into wave-ordered disjoint parts",
		func(ctx context.Context, in graphSplitIn) (graphSplitOut, error) {
			root, err := resolveRepoOrErr(in.Root)
			if err != nil {
				return graphSplitOut{}, err
			}
			targets := in.Targets
			if len(targets) == 0 {
				targets = in.Paths
			}
			res, err := gb.Query(ctx, graph.Query{
				Op: graph.OpSplit, Root: root, Targets: targets,
				By: graph.SplitBy(in.By), MaxParts: in.MaxParts, MaxWaves: in.MaxWaves,
			}.Normalized())
			if err != nil {
				return graphSplitOut{}, err
			}
			return buildSplitOut(res.Split), nil
		})
	workflow.RegisterTyped(reg, "graph.impact", "compute blast radius hits for target files or symbols",
		func(ctx context.Context, in graphImpactIn) (graphImpactOut, error) {
			root, err := resolveRepoOrErr(in.Root)
			if err != nil {
				return graphImpactOut{}, err
			}
			res, err := gb.Query(ctx, graph.Query{
				Op: graph.OpImpact, Root: root, Targets: in.Targets, Depth: in.Depth, Tests: in.Tests,
			}.Normalized())
			if err != nil {
				return graphImpactOut{}, err
			}
			return graphImpactOut{Hits: verb.NonNilSlice(res.Hits), Unresolved: res.Unresolved, Notes: res.Notes}, nil
		})
	registerGraphCheckBuiltins(reg, gb)
}

func buildSplitOut(sp *graph.Split) graphSplitOut {
	if sp == nil {
		return graphSplitOut{Parts: []graph.Part{}, Slices: []workflow.Slice{}}
	}
	parts := verb.NonNilSlice(sp.Parts)
	slices := make([]workflow.Slice, 0, len(parts))
	for _, part := range parts {
		slices = append(slices, workflow.Slice{
			Key:  string(part.ID),
			Owns: part.Owns,
			Input: map[string]any{
				"lane": string(part.ID), "wave": part.Wave, "owns": part.Owns, "packages": part.Packages,
			},
		})
	}
	return graphSplitOut{Waves: sp.Waves, IntraWaveEdges: sp.IntraWaveEdges, Parts: parts, Slices: slices}
}

func registerGraphCheckBuiltins(reg *workflow.Registry, gb GraphBackend) {
	workflow.RegisterTyped(reg, "graph.overlaps", "detect import or call overlaps across candidate tasks",
		func(ctx context.Context, in graphOverlapsIn) (graphOverlapsOut, error) {
			root, err := resolveRepoOrErr(in.Root)
			if err != nil {
				return graphOverlapsOut{}, err
			}
			res, err := gb.Query(ctx, graph.Query{Op: graph.OpOverlaps, Root: root, Tasks: in.Tasks}.Normalized())
			if err != nil {
				return graphOverlapsOut{}, err
			}
			ov := verb.NonNilSlice(res.Overlaps)
			return graphOverlapsOut{Overlaps: ov, Count: len(ov)}, nil
		})
	workflow.RegisterTyped(reg, "graph.check", "verify downward layer rules against layers.toml",
		func(ctx context.Context, in graphCheckIn) (graphCheckOut, error) {
			root, err := resolveRepoOrErr(in.Root)
			if err != nil {
				return graphCheckOut{}, err
			}
			res, err := gb.Query(ctx, graph.Query{Op: graph.OpCheck, Root: root, Rules: in.Rules, Waived: in.Waived}.Normalized())
			if err != nil {
				return graphCheckOut{}, err
			}
			if res.Check == nil {
				return graphCheckOut{Passed: true}, nil
			}
			return graphCheckOut{Passed: len(res.Check.Violations) == 0, Violations: res.Check.Violations, Waived: res.Check.Waived}, nil
		})
	workflow.RegisterTyped(reg, "graph.chunks", "split source files into declaration-aligned scout chunks",
		func(ctx context.Context, in graphChunksIn) (graphChunksOut, error) {
			root, err := resolveRepoOrErr(in.Root)
			if err != nil {
				return graphChunksOut{}, err
			}
			res, err := gb.Query(ctx, graph.Query{
				Op: graph.OpChunks, Root: root, Targets: in.Targets, TargetLines: in.TargetLines,
			}.Normalized())
			if err != nil {
				return graphChunksOut{}, err
			}
			ch := verb.NonNilSlice(res.Chunks)
			return graphChunksOut{Chunks: ch, Count: len(ch)}, nil
		})
}

type laneCreateIn struct {
	Repo    string   `json:"repo"`
	Lane    string   `json:"lane"`
	Base    string   `json:"base"`
	Root    string   `json:"root"`
	Role    string   `json:"role"`
	Reuse   bool     `json:"reuse"`
	Parents []string `json:"parents"`
}

type laneCreateOut struct {
	WorktreeDir string `json:"worktree_dir"`
	Branch      string `json:"branch"`
	Target      string `json:"target"`
	ParentRef   string `json:"parent_ref"`
	Reused      bool   `json:"reused,omitempty"`
}

type laneGateIn struct {
	WorktreeDir string   `json:"worktree_dir"`
	Dir         string   `json:"dir"`
	Command     []string `json:"command"`
}

type laneGateOut struct {
	Passed   bool   `json:"passed"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
}

type laneTrainIn struct {
	Repo    string `json:"repo"`
	Lane    string `json:"lane"`
	Target  string `json:"target"`
	GateCmd string `json:"gate_cmd"`
	Clean   bool   `json:"clean"`
}

type laneTrainOut struct {
	Result     string `json:"result"`
	ReceiptRef string `json:"receipt_ref"`
	LedgerPath string `json:"ledger_path"`
	Landed     int    `json:"landed"`
	Ejected    int    `json:"ejected"`
}

type laneSweepIn struct {
	Repo   string `json:"repo"`
	DryRun bool   `json:"dry_run"`
}

type laneSweepOut struct {
	Removed  []string `json:"removed"`
	Branches []string `json:"branches"`
	Skipped  int      `json:"skipped"`
}

func registerLaneBuiltins(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "lane.create", "create a linked worktree lane and seed build caches",
		func(ctx context.Context, in laneCreateIn) (laneCreateOut, error) {
			repo, err := resolveRepoOrErr(in.Repo)
			if err != nil {
				return laneCreateOut{}, err
			}
			if strings.TrimSpace(in.Lane) == "" {
				return laneCreateOut{}, errors.New("lane.create requires lane name")
			}
			ln, reused, err := createOrReuseLane(ctx, repo, in.Lane, in.Base, in.Root, in.Role, in.Reuse, in.Parents)
			if err != nil {
				return laneCreateOut{}, err
			}
			out := laneCreateOut{WorktreeDir: ln.Path, Branch: ln.Branch, Target: ln.Target, Reused: reused}
			if len(in.Parents) > 0 {
				out.ParentRef = gitx.ParentRef(ln.Name)
			}
			return out, nil
		})
	workflow.RegisterTyped(reg, "lane.gate", "run build and vet readiness gate inside a lane worktree",
		func(ctx context.Context, in laneGateIn) (laneGateOut, error) {
			dir := cmp.Or(in.WorktreeDir, in.Dir)
			if dir == "" {
				return laneGateOut{}, errors.New("lane.gate requires worktree_dir")
			}
			res, err := lane.RunGate(ctx, dir, in.Command...)
			if err != nil {
				return laneGateOut{}, err
			}
			return laneGateOut{Passed: res.Passed, ExitCode: res.ExitCode, Output: res.Output}, nil
		})
	registerLaneTrainAndSweep(reg)
}

func registerLaneTrainAndSweep(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "lane.train", "enqueue lane and run the speculative merge train",
		func(ctx context.Context, in laneTrainIn) (laneTrainOut, error) {
			repo, err := resolveRepoOrErr(in.Repo)
			if err != nil {
				return laneTrainOut{}, err
			}
			target := strings.TrimPrefix(in.Target, "refs/heads/")
			if in.Lane != "" {
				entry, err := enqueueLane(ctx, repo, in.Lane, target)
				if err != nil {
					return laneTrainOut{}, err
				}
				target = entry.Ref.Target()
			}
			res, err := lane.RunTrain(ctx, lane.TrainOptions{Repo: repo, Target: target, Gate: in.GateCmd})
			if err != nil {
				return laneTrainOut{}, err
			}
			if in.Clean {
				cleanLandedLanes(ctx, repo, res.Landed, nil)
			}
			return buildTrainOut(res, in.Lane), nil
		})
	workflow.RegisterTyped(reg, "lane.sweep", "remove merged worktrees whose owner process is dead",
		func(ctx context.Context, in laneSweepIn) (laneSweepOut, error) {
			repo, err := resolveRepoOrErr(in.Repo)
			if err != nil {
				return laneSweepOut{}, err
			}
			rep, err := lane.Sweep(ctx, repo, lane.SweepOptions{DryRun: in.DryRun})
			if err != nil {
				return laneSweepOut{}, err
			}
			return laneSweepOut{
				Removed: verb.NonNilSlice(rep.Removed), Branches: verb.NonNilSlice(rep.Branches), Skipped: len(rep.Skipped),
			}, nil
		})
}

func buildTrainOut(res lane.TrainResult, laneName string) laneTrainOut {
	out := laneTrainOut{Result: "landed", Landed: len(res.Landed), Ejected: len(res.Ejected)}
	for _, r := range res.Ejected {
		if laneName == "" || string(r.Lane) == laneName {
			out.Result = "ejected"
			out.ReceiptRef = gitx.EjectedRef(r.Lane)
			return out
		}
	}
	for _, r := range res.Landed {
		if laneName == "" || string(r.Lane) == laneName {
			out.ReceiptRef = gitx.LandedRef(r.Lane)
			return out
		}
	}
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
	created, err := buildWebSearcher(ctx, key)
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

type planArchiveIn struct {
	Root     string `json:"root"`
	PlansDir string `json:"plans_dir"`
	Path     string `json:"path"`
	DryRun   bool   `json:"dry_run"`
}

type planArchiveOut struct {
	Archived []plan.ArchiveEntry `json:"archived"`
	Count    int                 `json:"count"`
}

func registerPlanBuiltins(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "plan.archive", "archive completely ticked-off plans into <plans-dir>/archive/",
		func(ctx context.Context, in planArchiveIn) (planArchiveOut, error) {
			var pos []string
			if strings.TrimSpace(in.Path) != "" {
				pos = []string{in.Path}
			}
			entries, err := archivePlanTargets(ctx, pos, in.Root, in.PlansDir, in.DryRun)
			if err != nil {
				return planArchiveOut{}, err
			}
			entries = verb.NonNilSlice(entries)
			return planArchiveOut{Archived: entries, Count: len(entries)}, nil
		})
	workflow.RegisterTyped(reg, "plan.scaffold", "create a dated draft from docs/templates/plan.md; an existing draft is kept",
		scaffoldPlan)
	workflow.RegisterTyped(reg, "plan.check", "report a plan's workflow stage and findings against the template", checkPlan)
}
