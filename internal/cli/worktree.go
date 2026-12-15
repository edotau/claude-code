package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/mail"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

// NewWorktreeVerb returns the top-level "worktree" verb: lane create, status, commit, enqueue, land, remove, sweep.
func NewWorktreeVerb() verb.Verb {
	return verb.FromSpec("create, commit, land, and clean worktree lanes", worktreeSpec)
}

var worktreeValueFlags = []string{
	"format", "base", "parent", "root", "lane", "role", "m", "author", "target", "gate-cmd",
	"workdir", "pool-profile", "agent-type",
}

func worktreeSpec() verb.Spec {
	return verb.Spec{
		Name:       "worktree",
		ValueFlags: worktreeValueFlags,
		Commands: []verb.Command{
			{Name: "commit", Group: "LANES", Summary: "commit every change in the lane; AI-attribution footers are rejected", Run: runWorktreeCommit},
			{Name: "create", Group: "LANES", Summary: "create a real branch and a worktree on its worktree/ branch", Run: runWorktreeCreate},
			{Name: "gate", Group: "LANES", Summary: "run build and vet readiness gate in a lane or the current checkout", Run: runWorktreeGate},
			{Name: "remove", Group: "LANES", Summary: "delete the lane's worktree, branch and refs", Run: runWorktreeRemove},
			{Name: "status", Group: "LANES", Summary: "list lanes with ahead, behind, dirty and queued state", Run: runWorktreeStatus, Alias: "list"},
			{Name: "sweep", Group: "LANES", Summary: "remove merged worktrees whose recorded owner process is dead", Run: runWorktreeSweep, Alias: "clean"},
			{Name: "enqueue", Group: "TRAIN", Summary: "queue the lane's branch tip on the merge train", Run: runWorktreeEnqueue},
			{Name: "land", Group: "TRAIN", Summary: "queue a lane if given, then run the merge train", Run: runWorktreeLand},
			{Name: "run", Group: "TRAIN", Summary: "split paths into codegraph waves and run lane create, edit, gate, land and sweep", Run: runWorktreePipeline, Alias: "wave"},
		},
	}
}

func runWorktreePipeline(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts workflow.RunOpts
	target := fs.String("target", "main", "target branch for the speculative merge train")
	clean := fs.Bool("clean", true, "sweep merged dead-owner worktree after landing")
	fs.StringVar(&opts.Format, "format", "tree", "output format (tree|text|json|stream)")
	fs.StringVar(&opts.Workdir, "workdir", "", "working directory (default: repo root)")
	fs.StringVar(&opts.PoolProfile, "pool-profile", "", "agent pool profile name")
	fs.StringVar(&opts.AgentType, "agent-type", "", "default roster agent type for worker stages")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<lane> [paths...]"))
	if code != -1 {
		return code
	}
	if len(pos) < 1 || (opts.Format != "text" && opts.Format != "tree" && opts.Format != "json" && opts.Format != "stream") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<lane> [paths...]"))
		return verb.ExitUsage
	}
	vars := workflow.Vars{
		"lane": pos[0], "target": *target, "clean": *clean, "paths": pos[1:],
	}
	return executeWorkflowDoc(ctx, defaultGraphBackend(), lane.CodegraphProgram(), vars, opts, streams)
}

// worktreeArgs is the parsed shape every subcommand shares: positionals, the output format and the checkout.
type worktreeArgs struct {
	pos    []string
	format string
	repo   string
}

// parseWorktree parses fs (adding --format when withFormat), wants exactly n positionals unless n < 0; -1 means ok.
func parseWorktree(fs *flag.FlagSet, args []string, streams verb.IO, n int, withFormat bool) (worktreeArgs, int) {
	positionals := "[<lane>]"
	if n > 0 {
		positionals = "<lane>"
	}
	fs.SetOutput(io.Discard)
	parsed := worktreeArgs{format: "text"}
	if withFormat {
		fs.StringVar(&parsed.format, "format", "text", "output format (text|json)")
	}
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, positionals))
	if code != -1 {
		return parsed, code
	}
	if n >= 0 && len(pos) != n {
		fmt.Fprintf(streams.Err, "claude-code %s: want %d argument(s), got %q\n\n", fs.Name(), n, pos)
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, positionals))
		return parsed, verb.ExitUsage
	}
	if code := verb.CheckTextJSON(streams, fs.Name(), nil, parsed.format); code != -1 {
		return parsed, code
	}
	repo, err := paths.RepoRoot("")
	if err != nil {
		return parsed, verb.FailRuntime(streams, fs.Name(), err)
	}
	parsed.pos, parsed.repo = pos, repo
	return parsed, -1
}

