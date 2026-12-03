package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/review/bench"
	"github.com/edotau/claude-code/internal/dev/review/diff"
	"github.com/edotau/claude-code/internal/dev/review/source"
	"github.com/edotau/claude-code/internal/platform/severity"
)

// reviewTools are the evaluate-code/simplify detectors, each keeping its former Python CLI.
var reviewTools = map[string]func(args []string, stdin io.Reader, stdout, stderr io.Writer) int{
	"lint":     func(a []string, _ io.Reader, o, e io.Writer) int { return reviewLint(a, o, e) },
	"simplify": func(a []string, _ io.Reader, o, e io.Writer) int { return source.RunSimplify(a, o, e) },
	"diff":     func(a []string, _ io.Reader, o, e io.Writer) int { return diff.RunDiff(a, o, e) },
	"pr":       func(a []string, _ io.Reader, o, e io.Writer) int { return diff.RunPR(a, o, e) },
	"report":   func(a []string, _ io.Reader, o, e io.Writer) int { return diff.RunReport(a, o, e) },
	"gate":     func(a []string, _ io.Reader, o, e io.Writer) int { return diff.RunGate(a, o, e) },
	"scope":    func(a []string, _ io.Reader, o, e io.Writer) int { return diff.RunScope(a, o, e) },
	"bench":    func(a []string, _ io.Reader, o, e io.Writer) int { return bench.RunBench(normalizeBenchArgs(a), o, e) },
	"resolve":  func(a []string, _ io.Reader, o, _ io.Writer) int { return reviewResolve(a, o) },
	"round":    func(a []string, _ io.Reader, o, _ io.Writer) int { return reviewRound(a, o) },
	"loop":     func(a []string, _ io.Reader, _, _ io.Writer) int { return reviewLoop(a) },
}

var reviewLintPage = helptext.Page{
	Usage: "claude-code review lint [--base <rev>] [--format text|json] <pkg>...",
	About: "Run goanalyze on Go packages (golangci-lint, new issues since the base revision, when the repo has its own config).",
}

func reviewLint(args []string, stdout, stderr io.Writer) int {
	fs := helptext.NewFlagSet("review lint", reviewLintPage)
	fs.SetOutput(stderr)
	base := fs.String("base", "main", "report only issues new since this revision")
	format := helptext.FormatFlag(fs)
	pkgs, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pkgs) == 0 {
		fmt.Fprintln(stderr, "review lint: want at least one Go package pattern (./path or ./path/...)")
		return inspect.CheckExitUsage
	}
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "review lint: %v\n", err)
		return inspect.CheckExitUsage
	}
	return inspect.LintPackages(inspect.PackageLintOptions{
		Dir: dir, Base: *base, Format: *format, Pkgs: pkgs, Out: stdout, Err: stderr,
	})
}

// benchLoopCandidates is the bench loop's candidate count when --rounds is unset.
const benchLoopCandidates = 2

var reviewLoopPage = helptext.Page{
	Usage: "claude-code review loop [--mode review|bench] [--concept f] [flags]",
	About: "Default: one review round, findings reported, nothing edited.\n" +
		"--fix: fix and review again, up to --rounds (default 3), stop when clean.\n" +
		"--land, --compete, --phase self and --rounds above 1 turn --fix on.\n" +
		"Exit 0 only when clean.\n" +
		"Other/final default: 2 other-family reviewers in parallel; 3 for 4+ Go packages\n" +
		"or paths under internal/hooks/safety or internal/platform/settings.\n" +
		"--fix on a diff: simplify before round 1's review, then review and fix.\n" +
		"Self: the fixer's family reviews, up to 3 rounds, then main resolves.\n" +
		"Final: merge --base into the lane first, if set; one other-family round,\n" +
		"with no simplify or fix pass. Self and concept loops also skip simplify.\n" +
		"Stops: clean, churn, high-repeat, rounds, handover or final;\n" +
		"fixer or simplify failure also stops the loop.\n" +
		"CRITICAL/HIGH: fix or contest with a file:line cite.\n" +
		"MEDIUM: fix, contest or escalate. LOW is optional unless --level all.\n" +
		"Landing checks MEDIUM+ even if --level sets a higher bar.\n" +
		"--land lands a clean linked worktree after review; skips the main checkout.\n" +
		"Bench mode tries 2 candidates by default; --rounds sets that count.",
}

