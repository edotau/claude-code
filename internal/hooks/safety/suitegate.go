// Whole-suite test run — safety-scan's fifth rule: the suite runs once, on n=0, by the main session.

package safety

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const suiteWhy = "the suite runs once, on the local working branch, by the main session"

// suiteMaxCmd bounds the raw text and suiteMaxParts its heredoc-free view; the shared cleaners are quadratic beyond.
const (
	suiteMaxCmd   = 64 << 10
	suiteMaxParts = 200
	suiteMaxNest  = 4
)

// suiteWords are the cheap pre-check: a command holding none of them names no test runner the table knows.
var suiteWords = []string{"test", "jest", "tox", "nox", "mocha", "audit", "verify", "-run", "build", "vet", "diff", "recursive"}

// suiteRule is one runner: whether its arguments are a whole-suite run, and the narrowed form to suggest.
type suiteRule struct {
	suite func(args []string) bool
	form  string
}

const (
	goForm      = "go test -run '^TestName$' ./internal/<pkg>"
	goBuildForm = "go build ./internal/<pkg> && go vet ./internal/<pkg>"
	diffForm    = "claude-code agents diff --check --gates lint,complexity --path <files>"
	pyForm      = "pytest path/test_x.py::test_name"
	jsForm      = "npx vitest run src/x.test.ts -t name"
	mvnForm     = "mvn test -Dtest=ClassTest#method"
	gradForm    = "gradle test --tests 'ClassTest.method'"
)

// suiteRules is the one typed table, keyed by command basename.
var suiteRules = map[string]suiteRule{
	"go": {goSuite, goForm}, "make": {makeSuite, goForm + " (one package, by test name)"},
	"pytest": {pytestSuite, pyForm}, "py.test": {pytestSuite, pyForm}, "tox": {toxSuite, "tox -- " + pyForm},
	"python": {pythonSuite, pyForm}, "python3": {pythonSuite, pyForm},
	"npm": {scriptSuite, jsForm}, "pnpm": {scriptSuite, jsForm}, "yarn": {scriptSuite, jsForm}, "bun": {scriptSuite, jsForm},
	"npx": {npxSuite, jsForm}, "bunx": {npxSuite, jsForm}, "vitest": {jsSuite, jsForm}, "jest": {jsSuite, jsForm},
	"cargo": {cargoSuite, "cargo test <test_name>"}, "mvn": {mvnSuite, mvnForm}, "mvnw": {mvnSuite, mvnForm},
	"gradle": {gradleSuite, gradForm}, "gradlew": {gradleSuite, gradForm},
}

// suiteVerdict blocks an agent's whole-suite run and notes the main session's in a linked worktree; doubt allows.
func suiteVerdict(in *core.Input) (res core.Result) {
	defer func() {
		if recover() != nil {
			res = core.Result{}
		}
	}()
	cmd := in.ToolCommand()
	if in.ToolName != "" && !strings.EqualFold(in.CanonicalTool(), "Bash") || !suiteCandidate(cmd) {
		return core.Result{}
	}
	view, ok := suiteView(dropMessageHeredocs(dropPatchBodies(cmd)))
	if !ok {
		return core.Result{}
	}
	agent := !isMainSession(in)
	if agent && lintsTree(cmd) {
		return core.Result{Decision: core.Block, Floor: true, Rule: "leaf tree lint", Reason: "a dispatched agent lints " +
			"the files it names, never a tree.\nRun instead: " + lintVerb + " <files you changed>"}
	}
	if res, ok := leafTestVerdict(in, cmd, view, agent); ok {
		return res
	}
	form, kind := suiteText(view, in.CWD, agent, false, suiteMaxNest)
	if form == "" {
		return core.Result{}
	}
	return suiteDenyOrRewrite(in, cmd, form, kind, agent)
}

// suiteDenyOrRewrite is an agent's deny or gates rewrite; the main session is never denied, only noted.
func suiteDenyOrRewrite(in *core.Input, cmd, form, kind string, agent bool) core.Result {
	if !agent {
		return core.Result{Context: "whole-suite " + kind + " run from a linked worktree ran as typed: " + suiteWhy +
			". Narrowed form: " + form}
	}
	if form == diffForm && agent {
		if res, ok := suiteRewrite(in, cmd); ok {
			return res
		}
	}
	return suiteDeny(form, kind, agent)
}

// suiteDeny is the block naming the refused kind and the allowed form (lintVerb for an agent's test); Scan logs it.
func suiteDeny(form, kind string, agent bool) core.Result {
	next := "Run only the tests of the files you touch, by name: "
	if agent {
		next = "Leaves run no test; check only the files you changed: "
		if kind == "test" && form != diffForm {
			form = lintVerb + " <files you changed>"
		}
	}
	return core.Result{Decision: core.Block, Floor: true, Rule: "whole-suite test",
		Reason: "whole-suite " + kind + " run denied: " + suiteWhy + ".\n" + next + form}
}

// suiteJudged is in carrying the command a suite rewrite will run (in itself without one); nil when it cannot be built.
func suiteJudged(in *core.Input, suite core.Result) *core.Input {
	next, ok := suite.UpdatedInput["command"].(string)
	if !ok {
		return in
	}
	return rtkWithCommand(in, next)
}

// gatesArg is what an agent's `agents diff --check` without --gates is rewritten to carry (the diffForm gates).
const gatesArg = " --gates lint,complexity"

