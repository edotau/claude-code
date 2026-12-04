package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

var worktreePage = helptext.Page{
	Usage: "claude-code worktree <command> [flags] [<name>]",
	About: "Create linked worktrees under ~/worktrees/<repo>/, one per lane.\n" +
		"Join task lanes into a collector; review and land the combined change once.",
	Commands: [][2]string{
		{"list", "every worktree with status, reopen and cleanup commands"},
		{"create", "new worktree on branch worktree-<name> (--branch)"},
		{"land", "join a collector, or gate (changed + importer tests) and land it"},
		{"collapse", "pick lanes into one collector; remove each (--dry-run)"},
		{"clean", "remove a landed worktree or its kept branch (--force, --dry-run)"},
		{"clean-all", "remove every eligible worktree (--dry-run|--yes)"},
		{"workspace", "sync (and optionally --open) the repo's VS Code .code-workspace"},
		{"base", "pin the status line's diff base to <ref>, or --clear"},
		{"gate", "print (or --run) the verify gate for --dir (--scope, --lint-check)"},
		{"commit", "commit named files; main session may omit them (-m, --dry-run)"},
		{"pr", "list (--state, --author, --limit) | view|diff <id> | create --title"},
		{"checks", "CI for <id>|--sha; --passed shows the audited push head"},
		{"comment", "comment on a PR <id> (--body-file, --reply-to)"},
	},
	Hint: worktreeVerifyNote + "\n\nclaude-code worktree <command> -h lists that command's flags.",
}

// worktreeVerifyNote explains land's modes and verification gate; it trails both the verb and the land page.
const worktreeVerifyNote = `Land on local: the lane's commits fast-forward your branch; nothing is applied.
A landed path you have uncommitted edits in keeps them, three-way merged; where
both sides changed the same lines, conflict markers are left in it.
Rebase in the lane; a conflict aborts it, keeps the lane as it was, exits 3.
Task lanes join their collector without per-lane review. Review the combined
patch once; land checks the collector's clean ledger against its current tree.
Independent lanes need their own clean ledger (review loop --base <base>).
Go lane gate: build, vet, lint and one go test over the changed + importing
packages on the rebased tree, before the fast-forward; a failure lands nothing.
worktree checks --passed shows the newest passed audit head and push command.
--verify sets the gate, else one is detected (Makefile test, go.mod, pyproject,
package.json, Cargo.toml).
--verify and --no-verify skip the separate head-test queue.
Only --no-verify skips both the gate and the ledger check.`

// cmdWorktree dispatches the worktree verb tree.
func cmdWorktree(args []string) int {
	if code, ok := helpOrBare(worktreePage, args); ok {
		return code
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "gate": // reads a toolchain file only, so it runs outside a git repo
		return cmdWorktreeGate(rest)
	case "pr", "checks", "comment":
		return cmdScm(args)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("worktree: %v", err)
	}
	if sub == "commit" { // acts on the cwd's checkout, main or linked
		return cmdWorktreeCommit(cwd, rest)
	}
	repo, err := worktree.ResolveRepo(cwd)
	// a leading -h returns from the sub-verb's flag parse before repo is touched, so help works outside a repo
	if err != nil && !helptext.WantsHelp(rest) {
		return helptext.Fail("worktree: %v", err)
	}
	if handler, ok := worktreeHandlers[sub]; ok {
		return handler(repo, rest)
	}
	return unknownSub("worktree", sub, worktreePage)
}

var worktreeHandlers = map[string]func(*worktree.Repo, []string) int{
	"list":      cmdWorktreeList,
	"create":    cmdWorktreeCreate,
	"land":      cmdWorktreeLand,
	"collapse":  cmdWorktreeCollapse,
	"clean":     cmdWorktreeClean,
	"clean-all": cmdWorktreeCleanAll,
	"workspace": cmdWorktreeWorkspace,
	"base":      cmdWorktreeBase,
}

