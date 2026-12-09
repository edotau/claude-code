package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/flow/lane/sweep"
	"github.com/edotau/claude-code/internal/flow/lane/train"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// NewWorktreeVerb returns the top-level "worktree" verb: lane create, status, commit, enqueue, land, remove, sweep.
func NewWorktreeVerb() verb.Verb {
	return verb.FromSpec("create, commit, land, and clean worktree lanes", worktreeSpec)
}

var worktreeValueFlags = []string{"format", "base", "parent", "root", "lane", "role", "m", "author", "target", "gate-cmd"}

func worktreeSpec() verb.Spec {
	return verb.Spec{
		Name:       "worktree",
		ValueFlags: worktreeValueFlags,
		Commands: []verb.Command{
			{Name: "commit", Group: "LANES", Summary: "commit every change in the lane; AI-attribution footers are rejected", Run: runWorktreeCommit},
			{Name: "create", Group: "LANES", Summary: "add a linked worktree on a new branch and record the lane", Run: runWorktreeCreate},
			{Name: "remove", Group: "LANES", Summary: "delete the lane's worktree, branch and refs", Run: runWorktreeRemove},
			{Name: "status", Group: "LANES", Summary: "list lanes with ahead, behind, dirty and queued state", Run: runWorktreeStatus, Alias: "list"},
			{Name: "sweep", Group: "LANES", Summary: "remove merged worktrees whose recorded owner process is dead", Run: runWorktreeSweep, Alias: "clean"},
			{Name: "enqueue", Group: "TRAIN", Summary: "queue the lane's branch tip on the merge train", Run: runWorktreeEnqueue},
			{Name: "land", Group: "TRAIN", Summary: "queue a lane if given, then run the merge train", Run: runWorktreeLand},
		},
	}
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
	subagents.Lane
	Reused bool `json:"reused,omitempty"`
}

func createOrReuseLane(
	ctx context.Context, repo, slug, base, root, role string, reuse bool, parents []string,
) (subagents.Lane, bool, error) {
	opts := manager.CreateOpts{
		Repo: repo, Slug: ids.LaneName(slug), Base: base, Root: root,
		Role: subagents.LaneRole(strings.TrimSpace(role)), Reuse: reuse,
	}
	for _, parent := range parents {
		opts.Parents = append(opts.Parents, ids.LaneName(parent))
	}
	if opts.Reuse || opts.Role == subagents.LaneReview || manager.IsReviewFixSlug(slug) {
		return manager.Ensure(ctx, opts)
	}
	lane, err := manager.Create(ctx, opts)
	return lane, false, err
}

func runWorktreeCreate(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree create", flag.ContinueOnError)
	base := fs.String("base", "", "revision the lane branch starts at (default: the current branch)")
	root := fs.String("root", "", "directory holding lane worktrees (default: ~/worktrees/<repo>)")
	role := fs.String("role", "", "lane role (work|collector|review; review-fix slugs default to review)")
	reuse := fs.Bool("reuse", false, "reuse an existing open lane and fast-forward it when clean and merged")
	var parents verb.MultiStringFlag
	fs.Var(&parents, "parent", "lane this lane is stacked on (repeatable)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	lane, reused, err := createOrReuseLane(ctx, parsed.repo, parsed.pos[0], *base, *root, *role, *reuse, parents)
	if err != nil {
		return verb.FailRuntime(streams, "worktree create", err)
	}
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, worktreeCreateOut{Lane: lane, Reused: reused})
	}
	action := "created"
	if reused {
		action = "reused"
	}
	fmt.Fprintf(streams.Out, "%s lane %s\n  path:   %s\n  branch: %s\n  target: %s\n  base:   %s\n",
		action, lane.Name, lane.Path, lane.Branch, lane.Target, lane.Base)
	return verb.ExitOK
}

func runWorktreeStatus(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree status", flag.ContinueOnError)
	only := fs.String("lane", "", "show only this lane")
	parsed, code := parseWorktree(fs, args, streams, 0, true)
	if code != -1 {
		return code
	}
	states, err := manager.Inspect(ctx, parsed.repo)
	if err != nil {
		return verb.FailRuntime(streams, "worktree status", err)
	}
	rows := make([]manager.State, 0, len(states))
	for _, state := range states {
		if *only == "" || string(state.Name) == *only {
			rows = append(rows, state)
		}
	}
	if *only != "" && len(rows) == 0 {
		return verb.FailRuntime(streams, "worktree status", fmt.Errorf("no lane named %q", *only))
	}
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	fmt.Fprintf(streams.Out, "%d lanes\n", len(rows))
	for _, state := range rows {
		writeLaneState(streams.Out, state)
	}
	return verb.ExitOK
}