// suiteRewrite adds gatesArg to a Claude agent's gate-less diff check; ok=false keeps the deny.
func suiteRewrite(in *core.Input, cmd string) (core.Result, bool) {
	if in.Agent() != core.AgentClaude {
		return core.Result{}, false
	}
	next, ok := gatesAppended(cmd)
	if !ok {
		return core.Result{}, false
	}
	view, ok := suiteView(next)
	if !ok {
		return core.Result{}, false
	}
	if form, _ := suiteText(view, in.CWD, true, false, suiteMaxNest); form != "" {
		return core.Result{}, false // another segment still denies, or the edit did not clear this one
	}
	if rtkWithCommand(in, next) == nil {
		return core.Result{}, false
	}
	updated := rtkAgentInput(in, next)
	if updated == nil {
		return core.Result{}, false
	}
	return core.Result{UpdatedInput: updated, Verdict: core.VerdictRewrite}, true
}

// gatesAppended is cmd with gatesArg on each top-level gate-less diff check; comments and heredocs decline.
func gatesAppended(cmd string) (string, bool) {
	if strings.ContainsAny(cmd, "#\n`") || strings.Contains(cmd, "<<") || strings.Contains(cmd, "$(") {
		return "", false
	}
	segs, seps := shell.SegmentsSep(cmd)
	var out, plain strings.Builder
	changed := false
	for i, seg := range segs {
		plain.WriteString(seg)
		plain.WriteString(seps[i])
		if diffNeedsGates(shell.HarnessArgs(shell.Tokens(seg))) {
			// the flag goes ahead of a subshell's closing `)`; an escaped `\)` is a word, so it declines
			end := len(strings.TrimRight(seg, " \t)"))
			if end == 0 || seg[end-1] == '\\' {
				return "", false
			}
			seg, changed = seg[:end]+gatesArg+seg[end:], true
		}
		out.WriteString(seg)
		out.WriteString(seps[i])
	}
	return out.String(), changed && plain.String() == cmd
}

// diffNeedsGates is `agents diff --check` with no gates flag at all, no `--`, and a last word that is no flag's value.
func diffNeedsGates(args []string) bool {
	rest, ok := harnessRest(args)
	if !ok || args[0]+" "+args[1] != "agents diff" || len(rest) != len(args)-2 || !boolFlag(rest, "check") {
		return false
	}
	if boolFlag(rest, "all") && strings.Trim(flagValue(rest, "path"), " ,") == "" {
		return false
	}
	return !slices.ContainsFunc(rest, func(a string) bool { return strings.HasPrefix(strings.TrimLeft(a, "-"), "gates") }) &&
		endsInValue(rest[len(rest)-1])
}

// endsInValue is a last word that is no flag, or a flag that takes none (`--x=v`, `agents diff`'s bool flags).
func endsInValue(last string) bool {
	name, _, set := strings.Cut(strings.TrimLeft(last, "-"), "=")
	return !strings.HasPrefix(last, "-") || set || name == "check" || name == "all" || name == "batch"
}

// lintsTree reports an `agents lint` call asking for a whole tree, the back door to a tree-wide vet.
func lintsTree(cmd string) bool {
	if !strings.Contains(cmd, "recursive") {
		return false
	}
	segs := strings.FieldsFunc(cmd, func(r rune) bool { return r == '&' || r == ';' || r == '|' || r == '\n' })
	return slices.ContainsFunc(segs, func(seg string) bool {
		w := shell.DropRtk(strings.Fields(seg))
		if len(w) < 4 || filepath.Base(w[0]) != "claude-code" || w[1] != "agents" || w[2] != "lint" {
			return false // only a segment that runs the verb counts; the words inside echo or grep text do not
		}
		return slices.ContainsFunc(w[3:], func(a string) bool {
			a = strings.TrimLeft(a, "-")
			return a == "recursive" || strings.HasPrefix(a, "recursive=")
		})
	})
}

// lintVerb is what an agent's test-runner segment becomes: it compiles, type-checks and lints, and runs no test.
const lintVerb = "claude-code agents lint"

// leafRunners are the argument rules of the runners a leaf may not execute; every key is in inspect.TestRunnerNames.
var leafRunners = map[string]func(args []string) bool{
	"go": goTestRuns, "pytest": notHelp, "py.test": notHelp, "tox": notHelp, "nox": notHelp, "jest": notHelp, "vitest": notHelp,
	"mocha": notHelp, "cargo": cargoRuns, "npm": scriptRuns, "pnpm": scriptRuns, "yarn": scriptRuns, "bun": scriptRuns,
	"npx": npxRuns, "bunx": npxRuns,
}

// uvValueFlags take the next word as their value in `uv run`, so that word is no command.
var uvValueFlags = []string{"--with", "--with-requirements", "--python", "-p", "--project", "--directory", "--extra",
	"--group", "--env-file", "--package", "--index"}

// goTestValueFlags are the go test flags beyond goValueFlags whose next word is their value.
var goTestValueFlags = []string{"-run", "-bench", "-list", "-fuzz", "-fuzztime", "-fuzzminimizetime", "-fuzzcachedir"}

// leafTestVerdict rewrites an agent's test runs to lintVerb, or refuses them; ok=false when cmd runs no known runner.
func leafTestVerdict(in *core.Input, cmd, view string, agent bool) (core.Result, bool) {
	if !agent || !runnerIn(view, suiteMaxNest) {
		return core.Result{}, false
	}
	next, dirs, ok := runnersRewritten(cmd, suiteMaxNest)
	if !ok {
		return leafTestDeny(lintVerb + " <files you changed>"), true
	}
	if gated, ok := gatesAppended(next); ok {
		next = gated
	}
	after, ok := suiteView(next)
	if !ok || runnerIn(after, suiteMaxNest) {
		return leafTestDeny(lintVerb + " <files you changed>"), true
	}
	if form, kind := suiteText(after, in.CWD, true, false, suiteMaxNest); form != "" {
		return suiteDeny(form, kind, true), true // another segment is still a denied build, vet or gate run
	}
	return leafTestRewrite(in, cmd, next, dirs), true
}

