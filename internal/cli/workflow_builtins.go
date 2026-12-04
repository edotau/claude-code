package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/flow/lane/gate"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/flow/lane/sweep"
	"github.com/edotau/claude-code/internal/flow/lane/train"
	"github.com/edotau/claude-code/internal/flow/plan"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/web"
)

const webCacheTTL = 5 * time.Minute

// defaultWorkflowBuiltins binds typed graph, lane, web, and memory builtins onto one shared Registry.
func defaultWorkflowBuiltins(gb GraphBackend) *workflow.Registry {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	reg := workflow.NewRegistry()
	registerGraphBuiltins(reg, gb)
	registerLaneBuiltins(reg)
	registerWebBuiltins(reg)
	registerMemoryBuiltins(reg)
	registerPlanBuiltins(reg)
	registerReviewBuiltins(reg, gb)
	return reg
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
			return graphImpactOut{Hits: nonNilSlice(res.Hits), Unresolved: res.Unresolved, Notes: res.Notes}, nil
		})
	registerGraphCheckBuiltins(reg, gb)
}

func buildSplitOut(sp *graph.Split) graphSplitOut {
	if sp == nil {
		return graphSplitOut{Parts: []graph.Part{}, Slices: []workflow.Slice{}}
	}
	parts := nonNilSlice(sp.Parts)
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
			ov := nonNilSlice(res.Overlaps)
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
			ch := nonNilSlice(res.Chunks)
			return graphChunksOut{Chunks: ch, Count: len(ch)}, nil
		})
}

type laneCreateIn struct {
	Repo    string   `json:"repo"`
	Lane    string   `json:"lane"`
	Base    string   `json:"base"`
	Root    string   `json:"root"`
	Parents []string `json:"parents"`
}

type laneCreateOut struct {
	WorktreeDir string `json:"worktree_dir"`
	Branch      string `json:"branch"`
	Target      string `json:"target"`
	ParentRef   string `json:"parent_ref"`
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
			opts := manager.CreateOpts{Repo: repo, Slug: ids.LaneName(in.Lane), Base: in.Base, Root: in.Root}
			for _, p := range in.Parents {
				opts.Parents = append(opts.Parents, ids.LaneName(p))
			}
			lane, err := manager.Create(ctx, opts)
			if err != nil {
				return laneCreateOut{}, err
			}
			out := laneCreateOut{WorktreeDir: lane.Path, Branch: lane.Branch, Target: lane.Target}
			if len(opts.Parents) > 0 {
				out.ParentRef = refs.ParentRef(lane.Name)
			}
			return out, nil
		})
	workflow.RegisterTyped(reg, "lane.gate", "run build and vet readiness gate inside a lane worktree",
		func(ctx context.Context, in laneGateIn) (laneGateOut, error) {
			dir := firstNonEmpty(in.WorktreeDir, in.Dir)
			if dir == "" {
				return laneGateOut{}, errors.New("lane.gate requires worktree_dir")
			}
			res, err := gate.Run(ctx, dir, in.Command...)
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
			res, err := train.Run(ctx, train.Options{Repo: repo, Target: target, Gate: in.GateCmd})
			if err != nil {
				return laneTrainOut{}, err
			}
			return buildTrainOut(res, in.Lane), nil
		})
	workflow.RegisterTyped(reg, "lane.sweep", "remove merged worktrees whose owner process is dead",
		func(ctx context.Context, in laneSweepIn) (laneSweepOut, error) {
			repo, err := resolveRepoOrErr(in.Repo)
			if err != nil {
				return laneSweepOut{}, err
			}
			rep, err := sweep.Sweep(ctx, repo, sweep.Options{DryRun: in.DryRun})
			if err != nil {
				return laneSweepOut{}, err
			}
			return laneSweepOut{
				Removed: nonNilSlice(rep.Removed), Branches: nonNilSlice(rep.Branches), Skipped: len(rep.Skipped),
			}, nil
		})
}

func buildTrainOut(res train.Result, lane string) laneTrainOut {
	out := laneTrainOut{Result: "landed", Landed: len(res.Landed), Ejected: len(res.Ejected)}
	for _, r := range res.Ejected {
		if lane == "" || string(r.Lane) == lane {
			out.Result = "ejected"
			out.ReceiptRef = refs.EjectedRef(r.Lane)
			return out
		}
	}
	for _, r := range res.Landed {
		if lane == "" || string(r.Lane) == lane {
			out.ReceiptRef = refs.LandedRef(r.Lane)
			return out
		}
	}
	return out
}

type webSearchIn struct {
	Query          string   `json:"query"`
	MaxResults     int      `json:"max_results"`
	Topic          string   `json:"topic"`
	Depth          string   `json:"depth"`
	IncludeDomains []string `json:"include_domains"`
	ExcludeDomains []string `json:"exclude_domains"`
	IncludeAnswer  bool     `json:"include_answer"`
	Provider       string   `json:"provider"`
}

type webFetchIn struct {
	URL      string `json:"url"`
	MaxBytes int64  `json:"max_bytes"`
}

type webResearchIn struct {
	Query          string   `json:"query"`
	MaxResults     int      `json:"max_results"`
	FetchTop       int      `json:"fetch_top"`
	MaxPageBytes   int      `json:"max_page_bytes"`
	MaxTotalBytes  int      `json:"max_total_bytes"`
	Topic          string   `json:"topic"`
	Depth          string   `json:"depth"`
	IncludeDomains []string `json:"include_domains"`
	ExcludeDomains []string `json:"exclude_domains"`
	IncludeAnswer  bool     `json:"include_answer"`
	Provider       string   `json:"provider"`
}