func cmdWorktreeBase(_ *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree base", helptext.Page{Usage: "claude-code worktree base <ref> | --clear",
		About: "Pin the current branch's status-line diff base (git config branch.<b>.claudeBase)."})
	clear := fs.Bool("clear", false, "remove the pin; the fork point, upstream or default branch applies")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 && !*clear || len(rest) != 0 && *clear {
		return helptext.FailUsage("worktree base: give one <ref>, or --clear alone")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("worktree base: %v", err)
	}
	ref := ""
	if !*clear {
		ref = rest[0]
	}
	branch, err := worktree.PinBase(cwd, ref, *clear)
	if err != nil {
		return helptext.Fail("worktree base: %v", err)
	}
	if *clear {
		fmt.Printf("%s: base pin cleared\n", branch)
	} else {
		fmt.Printf("%s: base pinned to %s\n", branch, ref)
	}
	return 0
}

func cmdWorktreeList(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree list", helptext.Page{Usage: "claude-code worktree list [flags]",
		About: "List linked worktrees, live lanes first: agent activity, age, commits ahead, dirty, branch, port, reopen path."})
	format := helptext.FormatFlag(fs)
	live := fs.Bool("live", false, "show only lanes with an active agent session")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	return laneList(repo, *format, *live)
}

// cmdWorktreeGate prints the scoped verify gate for --dir; exits 1 when the directory has no toolchain.
func cmdWorktreeGate(args []string) int {
	fs := helptext.NewFlagSet("worktree gate", helptext.Page{Usage: "claude-code worktree gate [flags]",
		About: "Print the scoped verify command for --dir's toolchain; exit 1 if none."})
	dir := fs.String("dir", ".", "repo directory to read the toolchain from")
	scope := fs.String("scope", "", "comma-separated dirs, targets or files (default: whole repo)")
	lintCheck := fs.Bool("lint-check", false, "prefix the agents diff lint check when the Makefile has a lint target")
	run := fs.Bool("run", false, "run the gate once and print {gate,source,exit,changed,failures} as JSON")
	format := helptext.FormatFlag(fs)
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if *run {
		return runWorktreeGate(*dir, textutil.SplitCSV(*scope), *lintCheck)
	}
	gate, source := worktree.ScopedVerifyGate(*dir, textutil.SplitCSV(*scope), *lintCheck)
	if gate == "" {
		return helptext.Fail("no verification gate found in %s", *dir)
	}
	if *format == helptext.JSON {
		return helptext.WriteJSONOrFail("worktree gate", map[string]string{"gate": gate, "source": source})
	}
	if _, err := fmt.Println(gate); err != nil {
		return helptext.Fail("worktree gate: %v", err)
	}
	return 0
}

// runWorktreeGate prints the observed gate result; exit 0 means it ran, a red gate's exit is in the JSON by design.
func runWorktreeGate(dir string, scope []string, lintCheck bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := worktree.RunScopedGate(ctx, dir, scope, lintCheck)
	if err != nil {
		return helptext.Fail("worktree gate: %v", err)
	}
	return helptext.WriteJSONOrFail("worktree gate", r)
}