// reviewScope is the scope flags review loop and <agent> review both take.
type reviewScope struct {
	Uncommitted, Background, DryRun *bool
	Base, Commit, Concept, Lens     *string
	Format                          *string
}

// reviewScopeHelp is each verb's own usage; an empty one keeps the flag unregistered for that verb.
type reviewScopeHelp struct {
	uncommitted, base, commit, concept, lens, background, format, dryRun string
	checkFormat                                                          bool
}

// registerReviewScope registers the scope flags the two review verbs share, each with its own help.
func registerReviewScope(fs *flag.FlagSet, s reviewScope, h reviewScopeHelp) {
	scopeBool(fs, s.Uncommitted, "uncommitted", h.uncommitted)
	scopeString(fs, s.Base, "base", h.base)
	scopeString(fs, s.Commit, "commit", h.commit)
	scopeString(fs, s.Concept, "concept", h.concept)
	scopeString(fs, s.Lens, "lens", h.lens)
	scopeBool(fs, s.Background, "background", h.background)
	registerReviewFormat(fs, s.Format, h)
	scopeBool(fs, s.DryRun, "dry-run", h.dryRun)
}

// registerReviewFormat binds --format: review loop checks text|json, agent review keeps its plan value.
func registerReviewFormat(fs *flag.FlagSet, dst *string, h reviewScopeHelp) {
	if h.format == "" {
		return
	}
	*dst = helptext.Text
	if h.checkFormat {
		fs.Var(helptext.NewFormatValue(dst), "format", h.format+` (default "text")`)
		return
	}
	fs.StringVar(dst, "format", helptext.Text, h.format)
}

func scopeBool(fs *flag.FlagSet, dst *bool, name, usage string) {
	if usage != "" {
		fs.BoolVar(dst, name, false, usage)
	}
}

func scopeString(fs *flag.FlagSet, dst *string, name, usage string) {
	if usage != "" {
		fs.StringVar(dst, name, "", usage)
	}
}

func reviewScopeOf(o *ask.ReviewLoopOptions) reviewScope {
	return reviewScope{Uncommitted: &o.Uncommitted, Base: &o.Base, Commit: &o.Commit, Concept: &o.Concept,
		Lens: &o.Lens, Background: &o.Background, Format: &o.Format, DryRun: &o.DryRun}
}

func loopScopeHelp() reviewScopeHelp {
	return reviewScopeHelp{uncommitted: "review: scope the working tree (default)", base: "review: scope the branch since this ref",
		commit: "review: scope this one commit", concept: "review this concept file through lenses (reviewer: pi)",
		lens: "concept: lens ids, comma list, or all (default all)", background: "detach: log a job, print its id, exit",
		format: "output format: text|json", dryRun: "print the plan; no model call", checkFormat: true}
}