func registerWebBuiltins(reg *workflow.Registry) {
	caches := map[string]*web.CachedSearcher{}
	cachedFor := func(ctx context.Context, provider string) (web.Searcher, error) {
		key := strings.ToLower(strings.TrimSpace(provider))
		if key == "" {
			key = "auto"
		}
		if c, ok := caches[key]; ok {
			return c, nil
		}
		base, err := buildWebSearcher(ctx, key)
		if err != nil {
			return nil, err
		}
		c := web.NewCachedSearcher(base, webCacheTTL)
		caches[key] = c
		return c, nil
	}
	workflow.RegisterTyped(reg, "web.search", "multi-provider web search with Tavily/Brave fallback and TTL cache",
		func(ctx context.Context, in webSearchIn) (web.SearchResponse, error) {
			searcher, err := cachedFor(ctx, in.Provider)
			if err != nil {
				return web.SearchResponse{}, err
			}
			return searcher.Search(ctx, web.SearchRequest{
				Query: in.Query, MaxResults: in.MaxResults, Topic: in.Topic, Depth: in.Depth,
				IncludeDomains: in.IncludeDomains, ExcludeDomains: in.ExcludeDomains, IncludeAnswer: in.IncludeAnswer,
			})
		})
	workflow.RegisterTyped(reg, "web.fetch", "bounded HTTP page fetch with HTML-to-text extraction",
		func(ctx context.Context, in webFetchIn) (web.Page, error) {
			return web.Fetch(ctx, nil, in.URL, in.MaxBytes)
		})
	workflow.RegisterTyped(reg, "web.research", "search followed by parallel bounded top-K page extraction",
		func(ctx context.Context, in webResearchIn) (web.ResearchResponse, error) {
			searcher, err := cachedFor(ctx, in.Provider)
			if err != nil {
				return web.ResearchResponse{}, err
			}
			return web.Research(ctx, searcher, nil, web.ResearchRequest{
				Search: web.SearchRequest{
					Query: in.Query, MaxResults: in.MaxResults, Topic: in.Topic, Depth: in.Depth,
					IncludeDomains: in.IncludeDomains, ExcludeDomains: in.ExcludeDomains, IncludeAnswer: in.IncludeAnswer,
				},
				FetchTop: in.FetchTop, MaxPageBytes: in.MaxPageBytes, MaxTotalBytes: in.MaxTotalBytes,
			})
		})
}

type memoryRecallIn struct {
	Query       string   `json:"query"`
	Repo        string   `json:"repo"`
	ActivePaths []string `json:"active_paths"`
	Limit       int      `json:"limit"`
	MaxBytes    int      `json:"max_bytes"`
}

type memoryReindexOut struct {
	Changed      int  `json:"changed"`
	Moved        int  `json:"moved"`
	Removed      int  `json:"removed"`
	IndexWritten bool `json:"index_written"`
}

type memoryStaleIn struct {
	Repo string `json:"repo"`
}

type memoryStaleOut struct {
	StaleCount int      `json:"stale_count"`
	Notes      []string `json:"notes"`
}

func registerMemoryBuiltins(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "memory.recall", "recall ranked memory notes using workflow shared memory or bank DB",
		runMemoryRecallBuiltin)
	workflow.RegisterTyped(reg, "memory.reindex", "reindex memory/ notes into memory.db and refresh MEMORY.md",
		runMemoryReindexBuiltin)
	workflow.RegisterTyped(reg, "memory.stale", "report stale code citations in the memory bank",
		runMemoryStaleBuiltin)
}

func runMemoryRecallBuiltin(ctx context.Context, in memoryRecallIn) (memo.RecallResult, error) {
	req := memo.RecallRequest{
		Query: in.Query, Repo: in.Repo, ActivePaths: in.ActivePaths, Limit: in.Limit, MaxBytes: in.MaxBytes,
	}
	if shared := workflow.MemoryFromContext(ctx); shared != nil {
		return shared.Recall(ctx, req)
	}
	memDir, dbPath := bank.DefaultPaths()
	store, err := bank.OpenReadOnly(memDir, dbPath)
	if err != nil {
		return memo.RecallResult{}, fmt.Errorf("memory.recall: %w", err)
	}
	defer func() { _ = store.Close() }()
	return store.Recall(ctx, req)
}

func runMemoryReindexBuiltin(ctx context.Context, _ struct{}) (memoryReindexOut, error) {
	memDir, dbPath := bank.DefaultPaths()
	store, err := bank.Open(ctx, memDir, dbPath)
	if err != nil {
		return memoryReindexOut{}, err
	}
	defer func() { _ = store.Close() }()
	stats, err := store.Reindex(ctx)
	if err != nil {
		return memoryReindexOut{}, err
	}
	wrote, err := store.WriteIndex(ctx, 180)
	if err != nil {
		return memoryReindexOut{}, err
	}
	return memoryReindexOut{Changed: stats.Changed, Moved: stats.Moved, Removed: stats.Removed, IndexWritten: wrote}, nil
}

func runMemoryStaleBuiltin(ctx context.Context, in memoryStaleIn) (memoryStaleOut, error) {
	memDir, dbPath := bank.DefaultPaths()
	store, err := bank.OpenReadOnly(memDir, dbPath)
	if err != nil {
		return memoryStaleOut{}, err
	}
	defer func() { _ = store.Close() }()
	res, err := store.Recall(ctx, memo.RecallRequest{Repo: in.Repo, IncludeStale: true, Limit: 500})
	if err != nil {
		return memoryStaleOut{}, err
	}
	notes := []string{}
	for _, h := range res.Hits {
		if h.Stale {
			notes = append(notes, h.Path)
		}
	}
	return memoryStaleOut{StaleCount: len(notes), Notes: notes}, nil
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
			entries = nonNilSlice(entries)
			return planArchiveOut{Archived: entries, Count: len(entries)}, nil
		})
}