// cmdWorktreeCommit commits the named files (else this session's claimed ones); 1 refused, 2 usage.
func cmdWorktreeCommit(cwd string, args []string) int {
	fs := helptext.NewFlagSet("worktree commit", helptext.Page{Usage: "claude-code worktree commit -m <message>|--type <t> [flags] [<file>...]",
		About: "One pathspec commit of the named files, else the main session's claimed dirty ones.\n" +
			"Refuses a peer's file or a non-Conventional subject; never pushes.\n" +
			"--task writes Task: <plan-slug> <id>; a named task ticks once the commit is on main.\n" +
			"Quote an id with spaces: --task \"Phase 2.1\".\n" +
			"List the candidates first: claude-code worktree commit --list (no -m)."})
	msg := fs.String("m", "", "commit message; the subject must be a Conventional Commit")
	typ := fs.String("type", "", "Conventional type; with no -m the subject is the one --task's plan title")
	dryRun := fs.Bool("dry-run", false, "print the files and message notes without committing")
	list := fs.Bool("list", false, "print each dirty file as @id<TAB>path and exit; no -m needed")
	var tasks []string
	fs.Func("task", "name an open task `id` (ticks on landing); repeat for several", func(id string) error { tasks = append(tasks, id); return nil })
	plan := fs.String("plan", "", "plan file for --task (default: recent or claimed plans)")
	files, err := helptext.ParseArgs(fs, args) // files come first in the usual call, so flags may follow them
	if err != nil {
		return helptext.ExitCode(err)
	}
	if *list {
		return listCommitCandidates(cwd)
	}
	if *plan != "" {
		top, _ := paths.CheckoutOf(cwd)
		resolved, err := plans.ResolvePlan(top, *plan)
		if err != nil {
			return helptext.FailUsage("worktree commit: %v", err)
		}
		*plan = resolved
	}
	err = worktree.Commit(context.Background(), worktree.CommitRequest{
		Dir: cwd, Message: *msg, Type: *typ, Tasks: tasks, Plan: *plan, Paths: files, DryRun: *dryRun, Out: os.Stdout, Source: callerClaims(),
	})
	var ce *worktree.CommitError
	switch {
	case err == nil:
		if !*dryRun {
			top, _ := paths.CheckoutOf(cwd)
			recordCloseTerms(forTasks(plans.WorktreeName(top), plans.Home(paths.MainCheckout(top)), *plan, tasks), "", os.Stderr)
		}
		return 0
	case errors.As(err, &ce) && ce.Code == 2:
		return helptext.FailUsage("worktree commit: %v", err)
	}
	return helptext.Fail("worktree commit: %v", err)
}

// listCommitCandidates prints one @id<TAB>path line per dirty file.
func listCommitCandidates(cwd string) int {
	cands, err := worktree.Candidates(context.Background(), cwd)
	if err != nil {
		return helptext.Fail("worktree commit: %v", err)
	}
	for _, c := range cands {
		id, path, _ := strings.Cut(c, " ")
		if _, err := fmt.Printf("%s\t%s\n", id, path); err != nil {
			return helptext.Fail("worktree commit: %v", err)
		}
	}
	return 0
}

func cmdWorktreeCreate(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree create", helptext.Page{Usage: "claude-code worktree create [flags] <name>",
		About: "Create ~/worktrees/<repo>/<name> on branch worktree-<name> and print its path (an existing one is reused)."})
	branch := fs.String("branch", "", "branch to use (default worktree-<name>; reused if it already exists)")
	var owns []string
	fs.Func("own", "path the lane edits, comma list; overlap is advice",
		func(v string) error { owns = append(owns, textutil.SplitCSV(v)...); return nil })
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return helptext.Fail("worktree create: give exactly one name")
	}
	return laneCreate(repo, rest[0], *branch, owns)
}

// worktreeLandFlags registers options shared by collapse and land.
func worktreeLandFlags(fs *flag.FlagSet) (dryRun, noClean *bool, resolveAgent *string) {
	return fs.Bool("dry-run", false, "preview the plan and change nothing"),
		fs.Bool("no-clean", false, "keep worktrees on disk after landing"),
		fs.String("resolve-agent", "", "resolve lane conflicts with a tools-capable agent")
}

