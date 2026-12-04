package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/review/loop"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

// NewReviewVerb returns the top-level "review" verb: patch assembly and the other-family review loop.
func NewReviewVerb() Verb {
	return Verb{
		Name:    "review",
		Summary: "assemble a review diff; run the other-family review loop",
		Run:     runReview,
	}
}

var reviewValueFlags = []string{"base", "head", "author-family", "rounds", "bar", "repo", "format", "shard-bytes"}

func runReview(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "review",
		valueFlags: reviewValueFlags,
		subs: map[string]subVerbHandler{
			"diff":     runReviewDiff,
			"loop":     runReviewLoop,
			"simplify": runReviewSimplify,
		},
		usage: printReviewUsage,
	})
}

func printReviewUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code review <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  diff <base>..<head> [--context] [--shard-bytes N] [--repo R]")
	fmt.Fprintln(w, "      list the committed file diffs, patch id and reviewer shards;")
	fmt.Fprintln(w, "      --context adds graph callers, implementers and layer findings")
	fmt.Fprintln(w, "  loop --base B --head H --author-family F [--rounds N] [--bar SEV]")
	fmt.Fprintln(w, "       [--final] [--repo R]")
	fmt.Fprintln(w, "      run fresh reviewers of the other families and print the ledger")
	fmt.Fprintln(w, "  simplify [<paths>...] [--base REF] [--repo R]")
	fmt.Fprintln(w, "      report size, nesting, comment and Markdown findings on named or changed files")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags: [--format text|json]")
}

type reviewDiffReport struct {
	Repo    string              `json:"repo"`
	Base    string              `json:"base"`
	Head    string              `json:"head"`
	PatchID string              `json:"patch_id"`
	Files   []diff.FileDiff     `json:"files"`
	Shards  []diff.DiffShard    `json:"shards"`
	Context *diff.ReviewContext `json:"context,omitempty"`
}