type worktreeCreateOut struct {
	Schema int `json:"schema"`
	subagents.Lane
	Reused bool `json:"reused,omitempty"`
}

type worktreeStatusDoc struct {
	Schema int          `json:"schema"`
	Lanes  []lane.State `json:"lanes"`
}

type worktreeGateOut struct {
	Schema     int    `json:"schema"`
	Lane       string `json:"lane,omitempty"`
	Dir        string `json:"dir"`
	Passed     bool   `json:"passed"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output,omitempty"`
}

func runWorktreeCreate(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree create", flag.ContinueOnError)
	from := fs.String("from", "", "where the new real branch starts: main (fresh) or current (head of this checkout)")
	base := fs.String("base", "", "existing branch a run's worktree works under and lands on; used instead of --from")
	root := fs.String("root", "", "directory holding lane worktrees (default: ~/worktrees/<repo>)")
	role := fs.String("role", "", "lane role (work|collector|review; review-fix slugs default to review)")
	reuse := fs.Bool("reuse", false, "reuse an existing open lane and fast-forward it when clean and merged")
	var parents verb.MultiStringFlag
	fs.Var(&parents, "parent", "lane this lane is stacked on (repeatable)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	opts := lane.CreateOpts{
		Repo: parsed.repo, Slug: ids.LaneName(parsed.pos[0]), Base: *base, Root: *root,
		Role: subagents.LaneRole(strings.TrimSpace(*role)), Reuse: *reuse,
	}
	for _, parent := range parents {
		opts.Parents = append(opts.Parents, ids.LaneName(parent))
	}
	ln, reused, err := startLane(ctx, opts, subagents.LaneStart(strings.ToLower(strings.TrimSpace(*from))), streams)
	if err != nil {
		return verb.FailRuntime(streams, "worktree create", err)
	}
	gateway.WarmDaemonPiPool(ctx, ln.Path)
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, worktreeCreateOut{Schema: 1, Lane: ln, Reused: reused})
	}
	action := "created"
	if reused {
		action = "reused"
	}
	fmt.Fprintf(streams.Out, "%s lane %s\n  path:        %s\n  works on:    %s\n  real branch: %s\n  started at:  %s\n",
		action, ln.Name, ln.Path, ln.Branch, ln.Target, ln.Base)
	return verb.ExitOK
}

// startLane asks at a terminal when the start is missing; elsewhere the question is the error, for the caller to relay.
func startLane(
	ctx context.Context, opts lane.CreateOpts, from subagents.LaneStart, streams verb.IO,
) (subagents.Lane, bool, error) {
	ln, reused, err := lane.Start(ctx, opts, from)
	var need *lane.NeedStartError
	if !errors.As(err, &need) {
		return ln, reused, err
	}
	in, ok := streams.In.(*os.File)
	if !ok || !textx.IsTerminal(in.Fd()) {
		return ln, false, fmt.Errorf("%w\nask the user, then pass --from main or --from current", err)
	}
	fmt.Fprintf(streams.Err, "%s\nmain or current? ", need.Choice.Question())
	answer, readErr := bufio.NewReader(in).ReadString('\n')
	if from = subagents.LaneStart(strings.ToLower(strings.TrimSpace(answer))); from == "" {
		return ln, false, errors.Join(errors.New("no start chosen; nothing was created"), readErr)
	}
	return lane.Start(ctx, opts, from)
}

func runWorktreeStatus(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree status", flag.ContinueOnError)
	only := fs.String("lane", "", "show only this lane")
	schema := fs.Bool("schema", false, "wrap JSON output in a schema-1 object ({schema, lanes})")
	parsed, code := parseWorktree(fs, args, streams, 0, true)
	if code != -1 {
		return code
	}
	states, err := lane.Inspect(ctx, parsed.repo)
	if err != nil {
		return verb.FailRuntime(streams, "worktree status", err)
	}
	rows := make([]lane.State, 0, len(states))
	for _, state := range states {
		if *only == "" || string(state.Name) == *only {
			rows = append(rows, state)
		}
	}
	if *only != "" && len(rows) == 0 {
		return verb.FailRuntime(streams, "worktree status", fmt.Errorf("no lane named %q", *only))
	}
	if parsed.format == "json" {
		if *schema {
			return verb.WriteJSONExit(streams, worktreeStatusDoc{Schema: 1, Lanes: rows})
		}
		return verb.WriteJSONExit(streams, rows)
	}
	fmt.Fprintf(streams.Out, "%d lanes\n", len(rows))
	for _, state := range rows {
		writeLaneState(streams.Out, state)
	}
	return verb.ExitOK
}

