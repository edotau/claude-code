// Package review runs fresh other-family reviews; reviewer execution and route resolution are injected by the caller.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// Config reviews committed Base..Head; zero Rounds and Bar mean one round and MEDIUM respectively.
type Config struct {
	Repo            string
	Base            string
	Head            string
	AuthorFamily    string
	Families        []string
	Focus           []string
	Rounds          int
	Bar             status.Severity
	MaxFindings     int
	NoLLM           bool
	FinalPhase      bool
	Concurrency     int
	ReviewerTimeout time.Duration
	Limiter         func(context.Context) (func(), error)
	StaticFindings  []subagents.Finding
	OnEvent         func(ReviewEvent)
	StateDir        string
	Querier         graph.Querier
	Exec            ReviewerExec
}

// ReviewerExec must support concurrent calls, obey cancellation, and use only a fresh read-only requested family.
type ReviewerExec interface {
	RunReview(context.Context, ReviewPrompt) (ReviewOutput, error)
}

// ReviewPrompt carries immutable serialized shard context, never prior conversations or the author's reasoning.
type ReviewPrompt struct {
	Repo         string
	Base         string
	Head         string
	PatchID      string
	Round        int
	Phase        subagents.ReviewPhase
	Step         ids.StepKey
	Shard        string
	Family       string
	Lens         string
	Rubric       string
	Bar          status.Severity
	Context      string
	Instructions string
	Fresh        bool
	ReadOnly     bool
	Attempt      int
}

// ReviewOutput confirms the actual model family, including after fallback; partial/error output is never judged.
type ReviewOutput struct {
	Text     string
	Family   string
	Route    route.Resolved
	Dispatch ids.DispatchID
	Partial  bool
}

type reviewResult struct {
	judgment Judgment
	findings []subagents.Finding
}

// Run stops on open findings so the main session can fix them, then request one FinalPhase verification round.
func Run(ctx context.Context, cfg Config) (subagents.Review, error) {
	// An interrupt must cancel ctx, not kill the process, so each reviewer dispatch records canceled instead of lost.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := prepare(ctx, cfg)
	if err != nil {
		return subagents.Review{}, err
	}
	assembled, err := diff.BuildContext(ctx, cfg.Querier, cfg.Repo, cfg.Base, cfg.Head)
	if err != nil {
		return subagents.Review{}, err
	}
	patchID, err := diff.PatchID(ctx, cfg.Repo, cfg.Base, cfg.Head)
	if err != nil {
		return subagents.Review{}, err
	}
	contents, err := contexts(ctx, cfg, assembled)
	if err != nil {
		return subagents.Review{}, err
	}
	ledger, err := openLedger(cfg, patchID)
	if err != nil {
		return ledger.Review, err
	}
	return execute(ctx, cfg, ledger, contents)
}

func execute(ctx context.Context, cfg Config, ledger Ledger, contents []string) (subagents.Review, error) {
	for ordinal := 1; ordinal <= cfg.Rounds; ordinal++ {
		round, judgments := runRound(ctx, cfg, ledger, ordinal, contents)
		ledger.Rounds = append(ledger.Rounds, round)
		ledger.Judgments = append(ledger.Judgments, judgments...)
		ledger.Updated = time.Now().UTC()
		ledger.Reviewed = cfg.Head
		if round.Verdict == status.ReviewShip && ordinal == cfg.Rounds && ctx.Err() == nil {
			recordReceipt(ctx, cfg, &ledger)
		}
		if err := WriteLedger(cfg.StateDir, ledger); err != nil {
			return ledger.Review, errors.Join(err, ctx.Err())
		}
		if ctx.Err() != nil || round.Verdict != status.ReviewShip {
			return ledger.Review, ctx.Err()
		}
	}
	return ledger.Review, nil
}

func prepare(ctx context.Context, cfg Config) (Config, error) {
	if cfg.Rounds == 0 {
		cfg.Rounds = 1
	}
	if cfg.Bar == "" {
		cfg.Bar = status.SeverityMedium
	}
	cfg.AuthorFamily = NormalizeFamily(cfg.AuthorFamily)
	if err := validateConfig(cfg); err != nil {
		return cfg, err
	}
	if cfg.FinalPhase {
		cfg.Rounds = 1
	}
	var err error
	cfg.Repo, err = filepath.Abs(cfg.Repo)
	if err != nil {
		return cfg, err
	}
	// Pin both refs before context assembly; moving a branch must not give the receipt a different patch.
	cfg.Base, err = gitx.RevParse(ctx, cfg.Repo, cfg.Base+"^{commit}")
	if err != nil {
		return cfg, fmt.Errorf("review base: %w", err)
	}
	cfg.Head, err = gitx.RevParse(ctx, cfg.Repo, cfg.Head+"^{commit}")
	return cfg, err
}