func runReviewDiff(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("review diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("repo", "", "repository (default: the current checkout)")
	withContext := fs.Bool("context", false, "add graph context per file")
	shardBytes := fs.Int("shard-bytes", diff.DefaultShardBytes, "patch bytes per reviewer shard")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printReviewUsage)
	if code != -1 {
		return code
	}
	base, head, ok := strings.Cut(strings.Join(pos, ""), "..")
	if len(pos) != 1 || !ok || base == "" || head == "" || (*format != "text" && *format != "json") {
		paintUsage(streams.Err, printReviewUsage)
		return ExitUsage
	}
	seed := reviewDiffReport{Repo: *repo, Base: base, Head: head}
	report, err := buildReviewDiff(ctx, seed, *withContext, *shardBytes)
	if err != nil {
		return failRuntime(streams, "review diff", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	formatReviewDiffText(streams.Out, report)
	return ExitOK
}

func buildReviewDiff(
	ctx context.Context, r reviewDiffReport, withContext bool, shardBytes int,
) (reviewDiffReport, error) {
	repo, err := planRepoRoot(r.Repo)
	if err != nil {
		return r, err
	}
	r.Repo = repo
	if r.PatchID, err = diff.PatchID(ctx, repo, r.Base, r.Head); err != nil {
		return r, err
	}
	if withContext {
		rc, err := diff.BuildContext(ctx, defaultGraphBackend(), repo, r.Base, r.Head)
		if err != nil {
			return r, err
		}
		r.Context = &rc
		for _, fc := range rc.Files {
			r.Files = append(r.Files, fc.Diff)
		}
	} else if r.Files, err = diff.Collect(ctx, repo, r.Base, r.Head); err != nil {
		return r, err
	}
	r.Files = nonNilSlice(r.Files)
	r.Shards = nonNilSlice(diff.Shard(r.Files, shardBytes))
	return r, nil
}

func formatReviewDiffText(w io.Writer, r reviewDiffReport) {
	fmt.Fprintln(w, truncate80(fmt.Sprintf("%s..%s  patch: %s", r.Base, r.Head, r.PatchID), 80))
	added, removed := 0, 0
	for i, f := range r.Files {
		added, removed = added+f.Added, removed+f.Removed
		path := firstNonEmpty(f.NewPath, f.OldPath)
		line := fmt.Sprintf("  %s %-44s +%d -%d", f.Status, path, f.Added, f.Removed)
		if r.Context != nil {
			fc := r.Context.Files[i]
			line += fmt.Sprintf("  callers=%d impl=%d", len(fc.Callers), len(fc.Implementers))
		}
		fmt.Fprintln(w, truncate80(line, 80))
	}
	fmt.Fprintf(w, "files: %d  +%d -%d  shards: %d\n", len(r.Files), added, removed, len(r.Shards))
	if r.Context != nil {
		formatNotes(w, r.Context.Notes)
	}
}

type reviewLoopArgs struct {
	cfg    loop.Config
	bar    string
	format string
}

func newReviewLoopFlagSet(a *reviewLoopArgs) *flag.FlagSet {
	fs := flag.NewFlagSet("review loop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.cfg.Base, "base", "", "base commit")
	fs.StringVar(&a.cfg.Head, "head", "", "head commit")
	fs.StringVar(&a.cfg.AuthorFamily, "author-family", "", "model family that wrote the change (claude|gpt|gemini)")
	fs.IntVar(&a.cfg.Rounds, "rounds", 0, "review rounds (default 1)")
	fs.StringVar(&a.bar, "bar", "", "fix bar severity (default MEDIUM)")
	fs.BoolVar(&a.cfg.FinalPhase, "final", false, "run the one final verification round")
	fs.StringVar(&a.cfg.Repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	return fs
}

// valid reports that base, head and author family are set and that the bar and format are known values.
func (a reviewLoopArgs) valid() bool {
	if a.cfg.Base == "" || a.cfg.Head == "" || a.cfg.AuthorFamily == "" {
		return false
	}
	if a.bar != "" && !a.cfg.Bar.IsValid() {
		return false
	}
	return a.format == "text" || a.format == "json"
}

func runReviewLoop(ctx context.Context, args []string, streams IO) int {
	var a reviewLoopArgs
	pos, code := parseFlags(newReviewLoopFlagSet(&a), args, streams, printReviewUsage)
	if code != -1 {
		return code
	}
	a.cfg.Bar = status.Severity(strings.ToUpper(a.bar))
	if len(pos) > 0 || !a.valid() {
		paintUsage(streams.Err, printReviewUsage)
		return ExitUsage
	}
	review, err := execReviewLoop(ctx, a.cfg)
	if err != nil {
		return failRuntime(streams, "review loop", err)
	}
	if a.format == "json" {
		if jsonCode := writeJSONExit(streams, review); jsonCode != ExitOK {
			return jsonCode
		}
	} else {
		formatReviewText(streams.Out, review)
	}
	// Only a judged SHIP on the last round exits 0, so a caller can branch on the verdict.
	if n := len(review.Rounds); n == 0 || review.Rounds[n-1].Verdict != status.ReviewShip {
		return ExitRuntime
	}
	return ExitOK
}

func execReviewLoop(ctx context.Context, cfg loop.Config) (subagents.Review, error) {
	repo, err := planRepoRoot(cfg.Repo)
	if err != nil {
		return subagents.Review{}, err
	}
	reg, closeReg, err := newDriverRegistry()
	if err != nil {
		return subagents.Review{}, err
	}
	defer closeReg()
	cfg.Repo, cfg.StateDir = repo, paths.StateDir()
	cfg.Querier = defaultGraphBackend()
	cfg.Exec = reviewDispatcher{reg: reg}
	return loop.Run(ctx, cfg)
}

func formatReviewText(w io.Writer, review subagents.Review) {
	head := fmt.Sprintf("review %s  %s..%s  bar: %s", review.ID, review.Base, review.Head, review.Bar)
	fmt.Fprintln(w, truncate80(head, 80))
	for _, round := range review.Rounds {
		fmt.Fprintf(w, "round %d: %s  reviewers: %d  findings: %d\n",
			round.N, round.Verdict, len(round.Reviewers), len(round.Findings))
		for _, rr := range round.Reviewers {
			line := fmt.Sprintf("  reviewer %-12s %-8s %s", rr.Step, rr.Status, rr.Route.Model)
			fmt.Fprintln(w, truncate80(line, 80))
		}
		for _, f := range round.Findings {
			line := fmt.Sprintf("  %-8s %s:%d  %s", f.Severity, f.File, f.Line, f.Claim)
			fmt.Fprintln(w, truncate80(line, 80))
		}
	}
}

// reviewFamilyAgents maps a reviewer family to the agent whose default route serves that family.
var reviewFamilyAgents = map[string]route.AgentID{
	"claude": route.AgentClaude,
	"gpt":    route.AgentCodex,
	"gemini": route.AgentGemini,
}

// reviewDispatcher runs one fresh tool-less dispatch per review prompt; safe for concurrent calls.
type reviewDispatcher struct {
	reg *drivers.Registry
}

func (d reviewDispatcher) RunReview(ctx context.Context, p loop.ReviewPrompt) (loop.ReviewOutput, error) {
	agent, ok := reviewFamilyAgents[p.Family]
	if !ok {
		return loop.ReviewOutput{}, fmt.Errorf("no agent serves reviewer family %q", p.Family)
	}
	prompt := p.Instructions + "\n\n" + p.Context
	in, err := loadPickInput(ctx, string(agent), resolveFlags{task: p.Instructions})
	if err != nil {
		return loop.ReviewOutput{}, err
	}
	plan, err := pick.Plan(in)
	if err != nil {
		return loop.ReviewOutput{}, err
	}
	res, err := runDispatch(ctx, d.reg, dispatchRun{plan: plan, workdir: p.Repo, prompt: prompt})
	if err != nil {
		return loop.ReviewOutput{}, err
	}
	out := loop.ReviewOutput{
		Text: res.Completion.Answer, Route: res.Completion.Route, Dispatch: res.Record.ID,
		Partial: res.Completion.Status != status.DispatchOK,
	}
	// The family comes from the model that actually served, so a fallback cannot pass as the asked family.
	if meta, ok := in.Catalog.Lookup(out.Route.Model); ok {
		out.Family = meta.Family
	}
	if out.Partial && res.Completion.Error != "" {
		return out, fmt.Errorf("review dispatch %s: %s", res.Record.ID, res.Completion.Error)
	}
	return out, nil
}

const reviewSimplifyLine = "claude-code review simplify [<paths>...] [--base REF] [--repo R] [--format text|json]"

// simplifyReport is report-only: the files checked and every cap, nesting, comment and Markdown finding.
type simplifyReport struct {
	Repo     string            `json:"repo"`
	Base     string            `json:"base,omitempty"`
	Files    []string          `json:"files"`
	Findings []analyze.Finding `json:"findings"`
}

// runReviewSimplify checks named paths, or every file changed since the merge base with --base (tree included).
func runReviewSimplify(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("review simplify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base", "main", "compare the working tree with the merge base of this ref and HEAD")
	repo := fs.String("repo", "", "repository (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(reviewSimplifyLine))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "review simplify", nil, *format); code != -1 {
		return code
	}
	root, err := planRepoRoot(*repo)
	if err != nil {
		return failRuntime(streams, "review simplify", err)
	}
	report := simplifyReport{Repo: root, Files: pos}
	if len(pos) == 0 {
		report.Base = *base
		if report.Files, err = changedSinceBase(ctx, root, *base); err != nil {
			return failRuntime(streams, "review simplify", err)
		}
	}
	report.Files = nonNilSlice(report.Files)
	if report.Findings, err = simplifyFindings(ctx, root, report.Files); err != nil {
		return failRuntime(streams, "review simplify", err)
	}
	report.Findings = nonNilSlice(report.Findings)
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "files: %d  findings: %d\n", len(report.Files), len(report.Findings))
	for _, f := range report.Findings {
		line := fmt.Sprintf("  %s:%d  %s [%s] %s", f.File, f.Line, f.Rule, f.Severity, f.Message)
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

// changedSinceBase lists tracked files that differ between the merge base and the working tree.
func changedSinceBase(ctx context.Context, repo, base string) ([]string, error) {
	mb, err := gitx.MergeBase(ctx, repo, base, "HEAD")
	if err != nil {
		return nil, err
	}
	return proc.GitNUL(ctx, repo, "--no-optional-locks", "diff", "--name-only", "-z",
		"--no-ext-diff", "--no-textconv", mb, "--")
}

// simplifyFindings runs the codegraph Go quality caps per Go file and the Markdown checks over the .md files.
func simplifyFindings(ctx context.Context, repo string, files []string) ([]analyze.Finding, error) {
	var findings []analyze.Finding
	var markdown []string
	for _, file := range files {
		abs := file
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(repo, file)
		}
		switch {
		case strings.HasSuffix(file, ".go"):
			found, err := goQualityFindings(repo, abs)
			if err != nil {
				return findings, err
			}
			findings = append(findings, found...)
		case strings.HasSuffix(file, ".md"):
			if _, err := os.Stat(abs); err == nil {
				markdown = append(markdown, abs)
			}
		}
	}
	if len(markdown) == 0 {
		return findings, nil
	}
	md, err := analyze.CheckMarkdown(ctx, repo, markdown, "")
	return append(findings, md...), err
}

// goQualityFindings skips a deleted file; a parse error still reports what the partial syntax tree shows.
func goQualityFindings(repo, abs string) ([]analyze.Finding, error) {
	src, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(repo, abs)
	if err != nil {
		rel = abs
	}
	rel = filepath.ToSlash(rel)
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, rel, src, parser.ParseComments)
	lines := bytes.Count(src, []byte("\n"))
	if len(src) > 0 && !bytes.HasSuffix(src, []byte("\n")) {
		lines++
	}
	var out []analyze.Finding
	for _, q := range extract.AnalyzeGoQuality(rel, fset, f, lines, strings.HasSuffix(rel, "_test.go")) {
		out = append(out, analyze.Finding{File: q.File, Line: q.Line, EndLine: q.EndLine, Rule: q.Rule,
			Severity: status.Severity(q.Severity), Message: q.Message})
	}
	return out, nil
}