func runWorktreeGate(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree gate", flag.ContinueOnError)
	gateCmd := fs.String("gate-cmd", "", "shell command replacing the go build and go vet gate")
	parsed, code := parseWorktree(fs, args, streams, -1, true)
	if code != -1 {
		return code
	}
	if len(parsed.pos) > 1 {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<lane>]"))
		return verb.ExitUsage
	}
	dir, laneName, err := resolveGateTarget(ctx, parsed.repo, parsed.pos)
	if err != nil {
		return verb.FailRuntime(streams, "worktree gate", err)
	}
	var cmdArgs []string
	if strings.TrimSpace(*gateCmd) != "" {
		cmdArgs = []string{*gateCmd}
	}
	res, err := lane.RunGate(ctx, dir, cmdArgs...)
	if err != nil {
		return verb.FailRuntime(streams, "worktree gate", err)
	}
	out := worktreeGateOut{
		Schema: 1, Lane: laneName, Dir: dir, Passed: res.Passed,
		ExitCode: res.ExitCode, DurationMS: res.Elapsed.Milliseconds(), Output: strings.TrimSpace(res.Output),
	}
	return writeWorktreeGate(streams, parsed.format, out)
}

func resolveGateTarget(ctx context.Context, repo string, pos []string) (string, string, error) {
	if len(pos) == 0 {
		return repo, "", nil
	}
	ln, _, ok, err := lane.Load(ctx, repo, ids.LaneName(pos[0]))
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("no lane named %q", pos[0])
	}
	return ln.Path, pos[0], nil
}

func writeWorktreeGate(streams verb.IO, format string, out worktreeGateOut) int {
	if format == "json" {
		if jc := verb.WriteJSONExit(streams, out); jc != verb.ExitOK {
			return jc
		}
	} else {
		state := "pass"
		if !out.Passed {
			state = fmt.Sprintf("fail (exit %d)", out.ExitCode)
		}
		target := out.Dir
		if out.Lane != "" {
			target = out.Lane
		}
		fmt.Fprintf(streams.Out, "gate %s: %s (%dms)\n", target, state, out.DurationMS)
		if out.Output != "" && !out.Passed {
			fmt.Fprintln(streams.Out, out.Output)
		}
	}
	if !out.Passed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func writeLaneState(w io.Writer, state lane.State) {
	marks := []string{string(state.Status)}
	flags := []bool{state.Dirty, state.Queued, state.Landed, state.Ejected}
	for i, mark := range []string{"dirty", "queued", "landed", "ejected"} {
		if flags[i] {
			marks = append(marks, mark)
		}
	}
	fmt.Fprintf(w, "  %-28s -> %-12s +%d -%d  %s\n", state.Name, state.Target, state.Ahead, state.Behind,
		strings.Join(marks, " "))
	if state.Problem != "" {
		fmt.Fprintf(w, "      problem: %s\n", state.Problem)
	}
}

func runWorktreeCommit(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree commit", flag.ContinueOnError)
	msg := fs.String("m", "", "commit message")
	author := fs.String("author", "", "commit author as \"Name <email>\" (default: git config)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	name := parsed.pos[0]
	ln, _, ok, err := lane.Load(ctx, parsed.repo, ids.LaneName(name))
	if err == nil && !ok {
		err = fmt.Errorf("no lane named %q", name)
	}
	if err == nil {
		err = setCommitAuthor(*author)
	}
	if err != nil {
		return verb.FailRuntime(streams, "worktree commit", err)
	}
	head, err := lane.Commit(ctx, ln.Path, *msg)
	if err != nil {
		return verb.FailRuntime(streams, "worktree commit", err)
	}
	out := worktreeCommitOut{Lane: name, Commit: head, Static: laneStaticFindings(ctx, ln)}
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, out)
	}
	fmt.Fprintf(streams.Out, "%s: committed %s\n", name, head)
	if len(out.Static) > 0 {
		fmt.Fprintf(streams.Out, "static findings on the lane's changed files (report only): %d\n", len(out.Static))
	}
	for _, f := range out.Static {
		fmt.Fprintf(streams.Out, "  %-8s %s:%d  %s\n", f.Severity, f.File, f.Line, f.Claim)
	}
	return verb.ExitOK
}