func validateConfig(cfg Config) error {
	if cfg.Rounds < 1 || cfg.Rounds > 3 || !cfg.Bar.IsValid() {
		return errors.New("review: rounds must be 1..3 and bar must be a known severity")
	}
	if cfg.Repo == "" || cfg.Base == "" || cfg.Head == "" || cfg.AuthorFamily == "" {
		return errors.New("review: repository, base, head and a known author family are required")
	}
	if cfg.Querier == nil || (!cfg.NoLLM && cfg.Exec == nil) {
		return errors.New("review: graph querier and reviewer executor are required")
	}
	return nil
}

func runRound(ctx context.Context, cfg Config, ledger Ledger, ordinal int, contents []string) (
	subagents.ReviewRound, []Judgment) {
	n := len(ledger.Rounds) + 1
	round := subagents.ReviewRound{N: n, Phase: subagents.ReviewOther, ReviewedSHA: cfg.Head,
		ReviewedPatchID: ledger.PatchID, Findings: []subagents.Finding{}}
	if cfg.FinalPhase {
		round.Phase = subagents.ReviewFinal
	}
	if len(cfg.StaticFindings) > 0 {
		round.Findings = append(round.Findings, qualifyStatic(cfg.StaticFindings, n, ledger.Trace.Stage)...)
	}
	var judgments []Judgment
	if cfg.NoLLM {
		round.Reviewers = []subagents.ReviewerRun{{Step: "static", Shard: "all", Status: status.ReviewerJudged}}
	} else {
		judgments = runParallelReviewers(ctx, cfg, ledger, ordinal, n, contents, &round)
	}
	round.Findings = Triage(round.Findings, "", cfg.MaxFindings)
	round.Verdict = judge(round, cfg.Bar)
	if round.Verdict == status.ReviewShip && priorOpen(ledger) {
		round.Verdict = status.ReviewFixRequired
	}
	emitReviewEvent(cfg, ReviewEvent{Kind: "round_done", Stage: fmt.Sprintf("round-%d", n), Verdict: round.Verdict, Findings: len(round.Findings)})
	return round, judgments
}

func runParallelReviewers(
	ctx context.Context, cfg Config, ledger Ledger, ordinal, n int, contents []string, round *subagents.ReviewRound,
) []Judgment {
	selected := pick(cfg.AuthorFamily, ordinal, cfg.Families, cfg.Focus)
	var prompts []ReviewPrompt
	for _, r := range selected {
		for shard, content := range contents {
			prompts = append(prompts, r.prompt(cfg, n, shard+1, ledger.PatchID, content))
		}
	}
	conc := cfg.Concurrency
	if conc <= 0 {
		conc = 6
	}
	var emitMu sync.Mutex
	emitSafe := func(ev ReviewEvent) {
		emitMu.Lock()
		emitReviewEvent(cfg, ev)
		emitMu.Unlock()
	}
	results, _ := parallel.Map(context.WithoutCancel(ctx), conc, prompts, func(_ context.Context, p ReviewPrompt) (reviewResult, error) {
		return runOneReviewer(ctx, cfg, ledger.Trace.Stage, p, emitSafe), nil
	})
	judgments := make([]Judgment, 0, len(results))
	for _, result := range results {
		round.Reviewers = append(round.Reviewers, result.judgment.ReviewerRun)
		round.Findings = append(round.Findings, result.findings...)
		judgments = append(judgments, result.judgment)
	}
	return judgments
}