// leafTestRewrite runs next in cmd's place with a note; an agent that cannot carry the rewrite is told to run next.
func leafTestRewrite(in *core.Input, cmd, next string, dirs []string) core.Result {
	// only Claude carries a safety-scan updatedInput; rtk-rewrite stands down for a command this gate rewrites
	if in.Agent() != core.AgentClaude || rtkWithCommand(in, next) == nil {
		return leafTestDeny(next)
	}
	updated := rtkAgentInput(in, next)
	if updated == nil {
		return leafTestDeny(next)
	}
	note := "leaves run no test: ran " + checkLine(dirs) + " instead; the main session tests"
	return core.Result{UpdatedInput: updated, Context: note, Verdict: core.VerdictRewrite}
}

// leafTestDeny is the block naming the command to run instead of the test run.
func leafTestDeny(run string) core.Result {
	return core.Result{Decision: core.Block, Floor: true, Rule: "leaf test run", Reason: "leaves run no test: " +
		"a dispatched agent compiles, type-checks and lints; the main session tests.\nRun instead: " + run}
}

// checkLine is lintVerb over dirs, each once and shell-quoted.
func checkLine(dirs []string) string {
	var b strings.Builder
	b.WriteString(lintVerb)
	for i, d := range dirs {
		if !slices.Contains(dirs[:i], d) {
			b.WriteString(" " + textutil.QuoteSH(d))
		}
	}
	return b.String()
}

// runnerIn reports a test-runner command start in view's segments or in a `bash -c` string, nest levels deep.
func runnerIn(view string, nest int) bool {
	for _, seg := range shell.Segments(view) {
		words, _ := shell.Redirects(seg)
		for _, start := range shell.CommandStarts(words) {
			if _, _, ok := leafStart(start); ok {
				return true
			}
			if inner, ok := shell.NestedCommand(start); ok && nest > 0 {
				if v, ok := suiteView(inner); ok && runnerIn(v, nest-1) {
					return true
				}
			}
		}
	}
	return false
}

// runnersRewritten is cmd with each test-runner segment replaced by lintVerb and the dirs named; ok=false: cannot.
func runnersRewritten(cmd string, nest int) (string, []string, bool) {
	if strings.Contains(cmd, "<<") { // a heredoc body is text: a rewrite would change the file it writes
		return "", nil, false
	}
	segs, seps := shell.SegmentsSep(cmd)
	var out, plain strings.Builder
	var dirs []string
	for i, seg := range segs {
		plain.WriteString(seg + seps[i])
		next, segDirs, ok := segRewritten(seg, nest)
		if !ok {
			return "", nil, false
		}
		out.WriteString(next + seps[i])
		dirs = append(dirs, segDirs...)
	}
	return out.String(), dirs, plain.String() == cmd
}

// segRewritten is seg with its runner replaced (seg itself when it runs none); a subshell, loop or xargs declines.
func segRewritten(seg string, nest int) (string, []string, bool) {
	if !runnerIn(seg, nest) {
		return seg, nil, true
	}
	if strings.ContainsAny(seg, "#`") || strings.Contains(seg, "$(") {
		return "", nil, false // a comment or substitution beside the runner: only a segment that runs none keeps its text
	}
	body := strings.TrimLeft(seg, " \t")
	lead := seg[:len(seg)-len(body)]
	body = strings.TrimRight(body, " \t")
	trail := seg[len(lead)+len(body):]
	if strings.ContainsAny(body[:1], "({") || strings.ContainsAny(body[len(body)-1:], ")}") {
		return "", nil, false
	}
	words, _ := shell.Redirects(body)
	redir, ok := keptRedirect(shell.Tokens(body), words)
	if !ok {
		return "", nil, false
	}
	text, dirs, ok := startRewritten(words, nest)
	return lead + text + redir + trail, dirs, ok
}

// keptRedirect is the one redirection a rewrite keeps, a trailing 2>&1; ok=false for any other.
func keptRedirect(toks, words []string) (string, bool) {
	switch {
	case slices.Equal(toks, words):
		return "", true
	case len(toks) == len(words)+1 && toks[len(words)] == "2>&1" && slices.Equal(toks[:len(words)], words):
		return " 2>&1", true
	}
	return "", false
}

// startRewritten is the lintVerb line for a runner segment's words, or `sh -c '<rewritten>'` for a shell string.
func startRewritten(words []string, nest int) (string, []string, bool) {
	if name, args, ok := leafStart(words); ok {
		dirs, ok := runnerDirs(name, args)
		return checkLine(dirs), dirs, ok
	}
	direct := shell.DropRtk(envDropped(words))
	if nest == 0 || len(direct) != 3 || direct[1] != "-c" {
		return "", nil, false
	}
	inner, ok := shell.NestedCommand(direct)
	if !ok {
		return "", nil, false
	}
	next, dirs, ok := runnersRewritten(inner, nest-1)
	return textutil.QuoteSH(direct[0]) + " -c " + textutil.QuoteSH(next), dirs, ok
}

// envDropped is start past its NAME=value prefixes.
func envDropped(start []string) []string {
	for len(start) > 0 && isEnvAssign(start[0]) {
		start = start[1:]
	}
	return start
}