type worktreeCommitOut struct {
	Lane   string              `json:"lane"`
	Commit string              `json:"commit"`
	Static []subagents.Finding `json:"static_findings,omitempty"`
}

// laneStaticFindings is the review static pre-pass over the lane's changed files; it reports and never fails a commit.
func laneStaticFindings(ctx context.Context, ln subagents.Lane) []subagents.Finding {
	files, err := review.ChangedSinceBase(ctx, ln.Path, ln.Target)
	if err != nil || len(files) == 0 {
		return nil
	}
	findings, _ := review.CollectStatic(ctx, ln.Path, files, defaultGraphBackend(), nil)
	return findings
}

// setCommitAuthor exports the author to git through this process's environment, which lane.Commit's git inherits.
func setCommitAuthor(author string) error {
	if author == "" {
		return nil
	}
	addr, err := mail.ParseAddress(author)
	if err != nil || addr.Name == "" {
		return fmt.Errorf("--author %q: want \"Name <email>\"", author)
	}
	return errors.Join(os.Setenv("GIT_AUTHOR_NAME", addr.Name), os.Setenv("GIT_AUTHOR_EMAIL", addr.Address))
}

// commitAndEnqueue commits the lane first when msg is set; a lane with nothing new to commit still queues its tip.
func commitAndEnqueue(ctx context.Context, repo, laneName, target, msg string) (gitx.QueueEntry, error) {
	if msg != "" {
		ln, _, ok, err := lane.Load(ctx, repo, ids.LaneName(laneName))
		if err == nil && !ok {
			err = fmt.Errorf("no lane named %q", laneName)
		}
		if err == nil {
			_, err = lane.Commit(ctx, ln.Path, msg)
		}
		if err != nil && !errors.Is(err, lane.ErrNothingToCommit) {
			return gitx.QueueEntry{}, err
		}
	}
	return lane.EnqueueOn(ctx, repo, laneName, target)
}

func runWorktreeEnqueue(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree enqueue", flag.ContinueOnError)
	target := fs.String("target", "", "branch to land on (default: the lane's recorded target)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	entry, err := lane.EnqueueOn(ctx, parsed.repo, parsed.pos[0], strings.TrimPrefix(*target, "refs/heads/"))
	if err != nil {
		return verb.FailRuntime(streams, "worktree enqueue", err)
	}
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, entry)
	}
	fmt.Fprintf(streams.Out, "%s: queued %s onto %s\n  ref: %s\n", parsed.pos[0], entry.TipOID, entry.Ref.Target(),
		entry.Ref)
	return verb.ExitOK
}

func runWorktreeLand(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree land", flag.ContinueOnError)
	target := fs.String("target", "", "branch to land on (default: the lane's target, else main)")
	gateCmd := fs.String("gate-cmd", "", "shell command replacing the go build and go vet gate")
	clean := fs.Bool("clean", false, "remove landed lane worktrees and branches immediately")
	msg := fs.String("m", "", "commit the lane's changes with this message before landing (needs <lane>)")
	parsed, code := parseWorktree(fs, args, streams, -1, true)
	if code != -1 {
		return code
	}
	if len(parsed.pos) > 1 || (*msg != "" && len(parsed.pos) == 0) {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<lane>]"))
		return verb.ExitUsage
	}
	opts := lane.TrainOptions{Repo: parsed.repo, Target: strings.TrimPrefix(*target, "refs/heads/"), Gate: *gateCmd}
	laneName := ""
	if len(parsed.pos) == 1 {
		laneName = parsed.pos[0]
		entry, err := commitAndEnqueue(ctx, parsed.repo, laneName, opts.Target, *msg)
		if err != nil {
			return verb.FailRuntime(streams, "worktree land", err)
		}
		opts.Target = entry.Ref.Target()
	}
	result, err := lane.RunTrain(ctx, opts)
	if err == nil {
		releaseHeldFixes(ctx, parsed.repo, result.Before, result.After, streams.Err)
	}
	if err == nil && laneName != "" && opts.Target == laneName {
		lane.PresentLanded(ctx, parsed.repo, ids.LaneName(laneName), &result)
	}
	if err == nil && *clean {
		lane.CleanLanded(ctx, parsed.repo, result.Landed, &result.Warnings)
	}
	if parsed.format == "json" {
		_ = verb.WriteJSON(streams.Out, result)
	} else {
		writeLandResult(streams.Out, result)
	}
	if err != nil {
		return verb.FailRuntime(streams, "worktree land", err)
	}
	return landExit(result, laneName)
}