func runOneReviewer(
	ctx context.Context, cfg Config, stage ids.StageID, p ReviewPrompt, emit func(ReviewEvent),
) reviewResult {
	started := time.Now()
	emit(ReviewEvent{Kind: "reviewer_start", Family: p.Family, Lens: p.Lens, Shard: p.Shard})
	if cfg.Limiter != nil {
		release, err := cfg.Limiter(ctx)
		if err != nil {
			res := reviewResult{judgment: Judgment{
				Round: p.Round, Family: p.Family, Lens: p.Lens, Verdict: status.ReviewUnjudged, Error: err.Error(),
				ReviewerRun: subagents.ReviewerRun{Step: p.Step, Shard: p.Shard, Status: status.ReviewerNotRun},
			}}
			emit(ReviewEvent{Kind: "reviewer_done", Family: p.Family, Lens: p.Lens, Shard: p.Shard, Verdict: res.judgment.Verdict, Error: res.judgment.Error})
			return res
		}
		defer release()
	}
	rctx := ctx
	if cfg.ReviewerTimeout > 0 {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(ctx, cfg.ReviewerTimeout)
		defer cancel()
	}
	res := runReviewer(rctx, cfg.Exec, p, stage)
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	res.judgment.DurationMS = elapsed
	emit(ReviewEvent{
		Kind: "reviewer_done", Family: p.Family, Lens: p.Lens, Shard: p.Shard,
		Verdict: res.judgment.Verdict, Findings: len(res.findings), ElapsedMS: elapsed, Error: res.judgment.Error,
	})
	return res
}

func qualifyStatic(items []subagents.Finding, round int, stage ids.StageID) []subagents.Finding {
	out := make([]subagents.Finding, len(items))
	for i, f := range items {
		key := ids.FindingKey(fmt.Sprintf("static-%d-%d", round, i+1))
		f.Key, f.ID = key, ids.FindingID(string(stage)+"#"+string(key))
		if f.Resolution == "" {
			f.Resolution = status.ResolutionOpen
		}
		out[i] = f
	}
	return out
}

func emitReviewEvent(cfg Config, ev ReviewEvent) {
	if cfg.OnEvent == nil {
		return
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	cfg.OnEvent(ev)
}

func runReviewer(ctx context.Context, exec ReviewerExec, prompt ReviewPrompt, stage ids.StageID) reviewResult {
	result := reviewResult{judgment: Judgment{Round: prompt.Round, Family: prompt.Family, Lens: prompt.Lens,
		Verdict: status.ReviewUnjudged, ReviewerRun: subagents.ReviewerRun{Step: prompt.Step,
			Shard: prompt.Shard, Status: status.ReviewerNotRun}}}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			result.judgment.Error = err.Error()
			break
		}
		prompt.Attempt = attempt
		result.judgment.Retried = attempt == 2
		output, err := exec.RunReview(ctx, prompt)
		result.judgment.Route, result.judgment.Dispatch = output.Route, output.Dispatch
		result.judgment.Partial = output.Partial
		if err == nil {
			err = verifyFamily(prompt, output)
		}
		var findings []subagents.Finding
		var verdict status.ReviewVerdict
		if err == nil {
			findings, verdict, err = Parse(output.Text)
		}
		if err = errors.Join(err, ctx.Err()); err != nil {
			result.judgment.Error = err.Error()
			continue
		}
		qualify(findings, prompt, stage)
		open := len(findings)
		result.findings = findings
		result.judgment.Status, result.judgment.Verdict = status.ReviewerJudged, verdict
		result.judgment.FindingsOpen, result.judgment.Error = &open, ""
		return result
	}
	return result
}

func qualify(findings []subagents.Finding, prompt ReviewPrompt, stage ids.StageID) {
	for i := range findings {
		key := ids.FindingKey(fmt.Sprintf("%s-%d-%d", prompt.Step, prompt.Round, i+1))
		findings[i].Key, findings[i].ID = key, ids.FindingID(string(stage)+"#"+string(key))
	}
}

// A fresh clean report does not silently settle a finding from an earlier round of the identical patch.
func priorOpen(ledger Ledger) bool {
	settled := make(map[ids.FindingID]bool)
	for _, finding := range ledger.Settled {
		settled[finding.ID] = finding.Resolution != status.ResolutionOpen
	}
	for _, round := range ledger.Rounds {
		for _, finding := range round.Findings {
			if !settled[finding.ID] && finding.Resolution == status.ResolutionOpen && finding.Severity.AtLeast(ledger.Bar) {
				return true
			}
		}
	}
	return false
}

func contexts(ctx context.Context, cfg Config, assembled diff.ReviewContext) ([]string, error) {
	files := make([]diff.FileDiff, 0, len(assembled.Files))
	annotations := make(map[string]diff.FileContext)
	for _, file := range assembled.Files {
		files = append(files, file.Diff)
		annotations[fileKey(file.Diff)] = file
	}
	shards := diff.Shard(files, diff.DefaultShardBytes)
	if len(shards) > 1 {
		var err error
		shards, err = orderedShards(ctx, cfg, files, &assembled.Notes)
		if err != nil {
			return nil, err
		}
	}
	if len(shards) == 0 {
		shards = []diff.DiffShard{{}}
	}
	contents := make([]string, 0, len(shards))
	for _, shard := range shards {
		content, err := shardContext(assembled, annotations, shard)
		if err != nil {
			return nil, err
		}
		contents = append(contents, content)
	}
	return contents, nil
}