// leafStart is start's test runner and its arguments, past NAME=value, rtk, `uv run` and `python -m pytest`.
func leafStart(start []string) (string, []string, bool) {
	start = envDropped(shell.DropRtk(envDropped(start)))
	if len(start) == 0 {
		return "", nil, false
	}
	name, args := filepath.Base(start[0]), start[1:]
	switch {
	case name == "uv" && len(args) > 0 && args[0] == "run":
		return leafStart(uvCommand(args[1:]))
	case name == "python" || name == "python3":
		rest, ok := pytestArgs(args)
		return "pytest", rest, ok && notHelp(rest)
	}
	run, ok := leafRunners[name]
	return name, args, ok && run(args)
}

// uvCommand is the command `uv run` runs: the words past its options and their values.
func uvCommand(args []string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if skipValue(args[0], uvValueFlags) && len(args) > 1 {
			args = args[1:]
		}
		if args = args[1:]; len(args) > 0 && args[0] == "--" {
			return args[1:]
		}
	}
	return args
}

// helpAsked reports a help or version flag: the run prints and executes no test.
func helpAsked(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return slices.Contains([]string{"-h", "-help", "--help", "--version"}, a)
	})
}

func notHelp(args []string) bool { return !helpAsked(args) }

// goTestRuns is `go test` in any form but a help request (`go help test` is another verb).
func goTestRuns(args []string) bool {
	return len(args) > 0 && args[0] == "test" && notHelp(args[1:]) && !goListOnly(args[1:])
}

// goListOnly is a `go test -list` run: it prints test names and runs no test body.
func goListOnly(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(strings.Replace(a, "--", "-", 1), "=")
		return name == "-list" || name == "-test.list"
	})
}

// cargoRuns is `cargo [+toolchain] test|nextest`.
func cargoRuns(args []string) bool {
	if len(args) > 0 && strings.HasPrefix(args[0], "+") {
		args = args[1:]
	}
	return len(args) > 0 && (args[0] == "test" || args[0] == "nextest") && notHelp(args[1:])
}

// scriptRuns is `npm|pnpm|yarn|bun [run] test|test:*|vitest|jest|mocha`, or an exec of one.
func scriptRuns(args []string) bool {
	if args = jsScriptArgs(args); len(args) == 0 {
		return false
	}
	if args[0] == "exec" || args[0] == "dlx" || args[0] == "x" {
		return npxRuns(args[1:])
	}
	s := args[0]
	return (slices.Contains(jsScripts, s) || s == "mocha" || s == "t" || strings.HasPrefix(s, "test:")) && notHelp(args[1:])
}

// npxRuns is `npx [-y] jest|vitest|mocha`.
func npxRuns(args []string) bool {
	for len(args) > 0 && (args[0] == "-y" || args[0] == "--yes" || args[0] == "--no-install") {
		args = args[1:]
	}
	return len(args) > 0 && (args[0] == "vitest" || args[0] == "jest" || args[0] == "mocha") && notHelp(args[1:])
}

// runnerDirs are the paths lintVerb gets from a runner's own arguments; none means its default, the changed files.
func runnerDirs(name string, args []string) ([]string, bool) {
	switch name {
	case "go":
		return goTestDirs(args[1:])
	case "pytest", "py.test":
		return pytestFiles(args)
	}
	return nil, true
}

// goTestDirs are the package dirs of a go test run; -C, an import path or a dynamic word declines.
func goTestDirs(args []string) ([]string, bool) {
	var dirs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-args" || a == "--args" || a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			dir, ok := goPkgDir(a)
			if !ok {
				return nil, false
			}
			dirs = append(dirs, dir...)
			continue
		}
		skip, ok := goFlagWords(a)
		if !ok {
			return nil, false
		}
		i += skip
	}
	return dirs, true
}

// goFlagWords is how many words after go test flag a are its value; -C declines, as it moves every package dir.
func goFlagWords(a string) (int, bool) {
	name, _, attached := strings.Cut(strings.Replace(a, "--", "-", 1), "=")
	if name == "-C" {
		return 0, false
	}
	if !attached && (slices.Contains(goValueFlags, name) || slices.Contains(goTestValueFlags, name)) {
		return 1, true
	}
	return 0, true
}

// goPkgDir is a relative package pattern's dir (`./internal/x/...` is internal/x); a whole tree names none.
func goPkgDir(a string) ([]string, bool) {
	switch {
	case strings.ContainsAny(a, "$`*?[{~"):
		return nil, false
	case a == "./..." || a == "..." || a == "all":
		return nil, true
	case !strings.HasPrefix(a, ".") && !strings.HasPrefix(a, "/") && !strings.HasSuffix(a, ".go"):
		return nil, false // an import path: its dir is not known without go list
	}
	return []string{path.Clean(strings.TrimSuffix(a, "/..."))}, true
}

// pytestFiles are the files and dirs a pytest run names, a `file::test` node id as its file.
func pytestFiles(args []string) ([]string, bool) {
	var files []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case skipValue(a, pyValueFlags) || skipValue(a, []string{"-k", "-m", "--deselect"}):
			i++
		case strings.HasPrefix(a, "-"):
		case strings.ContainsAny(a, "$`*?~"):
			return nil, false
		default:
			file, _, _ := strings.Cut(a, "::")
			files = append(files, path.Clean(file))
		}
	}
	return files, true
}

// suiteCandidate is the early exit: small enough to judge and naming a test-runner word.
func suiteCandidate(cmd string) bool {
	return len(cmd) <= suiteMaxCmd && slices.ContainsFunc(suiteWords, func(w string) bool { return strings.Contains(cmd, w) })
}