// reviewLoop is `review loop`: parses flags, ask.ReviewLoop runs the rounds or the bench fix loop.
func reviewLoop(args []string) int {
	fs := helptext.NewFlagSet("review loop", reviewLoopPage)
	o := ask.ReviewLoopOptions{Args: args}
	fs.StringVar(&o.Mode, "mode", "review", "review|bench")
	fs.IntVar(&o.Rounds, "rounds", ask.DefaultReviewLoopRounds, "review: 1-3 (default 3 with --fix); bench: count")
	fs.StringVar(&o.Phase, "phase", "other", "other|self|final (default other); see above")
	fs.StringVar(&o.Agent, "agent", "", "reviewer override, comma list")
	fs.IntVar(&o.Reviewers, "reviewers", 0, "reviewers per round, 1-5 (default 2-3 by diff; >=4 shards large diffs)")
	fs.StringVar(&o.Fixer, "fixer", "", "fix leaf agent (default claude)")
	fs.BoolVar(&o.Land, "land", false, "land a clean reviewed linked worktree")
	fs.IntVar(&o.Compete, "compete", 0, "fix pass: two fixers compete from round N (0 off)")
	fs.StringVar(&o.ResolveAgent, "resolve-agent", "", "land: conflict resolver (default fixer)")
	registerReviewScope(fs, reviewScopeOf(&o), loopScopeHelp())
	fs.BoolVar(&o.Simplify, "simplify", true, "other diff: before round 1 (default true)")
	fs.Func("path", "bench: file or dir passed to review bench, repeatable", func(s string) error {
		o.Paths = append(o.Paths, s)
		return nil
	})
	fs.StringVar(&o.Pkg, "pkg", "", "bench: only this package dir's candidates")
	fs.BoolVar(&o.Fix, "fix", false, "fix findings and review again (default: report)")
	fs.Func("level", "least severe level: CRITICAL|HIGH+|MEDIUM+|all (default: report all, fix MEDIUM+)", func(s string) (err error) {
		o.Level, err = severity.ParseBar(s)
		return err
	})
	fs.StringVar(&o.Job, "job", "", "internal: the job record a detached loop closes")
	fs.StringVar(&o.Reserved, "reserved", "", "internal: bench commit with a reserved slot")
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pos) != 0 {
		return helptext.FailUsage("review loop: takes flags only, got %q", pos[0])
	}
	roundsSet := false
	fixSet := false
	fs.Visit(func(f *flag.Flag) {
		roundsSet = roundsSet || f.Name == "rounds"
		fixSet = fixSet || f.Name == "fix"
	})
	if o.Mode == "bench" {
		if !roundsSet {
			o.Rounds = benchLoopCandidates
		}
		return ask.ReviewLoop(o)
	}
	return ask.ReviewLoop(loopDefaults(o, roundsSet, fixSet))
}

// loopDefaults settles fixing for a review loop: an unset --fix turns on when another flag needs a fix pass; an
// explicit --fix wins; phase final never fixes.
func loopDefaults(o ask.ReviewLoopOptions, roundsSet, fixSet bool) ask.ReviewLoopOptions {
	needsFix := o.Land || o.Compete > 0 || o.Phase == "self" || roundsSet && o.Rounds > 1
	o.Fix = o.Phase != "final" && (o.Fix || !fixSet && needsFix)
	if !o.Fix && !roundsSet {
		o.Rounds = 1 // a report is one round: without a fix pass a second would read the same diff
	}
	return o
}

var reviewResolvePage = helptext.Page{
	Usage: "claude-code review resolve <ledger> <finding> <how> [flags]",
	About: "Record fix, contest, escalate or techdebt; exit 1 on a bad id, cite or ledger.\n" +
		"CRITICAL/HIGH: fix or contest with a file:line cite.\n" +
		"MEDIUM: fix, contest or escalate. LOW cleanup is optional.\n" +
		"MEDIUM/LOW may also use techdebt, filed to memory/techdebt.",
}

// reviewResolve is `review resolve <ledger> <finding> fix|contest|escalate|techdebt [--cite p:l] [--span p:a-b]`.
func reviewResolve(args []string, stdout io.Writer) int {
	fs := helptext.NewFlagSet("review resolve", reviewResolvePage)
	cite := fs.String("cite", "", "contest: path:line showing the finding is wrong")
	span := fs.String("span", "", "fix: path:start-end lines the fix changed")
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pos) != 3 {
		return helptext.FailUsage("review resolve: want <ledger> <finding> fix|contest|escalate|techdebt")
	}
	if err := ask.ResolveFinding(pos[0], pos[1], pos[2], *cite, *span); err != nil {
		return helptext.Fail("%v", err)
	}
	if _, err := fmt.Fprintf(stdout, "%s %s\n", pos[1], pos[2]); err != nil {
		return helptext.Fail("review resolve: %v", err)
	}
	return 0
}

var reviewRoundPage = helptext.Page{
	Usage: "claude-code review round <ledger> [--format text|json|md]",
	About: "Rounds, open and settled counts, not-run reviewers and the stop reason.",
}

// reviewRound is `review round <ledger>`: the ledger's status, or the whole ledger as JSON.
func reviewRound(args []string, stdout io.Writer) int {
	fs := helptext.NewFlagSet("review round", reviewRoundPage)
	format := fs.String("format", helptext.Text, "output format: text|json|md (md writes the report file and prints its path)")
	pos, err := helptext.ParseArgs(fs, args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pos) != 1 {
		return helptext.FailUsage("review round: want one <ledger> id")
	}
	if err := ask.ReviewRoundStatus(pos[0], *format, stdout); err != nil {
		return helptext.Fail("%v", err)
	}
	return 0
}