func fileKey(file diff.FileDiff) string {
	if file.NewPath != "" {
		return file.NewPath
	}
	return file.OldPath
}

func orderedShards(ctx context.Context, cfg Config, files []diff.FileDiff, notes *[]string) ([]diff.DiffShard, error) {
	targets := make([]string, 0, len(files))
	for _, file := range files {
		targets = append(targets, fileKey(file))
	}
	result, err := cfg.Querier.Query(ctx, graph.Query{Op: graph.OpChunks, Root: cfg.Repo, Targets: targets,
		ReadOnlySync: true, Sync: graph.SyncSkip, Limit: graph.Unbounded, MaxParts: graph.Unbounded,
		MaxPackages: graph.Unbounded, By: graph.SplitLevel, Tests: true})
	if err != nil {
		return nil, fmt.Errorf("review chunks: %w", err)
	}
	*notes = append(*notes, result.Notes...)
	for _, unresolved := range result.Unresolved {
		*notes = append(*notes, "chunk target unresolved: "+unresolved)
	}
	order := chunkOrder(result.Chunks, cfg.Repo)
	rank := func(file diff.FileDiff) int {
		if n, ok := order[fileKey(file)]; ok {
			return n
		}
		return len(order)
	}
	slices.SortStableFunc(files, func(a, b diff.FileDiff) int { return rank(a) - rank(b) })
	return packOrdered(files), nil
}

// packOrdered fills shards in the given order; Shard sorts directories itself, so it only sizes or splits one file.
func packOrdered(files []diff.FileDiff) []diff.DiffShard {
	var shards []diff.DiffShard
	var current diff.DiffShard
	for _, file := range files {
		parts := diff.Shard([]diff.FileDiff{file}, diff.DefaultShardBytes)
		if len(parts) == 0 {
			continue
		}
		if len(parts) == 1 && parts[0].Bytes <= diff.DefaultShardBytes-current.Bytes {
			current = joinShard(current, parts[0])
			continue
		}
		if len(current.Files) > 0 {
			shards = append(shards, current)
		}
		last := len(parts) - 1
		shards, current = append(shards, parts[:last]...), parts[last]
	}
	if len(current.Files) > 0 {
		shards = append(shards, current)
	}
	return shards
}

func joinShard(a, b diff.DiffShard) diff.DiffShard {
	joined := diff.DiffShard{Dirs: slices.Clone(a.Dirs), Files: slices.Concat(a.Files, b.Files), Bytes: a.Bytes + b.Bytes}
	for _, dir := range b.Dirs {
		if len(joined.Dirs) == 0 || joined.Dirs[len(joined.Dirs)-1] != dir {
			joined.Dirs = append(joined.Dirs, dir)
		}
	}
	return joined
}

func chunkOrder(chunks []graph.Chunk, repo string) map[string]int {
	order := make(map[string]int)
	for _, chunk := range chunks {
		for _, span := range chunk.Spans {
			file := span.Path
			if filepath.IsAbs(file) {
				file = strings.TrimPrefix(file, repo+string(filepath.Separator))
			}
			if _, ok := order[file]; !ok {
				order[file] = len(order)
			}
		}
	}
	return order
}

func shardContext(assembled diff.ReviewContext, annotations map[string]diff.FileContext,
	shard diff.DiffShard) (string, error) {
	payload := struct {
		Files      []diff.FileContext `json:"files"`
		Snapshot   graph.Snapshot     `json:"snapshot"`
		Complete   bool               `json:"check_complete"`
		Unresolved []string           `json:"unresolved,omitempty"`
		More       int                `json:"more,omitempty"`
		Notes      []string           `json:"notes,omitempty"`
	}{Snapshot: assembled.Impact.Snapshot, Complete: assembled.Check.Complete,
		Unresolved: assembled.Impact.Unresolved, More: assembled.Impact.More, Notes: assembled.Notes}
	for _, fragment := range shard.Files {
		file := annotations[fileKey(fragment)]
		file.Diff = fragment
		payload.Files = append(payload.Files, file)
	}
	data, err := json.Marshal(payload)
	return string(data), err
}