func writeLaneState(w io.Writer, state manager.State) {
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
	lane, _, ok, err := manager.Load(ctx, parsed.repo, ids.LaneName(name))
	if err == nil && !ok {
		err = fmt.Errorf("no lane named %q", name)
	}
	if err == nil {
		err = setCommitAuthor(*author)
	}
	if err != nil {
		return verb.FailRuntime(streams, "worktree commit", err)
	}
	head, err := manager.Commit(ctx, lane.Path, *msg)
	if err != nil {
		return verb.FailRuntime(streams, "worktree commit", err)
	}
	if parsed.format == "json" {
		return verb.WriteJSONExit(streams, map[string]string{"lane": name, "commit": head})
	}
	fmt.Fprintf(streams.Out, "%s: committed %s\n", name, head)
	return verb.ExitOK
}

// setCommitAuthor exports the author to git through this process's environment, which manager.Commit's git inherits.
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

// enqueueLane queues on the lane's recorded target via manager.Enqueue; another --target queues the same tip there.
func enqueueLane(ctx context.Context, repo, lane, target string) (refs.QueueEntry, error) {
	if target == "" {
		return manager.Enqueue(ctx, repo, lane)
	}
	name := ids.LaneName(lane)
	record, _, ok, err := manager.Load(ctx, repo, name)
	if err != nil {
		return refs.QueueEntry{}, err
	}
	if !ok || record.Target == target {
		return manager.Enqueue(ctx, repo, lane)
	}
	tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+record.Branch+"^{commit}")
	if err != nil {
		return refs.QueueEntry{}, err
	}
	ref, err := refs.Enqueue(ctx, repo, target, name, tip, time.Now())
	return refs.QueueEntry{Ref: ref, TipOID: tip}, err
}

func runWorktreeEnqueue(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("worktree enqueue", flag.ContinueOnError)
	target := fs.String("target", "", "branch to land on (default: the lane's recorded target)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	entry, err := enqueueLane(ctx, parsed.repo, parsed.pos[0], strings.TrimPrefix(*target, "refs/heads/"))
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
	parsed, code := parseWorktree(fs, args, streams, -1, true)
	if code != -1 {
		return code
	}
	if len(parsed.pos) > 1 {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<lane>]"))
		return verb.ExitUsage
	}
	opts := train.Options{Repo: parsed.repo, Target: strings.TrimPrefix(*target, "refs/heads/"), Gate: *gateCmd}
	lane := ""
	if len(parsed.pos) == 1 {
		lane = parsed.pos[0]
		entry, err := enqueueLane(ctx, parsed.repo, lane, opts.Target)
		if err != nil {
			return verb.FailRuntime(streams, "worktree land", err)
		}
		opts.Target = entry.Ref.Target()
	}
	result, err := train.Run(ctx, opts)
	if err == nil && *clean {
		cleanLandedLanes(ctx, parsed.repo, result.Landed, &result.Warnings)
	}
	if parsed.format == "json" {
		_ = verb.WriteJSON(streams.Out, result)
	} else {
		writeLandResult(streams.Out, result)
	}
	if err != nil {
		return verb.FailRuntime(streams, "worktree land", err)
	}
	return landExit(result, lane)
}

func cleanLandedLanes(ctx context.Context, repo string, landed []subagents.LandReceipt, warnings *[]string) {
	for _, receipt := range landed {
		if err := manager.Remove(ctx, repo, string(receipt.Lane), false); err != nil && warnings != nil {
			*warnings = append(*warnings, fmt.Sprintf("clean %s: %v", receipt.Lane, err))
		}
	}
}

// landExit fails the command when the lane it was asked to land was ejected; other lanes' ejections only report.
func landExit(result train.Result, lane string) int {
	for _, receipt := range result.Ejected {
		if lane != "" && string(receipt.Lane) == lane {
			return verb.ExitRuntime
		}
	}
	return verb.ExitOK
}

func writeLandResult(w io.Writer, result train.Result) {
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
	if err := manager.Remove(ctx, parsed.repo, parsed.pos[0], *force); err != nil {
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
	report, err := sweep.Sweep(ctx, parsed.repo, sweep.Options{DryRun: *dryRun})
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

func writeSweepReport(w io.Writer, report sweep.Report) {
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