// suiteView drops heredoc bodies, comments and data words (echo, grep, commit text); ok=false when unsure.
func suiteView(cmd string) (string, bool) {
	cmd, ok := dropHeredocs(cmd)
	if !ok || strings.Count(cmd, "\n")+strings.Count(cmd, "|")+strings.Count(cmd, ";")+
		strings.Count(cmd, "&") > suiteMaxParts {
		return "", false
	}
	return intentView(shell.DropComments(cmd), false), true
}

// dropHeredocs drops every heredoc body and its closing line; ok=false when one cannot be read.
func dropHeredocs(cmd string) (string, bool) {
	if !strings.Contains(cmd, "<<") {
		return cmd, true
	}
	lines := strings.Split(cmd, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		out = append(out, lines[i])
		if !strings.Contains(lines[i], "<<") || strings.Contains(lines[i], "<<<") {
			continue
		}
		ms := core.HeredocOp().FindAllStringSubmatch(lines[i], -1)
		if len(ms) > 1 {
			return cmd, false
		}
		if len(ms) == 1 {
			end := core.HeredocEnd(lines, i+1, ms[0][2]+ms[0][3]+ms[0][4], ms[0][1] == "-")
			if end < 0 {
				return cmd, false
			}
			i = end
		}
	}
	return strings.Join(out, "\n"), true
}

// suiteText is the allowed form and refused kind of the first denied suite run ("" when none); nest bounds bash -c.
func suiteText(cmd, cwd string, agent, lost bool, nest int) (form, kind string) {
	shell.EachSegmentDir(cmd, cwd, func(seg string, _ []string, dir string, segLost bool) {
		words, _ := shell.Redirects(seg)
		_, dir = shell.Unwrap(shell.DropRtk(words), dir) // env -C and sudo -D move the command
		lost := lost || segLost
		judged := ""
		for _, start := range shell.CommandStarts(words) {
			if form != "" {
				return
			}
			if f, k, at := suiteStart(start, dir, agent); f != "" && (agent || !lost && linkedWorktree(at)) {
				form, kind = f, k
			} else if inner, ok := shell.NestedCommand(start); ok && nest > 0 && inner != judged {
				judged = inner // a wrapped start and its unwrapped twin name one inner command
				if view, ok := suiteView(inner); ok {
					form, kind = suiteText(view, dir, agent, lost, nest-1)
				}
			}
		}
	})
	return form, kind
}

// linkedWorktree reports dir inside a linked git worktree: its .git file points at a gitdir holding commondir.
func linkedWorktree(dir string) bool {
	if dir == "" {
		return false
	}
	top, _ := paths.CheckoutOf(paths.Real(dir))
	if top == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(top, ".git"))
	ptr, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if err != nil || !ok {
		return false
	}
	if ptr = strings.TrimSpace(ptr); !filepath.IsAbs(ptr) {
		ptr = filepath.Join(top, ptr)
	}
	_, err = os.Stat(filepath.Join(ptr, "commondir"))
	return err == nil
}

// suiteStart is the allowed form and refused kind when start is a suite run, past NAME=value prefixes, and its dir.
func suiteStart(start []string, dir string, agent bool) (form, kind, at string) {
	start = envDropped(start)
	if len(start) == 0 {
		return "", "", dir
	}
	if f, gateDir := harnessSuite(shell.HarnessArgs(start), agent); f != "" {
		return f, "test", movedDir(dir, gateDir)
	}
	return runnerSuite(filepath.Base(start[0]), start[1:], dir, agent)
}

func runnerSuite(name string, args []string, dir string, agent bool) (form, kind, at string) {
	if agent && name == "go" && goAgentBuildVet(args) {
		return goBuildForm, args[0], dir // goAgentBuildVet matched args[0] as build or vet
	}
	if !agent && name == "go" && goScopedTrees(args) {
		return "", "", dir // the main session may run the tests of named subtrees; only a root-wide tree is a suite
	}
	rule, ok := suiteRules[name]
	if !ok || !rule.suite(args) {
		return "", "", dir
	}
	if name == "make" {
		dir = makeDir(args, dir)
	}
	return rule.form, "test", dir
}

func isEnvAssign(t string) bool {
	i := strings.IndexByte(t, '=')
	return i > 0 && !strings.ContainsAny(t[:i], "-/.")
}

// movedDir is dir after a chdir to to: to itself when absolute, joined when relative, "" (unknown) when dynamic.
func movedDir(dir, to string) string {
	switch {
	case to == "":
		return dir
	case strings.ContainsAny(to, "$`~"):
		return ""
	case filepath.IsAbs(to):
		return to
	case dir == "":
		return ""
	}
	return filepath.Join(dir, to)
}

// makeDir applies each `make -C dir` / `--directory dir` in order, as make does.
func makeDir(args []string, dir string) string {
	for i := 0; i < len(args); i++ {
		a, to := args[i], ""
		switch {
		case (a == "-C" || a == "--directory") && i+1 < len(args):
			to, i = args[i+1], i+1
		case strings.HasPrefix(a, "--directory="):
			to = a[len("--directory="):]
		case strings.HasPrefix(a, "-C"):
			to = a[2:]
		}
		dir = movedDir(dir, to)
	}
	return dir
}

// harnessSuite checks worktree gate/land and agents diff --check whole-suite forms, returning form and --dir.
func harnessSuite(args []string, agent bool) (string, string) {
	rest, ok := harnessRest(args)
	if !ok {
		return "", ""
	}
	const wtForm = "claude-code worktree gate --run --scope <dirs you changed>, or worktree land without --full-verify"
	switch args[0] + " " + args[1] {
	case "worktree gate":
		if boolFlag(rest, "run") {
			if strings.Trim(flagValue(rest, "scope"), " ,") == "" {
				return wtForm, flagValue(rest, "dir")
			}
			if agent {
				return diffForm, flagValue(rest, "dir")
			}
		}
	case "worktree land":
		if boolFlag(rest, "full-verify") {
			return wtForm, flagValue(rest, "dir")
		}
	case "agents diff":
		if diffSuite(rest, agent) {
			return diffForm, flagValue(rest, "dir")
		}
	}
	return "", ""
}

