// Package review runs fresh other-family reviews; reviewer execution and route resolution are injected by the caller.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// Config reviews committed Base..Head; zero Rounds and Bar mean one round and MEDIUM respectively.
type Config struct {
	Quorum          int
	RequireAll      bool
	Requested       int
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
	HedgeGrace      time.Duration // wait for other reviewers once every shard is judged; zero means ReviewerTimeSlow
	Limiter         func(context.Context) (func(), error)
	StaticFindings  []subagents.Finding
	Pool            route.Pool
	Check           *graph.CheckReport // the static pre-pass's layer check, reused so the context step does not repeat it
	OnEvent         func(ReviewEvent)
	StateDir        string
	Owner           ids.TaskRef
	Querier         graph.Querier
	Exec            ReviewerExec
	Jev             *jev.Client
}

// ReviewerExec must support concurrent calls, obey cancellation, and use only a fresh session of the requested family.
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
	Attempt      int
}

// ReviewOutput confirms the actual model family, including after fallback; partial/error output is never judged.
type ReviewOutput struct {
	Text     string
	Family   string
	Route    route.Resolved
	Dispatch ids.DispatchID
	Partial  bool
	Usage    meter.Usage
	Changed  []string
}

type reviewResult struct {
	judgment      Judgment
	findings      []subagents.Finding
	canceledByCtx bool
}

// Run stops on open findings so the main session can fix them, then request one FinalPhase verification round.
func Run(ctx context.Context, cfg Config) (subagents.Review, error) {
	// An interrupt must cancel ctx, not kill the process, so each reviewer dispatch records canceled instead of lost.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	state, err := NewWorkflow(cfg).Dispatch(ctx, RunState{Config: cfg})
	return state.Ledger.Review, err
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
	if cfg.Quorum < 0 || (cfg.RequireAll && cfg.Quorum != 0) || (cfg.NoLLM && (cfg.Quorum != 0 || cfg.RequireAll)) {
		return errors.New("review: choose a positive quorum or require-all, only with model reviewers")
	}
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

func runOneReviewer(
	ctx context.Context, cfg Config, stage ids.StageID, p ReviewPrompt, emit func(ReviewEvent),
) reviewResult {
	started := time.Now()
	emit(ReviewEvent{Kind: "reviewer_start", Family: p.Family, Lens: p.Lens, Shard: p.Shard})
	limiter := cfg.Limiter
	if limiter == nil {
		limiter = workflow.LimiterFromContext(ctx)
	}
	if limiter != nil {
		release, err := limiter(ctx)
		if err != nil {
			res := reviewResult{judgment: Judgment{
				Round: p.Round, Family: p.Family, Lens: p.Lens, Verdict: status.ReviewUnjudged, Error: err.Error(),
				ReviewerRun: subagents.ReviewerRun{Step: p.Step, Shard: p.Shard, Status: status.ReviewerNotRun},
			}, canceledByCtx: errors.Is(err, context.Canceled)}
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
		Verdict: res.judgment.Verdict, Findings: len(res.findings), ElapsedMS: elapsed,
		Usage: res.judgment.Usage, Error: res.judgment.Error,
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
		if attempt > 1 {
			pause(ctx, retryPause)
			prompt.Instructions += instrRetry
		}
		if err := ctx.Err(); err != nil {
			result.judgment.Error = err.Error()
			result.canceledByCtx = errors.Is(err, context.Canceled)
			break
		}
		prompt.Attempt = attempt
		result.judgment.Retried = attempt == 2
		output, err := exec.RunReview(ctx, prompt)
		result.judgment.Route, result.judgment.Dispatch = output.Route, output.Dispatch
		result.judgment.Partial = output.Partial
		result.judgment.Usage = result.judgment.Usage.Add(output.Usage)
		if err == nil {
			err = verifyFamily(prompt, output)
		}
		var findings []subagents.Finding
		var verdict status.ReviewVerdict
		if err == nil {
			findings, verdict, err = Parse(output.Text)
			findings, verdict = reopenUnchanged(findings, verdict, output.Changed)
		}
		// A parse that succeeded is kept even if ctx ended just after; those findings are finished and paid for.
		if err != nil {
			ctxErr := ctx.Err()
			joined := errors.Join(err, ctxErr)
			result.judgment.Error = joined.Error()
			result.canceledByCtx = errors.Is(ctxErr, context.Canceled)
			// A reviewer that ran out its time is not asked again; the second attempt only doubled the wait.
			if errors.Is(joined, context.DeadlineExceeded) || errors.Is(joined, context.Canceled) {
				break
			}
			continue
		}
		qualify(findings, prompt, stage)
		open := len(findings) - CountFixed(findings)
		result.findings = findings
		result.judgment.Status, result.judgment.Verdict = status.ReviewerJudged, verdict
		result.judgment.FindingsOpen, result.judgment.Error = &open, ""
		return result
	}
	return result
}

// reopenUnchanged reopens every claimed fix when the checkout did not change while the reviewer ran.
func reopenUnchanged(
	findings []subagents.Finding, verdict status.ReviewVerdict, changed []string,
) ([]subagents.Finding, status.ReviewVerdict) {
	if len(changed) > 0 || CountFixed(findings) == 0 {
		return findings, verdict
	}
	out := slices.Clone(findings)
	for i := range out {
		if out[i].Resolution == status.ResolutionFix {
			out[i].Resolution, out[i].Reason = status.ResolutionOpen, "reported fixed, but the checkout did not change"
		}
	}
	return out, status.ReviewFixRequired
}

// CountFixed reports how many findings a reviewer already fixed in the checkout.
func CountFixed(findings []subagents.Finding) int {
	n := 0
	for _, f := range findings {
		if f.Resolution == status.ResolutionFix {
			n++
		}
	}
	return n
}

// retryPause is the wait before a reviewer's one retry, so a failing or overloaded route is not hit back to back.
var retryPause = 5 * time.Second

// pause waits a jittered half-to-full d, or until ctx ends; the reviewer dispatch itself runs with its retry off.
func pause(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d/2 + rand.N(d/2+1)):
	}
}