// cmdWorktreeLand enqueues one lane (or drains the queue) through the speculative merge train.
func cmdWorktreeLand(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree land", helptext.Page{Usage: "claude-code worktree land [flags] <name>\nclaude-code worktree land --drain [flags]",
		About: "Replay, gate, and land the lane via the merge train,\n" +
			"testing changed and importing packages once before the fast-forward.\n", Hint: worktreeVerifyNote})
	dryRun, noClean, resolveAgent := worktreeLandFlags(fs)
	target := fs.String("target", "", "require this main branch (default: current branch)")
	verify := fs.String("verify", "", "set the lane gate; failure blocks landing")
	noVerify := fs.Bool("no-verify", false, "skip the gate and review check")
	newTests := fs.Bool("allow-new-tests", false, "land a lane that adds test functions or whose edited tests run longer; needs the owner's yes (R41)")
	drain := fs.Bool("drain", false, "land queued lanes via the merge train; omit <name>")
	rest, err := helptext.ParseArgs(fs, args) // flags may follow the lane name, as in worktree commit
	if err != nil {
		return helptext.ExitCode(err)
	}
	if err := landArgsErr(*resolveAgent, rest, *drain); err != "" {
		return helptext.Fail("worktree land: %s", err)
	}
	if *dryRun {
		return laneLandPreview(repo, rest, *target)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return laneLandRun(ctx, repo, newLaneLandOpts(rest, *drain, *target, *verify, *resolveAgent, *noClean, *noVerify, *newTests))
}

// landArgsErr describes a bad --resolve-agent or name count; "" when the arguments are valid.
func landArgsErr(resolveAgent string, rest []string, drain bool) string {
	if resolveAgent != "" && !agentid.IsSelectable(resolveAgent) {
		return fmt.Sprintf("--resolve-agent %q unknown (%s)", resolveAgent, strings.Join(agentid.Selectable(), "|"))
	}
	if drain && len(rest) > 0 || !drain && len(rest) != 1 {
		return "give exactly one name (--drain takes none)"
	}
	return ""
}

func cmdWorktreeCollapse(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree collapse", helptext.Page{Usage: "claude-code worktree collapse [flags] <collector> [<lane>...]",
		About: "Cherry-pick each lane's own commits into <collector> (created from the working branch); with --land, lands the collector via the merge train."})
	dryRun, noClean, resolveAgent := worktreeLandFlags(fs)
	land := fs.Bool("land", false, "land the collector via the merge train after picking")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	rest := fs.Args()
	minArgs := 2
	if *land {
		minArgs = 1
	}
	if len(rest) < minArgs {
		return helptext.Fail("worktree collapse: give a collector and at least one lane (or --land with a collector)")
	}
	if *resolveAgent != "" && !agentid.IsSelectable(*resolveAgent) {
		return helptext.Fail("worktree collapse: --resolve-agent %q unknown (%s)", *resolveAgent, strings.Join(agentid.Selectable(), "|"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(rest) > 1 {
		creq := worktree.CollapseRequest{Collector: rest[0], Lanes: rest[1:], DryRun: *dryRun, Keep: *noClean, Out: os.Stdout}
		if err := worktree.Collapse(ctx, repo, creq); err != nil {
			code := helptext.Fail("worktree collapse: %v", err)
			if errors.Is(err, worktree.ErrCollapseStopped) {
				return 3
			}
			return code
		}
	}
	if *land && !*dryRun {
		return laneLandRun(ctx, repo, newLaneLandOpts([]string{rest[0]}, false, "", "", *resolveAgent, *noClean, false, false))
	}
	return 0
}

// oidSuffix is " (abc12345)", or "" when the OID is empty.
func oidSuffix(oid string) string {
	if oid == "" {
		return ""
	}
	return " (" + worktree.ShortOID(oid) + ")"
}

func cmdWorktreeClean(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree clean", helptext.Page{Usage: "claude-code worktree clean [flags] <name>",
		About: "Remove a merged worktree and its branch; --force discards unmerged work."})
	dryRun := fs.Bool("dry-run", false, "preview the recheck without removing anything")
	force := fs.Bool("force", false, "discard uncommitted and unmerged work")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return helptext.Fail("worktree clean: give exactly one name")
	}
	return laneClean(repo, rest[0], *dryRun, *force, !*dryRun, false)
}