// landExit fails the command when the lane it was asked to land was ejected; other lanes' ejections only report.
func landExit(result lane.TrainResult, laneName string) int {
	for _, receipt := range result.Ejected {
		if laneName != "" && string(receipt.Lane) == laneName {
			return verb.ExitRuntime
		}
	}
	return verb.ExitOK
}

func writeLandResult(w io.Writer, result lane.TrainResult) {
	if !result.Leader && result.Holder != nil {
		fmt.Fprintf(w, "merge train is led by pid %d on %s for %s; queued lanes land in that run\n",
			result.Holder.PID, result.Holder.Host, result.Holder.Target)
		return
	}
	fmt.Fprintf(w, "landed %d, ejected %d, waiting %d\n", len(result.Landed), len(result.Ejected), len(result.Waiting))
	if result.After != "" && result.After != result.Before {
		fmt.Fprintf(w, "  target: %s -> %s\n", result.Before, result.After)
	}
	for _, receipt := range result.Landed {
		fmt.Fprintf(w, "  landed  %s %s\n", receipt.Lane, receipt.TipOID)
	}
	for _, receipt := range result.Ejected {
		fmt.Fprintf(w, "  ejected %s %s (%s)\n", receipt.Lane, receipt.TipOID, receipt.Reason)
		if receipt.Detail != "" {
			fmt.Fprintf(w, "      %s\n", strings.ReplaceAll(receipt.Detail, "\n", "\n      "))
		}
	}
	for _, ref := range result.Waiting {
		fmt.Fprintf(w, "  waiting %s\n", ref.Lane())
	}
	if result.Review != nil {
		fmt.Fprintln(w, "  "+result.Review.Text())
	}
	for _, warning := range result.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
}

func runWorktreeRemove(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree remove", flag.ContinueOnError)
	force := fs.Bool("force", false, "remove a dirty worktree and an unmerged branch")
	parsed, code := parseWorktree(fs, args, streams, 1, false)
	if code != -1 {
		return code
	}
	if err := lane.Remove(ctx, parsed.repo, parsed.pos[0], *force); err != nil {
		return verb.FailRuntime(streams, "worktree remove", err)
	}
	fmt.Fprintf(streams.Out, "removed lane %s\n", parsed.pos[0])
	return verb.ExitOK
}

func runWorktreeSweep(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree sweep", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "report what would be removed without removing it")
	parsed, code := parseWorktree(fs, args, streams, 0, true)
	if code != -1 {
		return code
	}
	report, err := lane.Sweep(ctx, parsed.repo, lane.SweepOptions{DryRun: *dryRun})
	if parsed.format == "json" {
		report.Removed, report.Branches = verb.NonNilSlice(report.Removed), verb.NonNilSlice(report.Branches)
		report.Skipped = verb.NonNilSlice(report.Skipped)
		_ = verb.WriteJSON(streams.Out, report)
	} else {
		writeSweepReport(streams.Out, report)
	}
	if err != nil {
		return verb.FailRuntime(streams, "worktree sweep", err)
	}
	return verb.ExitOK
}

func writeSweepReport(w io.Writer, report lane.SweepReport) {
	did := "removed"
	if report.DryRun {
		did = "would remove"
	}
	fmt.Fprintf(w, "%s %d worktrees, %d branches; kept %d\n", did, len(report.Removed), len(report.Branches),
		len(report.Skipped))
	for _, path := range report.Removed {
		fmt.Fprintf(w, "  %s %s\n", did, path)
	}
	for _, branch := range report.Branches {
		fmt.Fprintf(w, "  %s branch %s\n", did, branch)
	}
	for _, skipped := range report.Skipped {
		fmt.Fprintf(w, "  kept %s: %s\n", skipped.Path, skipped.Reason)
	}
	verb.WriteLine(w, report.Pruned)
}