func normalizeBenchArgs(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for i, arg := range args {
		out = append(out, arg)
		if (arg == "--audit" || arg == "-audit") && (i+1 >= len(args) || strings.HasPrefix(args[i+1], "-")) {
			out = append(out, "status")
		}
	}
	return out
}

var reviewPage = helptext.Page{
	Usage: "claude-code review <tool> [args...]",
	About: "Review detectors and the review-round ledger; each tool has its own flags.",
	Commands: [][2]string{
		{"lint", "goanalyze on packages; golangci-lint if the repo has its config"},
		{"simplify", "complexity + quality pass (--complexity, --comments)"},
		{"diff", "diff lines that don't trace to the task"},
		{"pr", "a branch's changes by category, risk and review order"},
		{"report", "pr + quality findings as one review report"},
		{"gate", "advisory pre-commit summary of the staged change"},
		{"scope", "files a change or path set touches, sized in bytes"},
		{"bench", "run changed packages' benchmarks, compare with the baseline"},
		{"resolve", "record fix, cited contest, escalate or techdebt; see -h"},
		{"round", "a review ledger's rounds and stop reason"},
		{"loop", "review → fix → review rounds, or the bench fix loop"},
	},
	Hint: "claude-code review <tool> -h lists that tool's flags.",
}

// cmdReview dispatches `review <tool>`.
func cmdReview(args []string) int {
	if len(args) > 0 && args[0] == "--concept" && helptext.WantsHelp(args[1:]) {
		ask.ReviewConceptHelp(os.Stdout)
		return 0
	}
	if len(args) == 0 || isHelpVerb(args[0]) {
		reviewPage.Fprint(os.Stdout)
		return 0
	}
	run := reviewTools[args[0]]
	if run == nil {
		return unknownSub("review", args[0], reviewPage)
	}
	return run(args[1:], os.Stdin, os.Stdout, os.Stderr)
}

// reviewToolNames lists the review detectors, derived from reviewTools so a new one is completable for free.
func reviewToolNames() []string {
	out := make([]string, 0, len(reviewTools))
	for n := range reviewTools {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// reviewSpec is the completion node for `review`: the detectors offer no flags, the ledger actions theirs.
func reviewSpec() *helptext.Node {
	sub := map[string]*helptext.Node{}
	for _, n := range reviewToolNames() {
		sub[n] = &helptext.Node{}
	}
	sub["lint"].Flags = []helptext.Flag{helptext.Plain("base"), helptext.CompletionFormatFlag()}
	sub["resolve"].Flags = []helptext.Flag{helptext.Plain("cite"), helptext.Plain("span")}
	sub["round"].Flags = []helptext.Flag{helptext.ValuedFlag("format", func() []string { return []string{helptext.Text, helptext.JSON, "md"} })}
	sub["loop"].Flags = []helptext.Flag{
		helptext.ValuedFlag("mode", func() []string { return []string{"review", "bench"} }),
		helptext.ValuedFlag("phase", func() []string { return []string{"other", "self", "final"} }),
		helptext.Plain("reviewers"), helptext.BoolFlag("fix"),
		helptext.ValuedFlag("level", func() []string { return []string{"CRITICAL", "HIGH+", "MEDIUM+", "all"} }),
		helptext.Plain("rounds"), helptext.Plain("agent"), helptext.Plain("fixer"), helptext.BoolFlag("land"), helptext.Plain("compete"),
		helptext.Plain("resolve-agent"), helptext.BoolFlag("uncommitted"),
		helptext.Plain("base"), helptext.Plain("commit"), helptext.Plain("path"), helptext.Plain("pkg"),
		helptext.Plain("concept"), helptext.Plain("lens"), helptext.BoolFlag("simplify"),
		helptext.BoolFlag("background"), helptext.BoolFlag("dry-run"), helptext.CompletionFormatFlag(),
	}
	return &helptext.Node{Sub: sub}
}