func harnessRest(args []string) ([]string, bool) {
	if len(args) < 2 {
		return nil, false
	}
	rest := args[2:]
	if i := slices.Index(rest, "--"); i >= 0 {
		rest = rest[:i]
	}
	return rest, !boolFlag(rest, "help") && !boolFlag(rest, "h")
}

// diffSuite matches `agents diff --check --all` without `--path`, or an agent `diff --check` that runs package tests.
func diffSuite(rest []string, agent bool) bool {
	if !boolFlag(rest, "check") {
		return false
	}
	if boolFlag(rest, "all") && strings.Trim(flagValue(rest, "path"), " ,") == "" {
		return true
	}
	gates := strings.Trim(flagValue(rest, "gates"), " ,")
	return agent && (gates == "" || gates == "all" || slices.Contains(strings.Split(gates, ","), "test"))
}

// goAgentBuildVet matches `go build ./...` or `go vet ./...` on a package tree when run by a subagent.
func goAgentBuildVet(args []string) bool {
	if len(args) == 0 || args[0] != "build" && args[0] != "vet" || slices.Contains(args[1:], "-n") {
		return false
	}
	return slices.ContainsFunc(args[1:], func(a string) bool { return !strings.HasPrefix(a, "-") && goTreeArg(a) })
}

// boolFlag is the last setting of a Go bool flag (`-name`, `--name`, `--name=<bool>`); a bad value counts false.
func boolFlag(args []string, name string) bool {
	on := false
	for _, a := range args {
		flag, val, set := strings.Cut(strings.TrimPrefix(a, "-"), "=")
		if flag != "-"+name && flag != name {
			continue
		}
		b, err := strconv.ParseBool(val)
		on = !set || err == nil && b
	}
	return on
}

// flagValue is the last value of a Go string flag (`-name v`, `--name=v`), "" when absent or empty.
func flagValue(args []string, name string) string {
	v := ""
	for i, a := range args {
		flag, val, set := strings.Cut(strings.TrimPrefix(a, "-"), "=")
		switch {
		case flag != "-"+name && flag != name:
		case set:
			v = val
		case i+1 < len(args):
			v = args[i+1]
		}
	}
	return v
}

// goNarrowing select tests, print or compile only, move the directory or hand the rest of the line on.
var goNarrowing = []string{"-run", "-bench", "-list", "-fuzz", "-n", "-c", "-C", "--", "-test.run", "-test.bench",
	"-test.list", "-test.fuzz"}

// goValueFlags take the next word as their value, so that word is no package.
var goValueFlags = []string{"-p", "-o", "-tags", "-coverpkg", "-covermode", "-coverprofile", "-timeout", "-count",
	"-cpu", "-parallel", "-exec", "-mod", "-modfile", "-gcflags", "-ldflags", "-asmflags", "-vet", "-shuffle",
	"-outputdir", "-cpuprofile", "-memprofile", "-blockprofile", "-mutexprofile", "-trace", "-benchtime", "-pkgdir",
	"-overlay", "-toolexec", "-installsuffix", "-skip"}

// goSuite is `go test` with a tree package (./..., <dir>/..., all) or a $(…) list and no narrowing flag.
func goSuite(args []string) bool {
	if len(args) == 0 || args[0] != "test" {
		return false
	}
	tree := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			tree = tree || goTreeArg(a)
			continue
		}
		name, _, attached := strings.Cut(strings.Replace(a, "--", "-", 1), "=")
		if a == "-args" || a == "--args" {
			return tree && !slices.ContainsFunc(args[i+1:], goBinaryNarrows)
		}
		if slices.Contains(goNarrowing, name) || a == "--" {
			return false
		}
		if !attached && slices.Contains(goValueFlags, name) {
			i++
		}
	}
	return tree
}

// goBinaryNarrows is a test-binary flag after -args that selects tests (`-test.run=X`).
func goBinaryNarrows(a string) bool {
	name, _, _ := strings.Cut(strings.Replace(a, "--", "-", 1), "=")
	return slices.Contains([]string{"-test.run", "-test.bench", "-test.list", "-test.fuzz"}, name)
}

// goTreeArg is a package pattern naming many packages: ..., all, <dir>/..., or a $(…) / backtick list of a tree.
func goTreeArg(a string) bool {
	a = strings.TrimSuffix(a, "`") // a backtick list splits into words: its last one closes it
	subst := strings.HasPrefix(a, "$(") || strings.HasPrefix(a, "`")
	return a == "..." || a == "all" || strings.HasSuffix(a, "/...") || subst && strings.Contains(a, "...")
}

// goScopedTrees is a `go test` whose tree patterns are all `<dir>/...` subtrees, none the root or a list.
func goScopedTrees(args []string) bool {
	rest := make([]string, 0, len(args))
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && strings.HasSuffix(a, "/...") && a != "./..." && !strings.HasPrefix(a, "$(") {
			continue
		}
		rest = append(rest, a)
	}
	return len(rest) < len(args) && goSuite(args) && !goSuite(rest)
}

// makeValueFlags take the next word as their value, so that word is no target.
var makeValueFlags = []string{"-C", "-f", "-I", "-o", "-W", "--directory", "--file", "--makefile", "--include-dir",
	"--old-file", "--assume-old", "--new-file", "--assume-new", "--what-if", "--eval"}

