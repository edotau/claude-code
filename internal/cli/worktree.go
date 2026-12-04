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
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/flow/lane/sweep"
	"github.com/edotau/claude-code/internal/flow/lane/train"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewWorktreeVerb returns the top-level "worktree" verb: lane create, status, commit, enqueue, land, remove, sweep.
func NewWorktreeVerb() Verb {
	return Verb{
		Name:    "worktree",
		Summary: "create, commit, land, and clean worktree lanes",
		Run:     runWorktree,
	}
}

var worktreeValueFlags = []string{"format", "base", "parent", "root", "lane", "m", "author", "target", "gate-cmd"}

func runWorktree(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "worktree",
		valueFlags: worktreeValueFlags,
		subs: map[string]subVerbHandler{
			"create":  runWorktreeCreate,
			"status":  runWorktreeStatus,
			"commit":  runWorktreeCommit,
			"enqueue": runWorktreeEnqueue,
			"land":    runWorktreeLand,
			"remove":  runWorktreeRemove,
			"sweep":   runWorktreeSweep,
			"list":    runWorktreeStatus,
			"clean":   runWorktreeSweep,
		},
		usage: printWorktreeUsage,
	})
}

func printWorktreeUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code worktree <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  create <lane> [--base REF] [--parent LANE]... [--root DIR] [--format text|json]")
	fmt.Fprintln(w, "      add a linked worktree on a new branch and record the lane")
	fmt.Fprintln(w, "  status [--lane NAME] [--format text|json]")
	fmt.Fprintln(w, "      list lanes with ahead, behind, dirty and queued state (alias: list)")
	fmt.Fprintln(w, "  commit <lane> -m MSG [--author \"Name <email>\"] [--format text|json]")
	fmt.Fprintln(w, "      commit every change in the lane; AI-attribution footers are rejected")
	fmt.Fprintln(w, "  enqueue <lane> [--target BRANCH] [--format text|json]")
	fmt.Fprintln(w, "      queue the lane's branch tip on the merge train")
	fmt.Fprintln(w, "  land [<lane>] [--target BRANCH] [--gate-cmd CMD] [--format text|json]")
	fmt.Fprintln(w, "      queue <lane> if given, then run the merge train (default gate: go build and go vet)")
	fmt.Fprintln(w, "  remove <lane> [--force]")
	fmt.Fprintln(w, "      delete the lane's worktree, branch and refs; --force drops dirty or unmerged work")
	fmt.Fprintln(w, "  sweep [--dry-run] [--format text|json]")
	fmt.Fprintln(w, "      remove merged worktrees whose recorded owner process is dead (alias: clean)")
}

// worktreeArgs is the parsed shape every subcommand shares: positionals, the output format and the checkout.
type worktreeArgs struct {
	pos    []string
	format string
	repo   string
}

// parseWorktree parses fs (adding --format when withFormat), wants exactly n positionals unless n < 0; -1 means ok.
func parseWorktree(fs *flag.FlagSet, args []string, streams IO, n int, withFormat bool) (worktreeArgs, int) {
	fs.SetOutput(io.Discard)
	parsed := worktreeArgs{format: "text"}
	if withFormat {
		fs.StringVar(&parsed.format, "format", "text", "output format (text|json)")
	}
	pos, code := parseFlags(fs, args, streams, printWorktreeUsage)
	if code != -1 {
		return parsed, code
	}
	if n >= 0 && len(pos) != n {
		fmt.Fprintf(streams.Err, "claude-code %s: want %d argument(s), got %q\n\n", fs.Name(), n, pos)
		paintUsage(streams.Err, printWorktreeUsage)
		return parsed, ExitUsage
	}
	if code := checkTextJSON(streams, fs.Name(), nil, parsed.format); code != -1 {
		return parsed, code
	}
	repo, err := paths.RepoRoot("")
	if err != nil {
		return parsed, failRuntime(streams, fs.Name(), err)
	}
	parsed.pos, parsed.repo = pos, repo
	return parsed, -1
}