func cmdWorktreeCleanAll(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree clean-all", helptext.Page{Usage: "claude-code worktree clean-all [flags]",
		About: "Remove every eligible worktree; preview only unless --yes is given."})
	dryRun := fs.Bool("dry-run", false, "preview without removing anything")
	yes := fs.Bool("yes", false, "required to actually remove every eligible worktree")
	quick := fs.Bool("quick", false, "only idle merged quick-* lanes (keeps fresh ones)")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	apply := *yes && !*dryRun
	return laneClean(repo, "", *dryRun, false, apply, *quick)
}

func cmdWorktreeWorkspace(repo *worktree.Repo, args []string) int {
	fs := helptext.NewFlagSet("worktree workspace", helptext.Page{Usage: "claude-code worktree workspace [--open]",
		About: "Sync ~/worktrees/<repo>/<repo>.code-workspace with main and active lanes, and print its path."})
	open := fs.Bool("open", false, "open the workspace file in VS Code / Antigravity")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() > 0 {
		return helptext.FailUsage("worktree workspace: unexpected argument %q", fs.Arg(0))
	}
	return laneWorkspace(repo, *open)
}

func names() []string {
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	store, err := lane.OpenStore(cwd)
	if err != nil {
		return nil
	}
	metas, err := store.List(context.Background())
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(metas))
	for _, m := range metas {
		out = append(out, m.Name)
	}
	return out
}

// worktreeSpec is the completion node for the worktree verb tree.
func worktreeSpec() *helptext.Node {
	sub := map[string]*helptext.Node{
		"list":   {Flags: []helptext.Flag{helptext.CompletionFormatFlag(), helptext.BoolFlag("live")}},
		"create": {Flags: []helptext.Flag{helptext.Plain("branch"), helptext.Plain("own")}},
		"commit": {Flags: []helptext.Flag{helptext.Plain("m"), helptext.Plain("type"), helptext.Plain("task"), helptext.Plain("plan"), helptext.BoolFlag("dry-run"), helptext.BoolFlag("list")}},
		"land": {Args: []func() []string{names}, Flags: []helptext.Flag{helptext.BoolFlag("dry-run"), helptext.Plain("target"),
			helptext.BoolFlag("no-clean"), {Name: "resolve-agent", Values: agentid.Selectable}, helptext.BoolFlag("drain"), helptext.Plain("verify"), helptext.BoolFlag("no-verify"), helptext.BoolFlag("allow-new-tests")}},
		"clean":     {Args: []func() []string{names}, Flags: []helptext.Flag{helptext.BoolFlag("dry-run"), helptext.BoolFlag("force")}},
		"clean-all": {Flags: []helptext.Flag{helptext.BoolFlag("dry-run"), helptext.BoolFlag("yes"), helptext.BoolFlag("quick")}},
		"workspace": {Flags: []helptext.Flag{helptext.BoolFlag("open")}},
		"base":      {Flags: []helptext.Flag{helptext.BoolFlag("clear")}},
		"gate":      {Flags: []helptext.Flag{helptext.Plain("dir"), helptext.Plain("scope"), helptext.BoolFlag("lint-check"), helptext.BoolFlag("run"), helptext.CompletionFormatFlag()}},
	}
	maps.Copy(sub, scmSpec().Sub)
	return &helptext.Node{Sub: sub}
}

// callerClaims is the claim lookup `worktree commit` builds: this session is self, any other live one a peer.
func callerClaims() worktree.ClaimSource {
	return worktree.ClaimSource{Alive: proc.Alive, Self: worktree.SessionSlug(os.Getenv(paths.SessionIDEnv)), Owner: inflight.SessionOwner,
		Label: func(pid int) string { return worktree.SessionLabel(worktree.Proc{PID: pid, Comm: "claude"}) }}
}