// makeSuite is a make run naming a test, audit or verify target, not a dry run or a help request.
func makeSuite(args []string) bool {
	hit := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case slices.Contains([]string{"--dry-run", "--just-print", "--recon", "--question", "--help"}, a):
			return false
		case slices.Contains(makeValueFlags, a):
			i++
		case len(a) > 1 && a[0] == '-' && a[1] != '-' && !strings.ContainsAny(a[1:2], "CfIoWjl"):
			if strings.ContainsAny(a, "nqh") { // a short cluster such as -ns: dry run, question or help
				return false
			}
		case !strings.HasPrefix(a, "-") && !isEnvAssign(a):
			hit = hit || a == "test" || a == "audit" || a == "verify"
		}
	}
	return hit
}

// skipValue reports a flag in values given without `=value`, so the next word is its value.
func skipValue(a string, values []string) bool {
	return !strings.Contains(a, "=") && slices.Contains(values, a)
}

// pyStops select tests or print without running the suite.
var pyStops = []string{"-k", "-m", "--deselect", "--lf", "--last-failed", "--sw", "--stepwise", "--collect-only", "--co",
	"--setup-only", "--setup-plan", "--fixtures", "--markers", "--version", "-V", "--help", "-h"}

// pyValueFlags take the next word as their value, so that word is no path.
var pyValueFlags = []string{"-c", "-p", "-o", "-n", "-r", "-W", "--junitxml", "--junit-xml", "--rootdir", "--basetemp",
	"--cov", "--cov-report", "--cov-config", "--dist", "--maxfail", "--durations", "--tb", "--log-level",
	"--confcutdir", "--ignore", "--ignore-glob", "--import-mode", "--capture"}

// pytestSuite is a pytest run over no paths, directories or globs: no -k or -m, no file and no `file::test` node id.
func pytestSuite(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, _ := strings.Cut(a, "=")
		switch {
		case slices.Contains(pyStops, name) || strings.HasPrefix(a, "-k") || strings.HasPrefix(a, "-m"):
			return false
		case skipValue(a, pyValueFlags):
			i++
		case strings.HasPrefix(a, "-"):
		case !pyTree(a):
			return false
		}
	}
	return true
}

// pyTree reports a path naming a tree: a directory (`dir/`, no extension) or a glob; not a file, node id or $VAR.
func pyTree(a string) bool {
	switch {
	case strings.Contains(a, "::") || strings.ContainsAny(a, "$`"):
		return false
	case strings.ContainsAny(a, "*?") || strings.HasSuffix(a, "/") || a == "." || a == "..":
		return true
	}
	return filepath.Ext(a) == ""
}

// pythonSuite is `python -m pytest <suite args>`, past interpreter flags such as -u.
func pythonSuite(args []string) bool {
	rest, ok := pytestArgs(args)
	return ok && pytestSuite(rest)
}

// pytestArgs is the pytest arguments of `python -m pytest …`, past interpreter flags; ok=false for any other run.
func pytestArgs(args []string) ([]string, bool) {
	args = pyFlagsDropped(args)
	if len(args) > 1 && args[0] == "-m" && args[1] == "pytest" {
		return args[2:], true
	}
	return nil, false
}

// pyFlagsDropped is args past the interpreter's flags such as -u; a help or version flag leaves nothing.
func pyFlagsDropped(args []string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-m" && args[0] != "-c" {
		if slices.Contains([]string{"-h", "--help", "-V", "--version"}, args[0]) {
			return nil
		}
		if (args[0] == "-X" || args[0] == "-W") && len(args) > 1 {
			args = args[1:]
		}
		args = args[1:]
	}
	return args
}

// toxStops select an environment, list or print: whether they run the suite is not known, so they allow.
var toxStops = []string{"-e", "--env", "-l", "--listenvs", "-a", "--listenvs-all", "--showconfig", "--notest",
	"--version", "--help", "-h"}

// toxSuite is tox (or `tox run`) with no environment picked and suite-shaped pytest args after `--`.
func toxSuite(args []string) bool {
	if len(args) > 0 && slices.Contains([]string{"run", "r", "run-parallel", "p"}, args[0]) {
		args = args[1:]
	}
	var pos []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, pos = args[:i], args[i+1:]
	}
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if !strings.HasPrefix(a, "-") || slices.Contains(toxStops, name) || strings.HasPrefix(a, "-e") {
			return false
		}
	}
	return pytestSuite(pos)
}

// jsLeadFlags are package-manager flags before the script that keep the whole run (`pnpm -r test`).
var jsLeadFlags = []string{"-s", "--silent", "-r", "--recursive", "-w", "--workspace-root", "-ws", "--workspaces"}

// jsScripts are the script names that run the test runner.
var jsScripts = []string{"test", "vitest", "jest"}

// scriptSuite is `npm|pnpm|yarn|bun [run] test|test:*|vitest|jest` with suite args, or an exec of vitest or jest.
func scriptSuite(args []string) bool {
	args = jsScriptArgs(args)
	if len(args) > 0 && (args[0] == "exec" || args[0] == "dlx" || args[0] == "x") {
		return npxSuite(args[1:])
	}
	return len(args) > 0 && (slices.Contains(jsScripts, args[0]) || strings.HasPrefix(args[0], "test:")) && jsSuite(args[1:])
}

// jsScriptArgs is a package-manager run's words past its lead flags and a `run` verb: the script and its args.
func jsScriptArgs(args []string) []string {
	for len(args) > 0 && slices.Contains(jsLeadFlags, args[0]) {
		args = args[1:]
	}
	if len(args) > 0 && (args[0] == "run" || args[0] == "run-script") {
		args = args[1:]
	}
	return args
}