func runWorktreeCreate(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree create", flag.ContinueOnError)
	base := fs.String("base", "", "revision the lane branch starts at (default: the current branch)")
	root := fs.String("root", "", "directory holding lane worktrees (default: ~/worktrees/<repo>)")
	var parents multiStringFlag
	fs.Var(&parents, "parent", "lane this lane is stacked on (repeatable)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	opts := manager.CreateOpts{Repo: parsed.repo, Slug: ids.LaneName(parsed.pos[0]), Base: *base, Root: *root}
	for _, parent := range parents {
		opts.Parents = append(opts.Parents, ids.LaneName(parent))
	}
	lane, err := manager.Create(ctx, opts)
	if err != nil {
		return failRuntime(streams, "worktree create", err)
	}
	if parsed.format == "json" {
		return writeJSONExit(streams, lane)
	}
	fmt.Fprintf(streams.Out, "created lane %s\n  path:   %s\n  branch: %s\n  target: %s\n  base:   %s\n",
		lane.Name, lane.Path, lane.Branch, lane.Target, lane.Base)
	return ExitOK
}

func runWorktreeStatus(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree status", flag.ContinueOnError)
	only := fs.String("lane", "", "show only this lane")
	parsed, code := parseWorktree(fs, args, streams, 0, true)
	if code != -1 {
		return code
	}
	states, err := manager.Inspect(ctx, parsed.repo)
	if err != nil {
		return failRuntime(streams, "worktree status", err)
	}
	rows := make([]manager.State, 0, len(states))
	for _, state := range states {
		if *only == "" || string(state.Name) == *only {
			rows = append(rows, state)
		}
	}
	if *only != "" && len(rows) == 0 {
		return failRuntime(streams, "worktree status", fmt.Errorf("no lane named %q", *only))
	}
	if parsed.format == "json" {
		return writeJSONExit(streams, rows)
	}
	fmt.Fprintf(streams.Out, "%d lanes\n", len(rows))
	for _, state := range rows {
		writeLaneState(streams.Out, state)
	}
	return ExitOK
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

func runWorktreeCommit(ctx context.Context, args []string, streams IO) int {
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
		return failRuntime(streams, "worktree commit", err)
	}
	head, err := manager.Commit(ctx, lane.Path, *msg)
	if err != nil {
		return failRuntime(streams, "worktree commit", err)
	}
	if parsed.format == "json" {
		return writeJSONExit(streams, map[string]string{"lane": name, "commit": head})
	}
	fmt.Fprintf(streams.Out, "%s: committed %s\n", name, head)
	return ExitOK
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

func runWorktreeEnqueue(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree enqueue", flag.ContinueOnError)
	target := fs.String("target", "", "branch to land on (default: the lane's recorded target)")
	parsed, code := parseWorktree(fs, args, streams, 1, true)
	if code != -1 {
		return code
	}
	entry, err := enqueueLane(ctx, parsed.repo, parsed.pos[0], strings.TrimPrefix(*target, "refs/heads/"))
	if err != nil {
		return failRuntime(streams, "worktree enqueue", err)
	}
	if parsed.format == "json" {
		return writeJSONExit(streams, entry)
	}
	fmt.Fprintf(streams.Out, "%s: queued %s onto %s\n  ref: %s\n", parsed.pos[0], entry.TipOID, entry.Ref.Target(),
		entry.Ref)
	return ExitOK
}

func runWorktreeLand(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree land", flag.ContinueOnError)
	target := fs.String("target", "", "branch to land on (default: the lane's target, else main)")
	gateCmd := fs.String("gate-cmd", "", "shell command replacing the go build and go vet gate")
	parsed, code := parseWorktree(fs, args, streams, -1, true)
	if code != -1 {
		return code
	}
	if len(parsed.pos) > 1 {
		paintUsage(streams.Err, printWorktreeUsage)
		return ExitUsage
	}
	opts := train.Options{Repo: parsed.repo, Target: strings.TrimPrefix(*target, "refs/heads/"), Gate: *gateCmd}
	lane := ""
	if len(parsed.pos) == 1 {
		lane = parsed.pos[0]
		entry, err := enqueueLane(ctx, parsed.repo, lane, opts.Target)
		if err != nil {
			return failRuntime(streams, "worktree land", err)
		}
		opts.Target = entry.Ref.Target()
	}
	result, err := train.Run(ctx, opts)
	if parsed.format == "json" {
		_ = writeJSON(streams.Out, result)
	} else {
		writeLandResult(streams.Out, result)
	}
	if err != nil {
		return failRuntime(streams, "worktree land", err)
	}
	return landExit(result, lane)
}

// landExit fails the command when the lane it was asked to land was ejected; other lanes' ejections only report.
func landExit(result train.Result, lane string) int {
	for _, receipt := range result.Ejected {
		if lane != "" && string(receipt.Lane) == lane {
			return ExitRuntime
		}
	}
	return ExitOK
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

func runWorktreeRemove(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree remove", flag.ContinueOnError)
	force := fs.Bool("force", false, "remove a dirty worktree and an unmerged branch")
	parsed, code := parseWorktree(fs, args, streams, 1, false)
	if code != -1 {
		return code
	}
	if err := manager.Remove(ctx, parsed.repo, parsed.pos[0], *force); err != nil {
		return failRuntime(streams, "worktree remove", err)
	}
	fmt.Fprintf(streams.Out, "removed lane %s\n", parsed.pos[0])
	return ExitOK
}

func runWorktreeSweep(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("worktree sweep", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "report what would be removed without removing it")
	parsed, code := parseWorktree(fs, args, streams, 0, true)
	if code != -1 {
		return code
	}
	report, err := sweep.Sweep(ctx, parsed.repo, sweep.Options{DryRun: *dryRun})
	if parsed.format == "json" {
		report.Removed, report.Branches = nonNilSlice(report.Removed), nonNilSlice(report.Branches)
		report.Skipped = nonNilSlice(report.Skipped)
		_ = writeJSON(streams.Out, report)
	} else {
		writeSweepReport(streams.Out, report)
	}
	if err != nil {
		return failRuntime(streams, "worktree sweep", err)
	}
	return ExitOK
}

func writeSweepReport(w io.Writer, report sweep.Report) {
	verb := "removed"
	if report.DryRun {
		verb = "would remove"
	}
	fmt.Fprintf(w, "%s %d worktrees, %d branches; kept %d\n", verb, len(report.Removed), len(report.Branches),
		len(report.Skipped))
	for _, path := range report.Removed {
		fmt.Fprintf(w, "  %s %s\n", verb, path)
	}
	for _, branch := range report.Branches {
		fmt.Fprintf(w, "  %s branch %s\n", verb, branch)
	}
	for _, skipped := range report.Skipped {
		fmt.Fprintf(w, "  kept %s: %s\n", skipped.Path, skipped.Reason)
	}
	writeLine(w, report.Pruned)
}