func qualify(findings []subagents.Finding, prompt ReviewPrompt, stage ids.StageID) {
	prefix := string(prompt.Step) + "-" + strconv.Itoa(prompt.Round) + "-"
	stagePrefix := string(stage) + "#"
	for i := range findings {
		key := ids.FindingKey(prefix + strconv.Itoa(i+1))
		findings[i].Key, findings[i].ID = key, ids.FindingID(stagePrefix+string(key))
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

type diffKey struct {
	status  string
	oldPath string
	newPath string
}

func contexts(ctx context.Context, cfg Config, assembled *ReviewContext) ([]string, error) {
	files := make([]gitx.FileDiff, len(assembled.Files))
	annotations := make(map[diffKey]FileContext, len(assembled.Files))
	byPath := make(map[string]FileContext, len(assembled.Files))
	for i, file := range assembled.Files {
		files[i] = file.Diff
		annotations[diffIdentityKey(file.Diff)] = file
		byPath[fileKey(file.Diff)] = file
	}
	shards := assembled.Shards
	if len(shards) == 0 && len(files) > 0 {
		shards = Shard(files, DefaultShardBytes)
	}
	if len(shards) > 1 {
		var err error
		shards, err = orderedShards(ctx, cfg, files, &assembled.Notes)
		if err != nil {
			return nil, err
		}
		assembled.Shards = shards
	}
	if len(shards) == 0 {
		shards = []DiffShard{{}}
	}
	contents := make([]string, len(shards))
	for i, shard := range shards {
		content, err := shardContext(*assembled, annotations, byPath, shard)
		if err != nil {
			return nil, err
		}
		contents[i] = content
	}
	return contents, nil
}

func diffIdentityKey(file gitx.FileDiff) diffKey {
	return diffKey{status: file.Status, oldPath: file.OldPath, newPath: file.NewPath}
}

func fileKey(file gitx.FileDiff) string {
	if file.NewPath != "" {
		return file.NewPath
	}
	return file.OldPath
}

func orderedShards(ctx context.Context, cfg Config, files []gitx.FileDiff, notes *[]string) ([]DiffShard, error) {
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
	rank := func(file gitx.FileDiff) int {
		if n, ok := order[fileKey(file)]; ok {
			return n
		}
		return len(order)
	}
	slices.SortStableFunc(files, func(a, b gitx.FileDiff) int { return rank(a) - rank(b) })
	return packOrdered(files), nil
}

// packOrdered fills shards in the given order without re-sorting directories or cloning slice prefixes.
func packOrdered(files []gitx.FileDiff) []DiffShard {
	var shards []DiffShard
	var current DiffShard
	for _, file := range files {
		dir := path.Dir(fileKey(file))
		if sz := fileRawLen(file); sz <= DefaultShardBytes {
			if len(current.Files) > 0 && sz > DefaultShardBytes-current.Bytes {
				shards, current = append(shards, current), DiffShard{}
			}
			current.add(dir, file)
			continue
		}
		for _, part := range splitFile(file, DefaultShardBytes) {
			sz := fileRawLen(part)
			if len(current.Files) > 0 && sz > DefaultShardBytes-current.Bytes {
				shards, current = append(shards, current), DiffShard{}
			}
			current.add(dir, part)
		}
	}
	if len(current.Files) > 0 {
		shards = append(shards, current)
	}
	return shards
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

func shardContext(
	assembled ReviewContext, annotations map[diffKey]FileContext, byPath map[string]FileContext, shard DiffShard,
) (string, error) {
	payload := struct {
		Files      []FileContext  `json:"files"`
		Snapshot   graph.Snapshot `json:"snapshot"`
		Complete   bool           `json:"check_complete"`
		Unresolved []string       `json:"unresolved,omitempty"`
		More       int            `json:"more,omitempty"`
		Notes      []string       `json:"notes,omitempty"`
	}{
		Snapshot: assembled.Impact.Snapshot, Complete: assembled.Check.Complete,
		Unresolved: assembled.Impact.Unresolved, More: assembled.Impact.More, Notes: assembled.Notes,
	}
	if len(shard.Files) > 0 {
		payload.Files = make([]FileContext, len(shard.Files))
		for i, fragment := range shard.Files {
			file, ok := annotations[diffIdentityKey(fragment)]
			if !ok {
				file = byPath[fileKey(fragment)]
			}
			file.Diff = fragment
			payload.Files[i] = file
		}
	}
	data, err := json.Marshal(payload)
	return string(data), err
}