// npxSuite is `npx [-y] vitest|jest` with suite args.
func npxSuite(args []string) bool {
	for len(args) > 0 && (args[0] == "-y" || args[0] == "--yes" || args[0] == "--no-install") {
		args = args[1:]
	}
	return len(args) > 0 && (args[0] == "vitest" || args[0] == "jest") && jsSuite(args[1:])
}

// jsStops filter by test name, path pattern, changed files or relation, or print without running.
var jsStops = []string{"-t", "--testNamePattern", "--testPathPattern", "--testPathPatterns", "--findRelatedTests",
	"--related", "--changed", "-o", "--onlyChanged", "--listTests", "--list", "--help", "-h", "--version", "-v"}

// jsValueFlags take the next word as their value, so that word is no file filter.
var jsValueFlags = []string{"--reporter", "--config", "-c", "--environment", "--project", "--shard", "--pool",
	"--maxWorkers", "-w", "--root", "-r", "--dir", "--outputFile", "--testTimeout", "--mode", "--selectProjects"}

// jsSuite is a vitest or jest run with no name filter and no file: only flags and directories.
func jsSuite(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, _ := strings.Cut(a, "=")
		switch {
		case slices.Contains(jsStops, name) || strings.HasPrefix(a, "-t") && len(a) > 2 && a[2] != '-':
			return false
		case skipValue(a, jsValueFlags):
			i++
		case strings.HasPrefix(a, "-") || a == "run" || a == "watch":
		case !jsDir(a):
			return false
		}
	}
	return true
}

// jsDirNames are the source roots a bare word names as a directory rather than a path pattern.
var jsDirNames = []string{".", "src", "test", "tests", "__tests__", "lib", "app", "packages"}

// jsDir reports a `dir/` or a source root (`./src`); any other word is a path pattern that may pick one file.
func jsDir(a string) bool {
	return strings.HasSuffix(a, "/") || slices.Contains(jsDirNames, strings.TrimPrefix(a, "./"))
}

// cargoStops pick one package, target or kind of test, or compile or print only.
var cargoStops = []string{"-p", "--package", "--test", "--lib", "--bin", "--bins", "--doc", "--example", "--examples",
	"--bench", "--benches", "--no-run", "--list", "--exact", "--ignored", "--help", "-h"}

// cargoValueFlags take the next word as their value, so that word is no test-name filter.
var cargoValueFlags = []string{"-F", "--features", "-j", "--jobs", "--target", "--target-dir", "--manifest-path",
	"--profile", "--exclude", "--color", "-Z", "--config", "--message-format", "--test-threads", "--format"}

// cargoSuite is `cargo [+toolchain] test` with no test-name filter and no package or target picked.
func cargoSuite(args []string) bool {
	if len(args) > 0 && strings.HasPrefix(args[0], "+") {
		args = args[1:]
	}
	if len(args) == 0 || args[0] != "test" {
		return false
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		name, _, _ := strings.Cut(a, "=")
		switch {
		case slices.Contains(cargoStops, name) || strings.HasPrefix(a, "-p") && len(a) > 2:
			return false
		case skipValue(a, cargoValueFlags):
			i++
		case !strings.HasPrefix(a, "-"):
			return false
		}
	}
	return true
}

// mvnValueFlags take the next word as their value, so that word is no goal.
var mvnValueFlags = []string{"-f", "--file", "-l", "--log-file", "-s", "--settings", "-gs", "--global-settings", "-t",
	"--toolchains", "-rf", "--resume-from", "-T", "--threads", "-b", "--builder", "-P", "--activate-profiles"}

// mvnSuite is a Maven run of the test goal with no -Dtest filter, module pick or test skip.
func mvnSuite(args []string) bool {
	hit := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-D" && i+1 < len(args) {
			a, i = "-D"+args[i+1], i+1
		}
		switch {
		case slices.Contains([]string{"-pl", "--projects", "-h", "--help", "-v", "--version"}, a) ||
			strings.HasPrefix(a, "-Dtest=") || strings.HasPrefix(a, "-Dit.test=") || mvnSkips(a):
			return false
		case skipValue(a, mvnValueFlags):
			i++
		case a == "test":
			hit = true
		}
	}
	return hit
}

// mvnSkips is a -DskipTests or -Dmaven.test.skip property not set to false.
func mvnSkips(a string) bool {
	return (strings.HasPrefix(a, "-DskipTests") || strings.HasPrefix(a, "-Dmaven.test.skip")) &&
		!strings.HasSuffix(a, "=false")
}

// gradleValueFlags take the next word as their value, so that word is no task.
var gradleValueFlags = []string{"-p", "--project-dir", "-b", "--build-file", "-c", "--settings-file", "-g",
	"--gradle-user-home", "-I", "--init-script", "--console", "--max-workers", "--include-build", "--warning-mode"}

// gradleSuite is a Gradle run of the test task with no --tests filter; `-x test` excludes it.
func gradleSuite(args []string) bool {
	hit, excluded := false, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--tests" || strings.HasPrefix(a, "--tests=") || a == "-h" || a == "--help" || a == "--dry-run" || a == "-m":
			return false
		case (a == "-x" || a == "--exclude-task") && i+1 < len(args):
			excluded, i = excluded || args[i+1] == "test", i+1
		case a == "--exclude-task=test" || a == "-xtest":
			excluded = true
		case skipValue(a, gradleValueFlags):
			i++
		case a == "test":
			hit = true
		}
	}
	return hit && !excluded
}
