package inspect

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Finding is one row: `path:line: tool/rule: message`; path, line and rule are left out when the tool gave none.
type Finding struct {
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Tool    string `json:"tool"`
	Rule    string `json:"rule,omitempty"`
	Message string `json:"message"`
}

func (f Finding) String() string {
	where := ""
	if f.Path != "" {
		where = f.Path
		if f.Line > 0 {
			where += ":" + strconv.Itoa(f.Line)
		}
		where += ": "
	}
	tool := f.Tool
	if f.Rule != "" {
		tool += "/" + f.Rule
	}
	return where + tool + ": " + f.Message
}

// parseFn turns a tool's combined output into rows; a line it does not know becomes a row with the tool name.
type parseFn func(out string) []Finding

// step is one file kind's check: globs it covers, the command as a list ({files} and {pkgs} are the only placeholders).
type step struct {
	kind, gate string
	globs, cmd []string
	install    string // how the Makefile installs the tool; empty for a tool that is always present
	listsFiles bool   // the tool exits 0 and prints the files that need work (gofmt -l)
	optional   bool   // a missing tool skips even under --gates, as the Makefile always did for it
	parse      parseFn
	fix        []string // the command `agents format` runs on {files}, the one `make format` runs for this kind; nil: no fixer
	dry        []string // what lists the files fix would rewrite, when cmd is not that (golangci-lint fmt -d)
	dryParse   parseFn  // reads dry's output; parse when nil

	ready     func(dir string) string // "" when the project at dir configures the tool, else the skip reason
	perFile   bool                    // the tool reads one file per run (bash -n treats the rest as arguments)
	localOnly bool                    // the tool must resolve inside the project, never from the PATH
}

const (
	installDev      = "make install DEV_TOOLS=1"
	installGolangci = "go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest"
	goGlob          = "**/*.go"
	mdGlob          = "**/*.md"
	pyGlob          = "**/*.py"
)

// Step kinds: one per toolchain `agents lint` picks by extension.
const (
	kindGo         = "go"
	kindPython     = "python"
	kindTypeScript = "typescript"
	kindRust       = "rust"
	kindShell      = "shell"
	kindMarkdown   = "markdown"
	kindYAML       = "yaml"
)

// Step gate names, also the check names `agents lint` prints.
const (
	gateBuild      = "build"
	gateVet        = "vet"
	gateGofmt      = "gofmt"
	gateGolangci   = "golangci-lint"
	gateGoanalyze  = "goanalyze"
	gatePyCompile  = "py_compile"
	gateRuff       = "ruff"
	gatePyright    = "pyright"
	gateMypy       = "mypy"
	gateTsc        = "tsc"
	gateEslint     = "eslint"
	gateBiome      = "biome"
	gateCargoCheck = "cargo-check"
	gateClippy     = "clippy"
	gateDocs       = "docs"
	gateSpell      = "spell"
	gateYAML       = "yaml"
	gateBashN      = "bash-n"
	gateShell      = "shell"
)

var tsGlobs = []string{"**/*.ts", "**/*.tsx", "**/*.mts", "**/*.cts", "**/*.js", "**/*.jsx", "**/*.mjs", "**/*.cjs"}

// steps is the per-kind check table; `make lint`, `agents diff --check` and `agents lint` run exactly these commands.
var steps = staticSteps([]step{
	{kind: kindGo, gate: gateBuild, globs: []string{goGlob}, cmd: []string{"go", "build", "-buildvcs=false", "-o", os.DevNull, "{pkgs}"},
		parse: parseGoOutput("build")},
	{kind: kindGo, gate: gateVet, globs: []string{goGlob}, cmd: []string{"go", "vet", "{pkgs}"}, parse: parseGoOutput("vet")},
	{kind: kindGo, gate: gateGofmt, globs: []string{goGlob}, cmd: []string{"gofmt", "-l", "{files}"}, listsFiles: true,
		parse: parseGofmt, fix: []string{"gofmt", "-w", "{files}"}},
	{kind: kindGo, gate: gateGolangci, globs: []string{goGlob}, install: installGolangci, parse: parseGolangci,
		ready: func(dir string) string {
			if isHarnessRepo(dir) {
				return "goanalyze covers the harness repo"
			}
			return configured(gateGolangci, hasGolangciConfig)(dir)
		},
		fix: []string{"golangci-lint", "fmt", "{files}"}, dry: []string{"golangci-lint", "fmt", "-d", "{files}"},
		dryParse: parseFmtDiff,
		cmd:      []string{"golangci-lint", "run", "--allow-parallel-runners", "--max-issues-per-linter=0", "--max-same-issues=0", "{pkgs}"}},
	{kind: kindGo, gate: gateGoanalyze, globs: []string{goGlob}, install: "make compile", optional: true, parse: parseGoanalyze,
		ready: func(dir string) string { // its rules are this repo's: forbidigo proc paths, memory/ and state/ exclusions
			if isHarnessRepo(dir) {
				return ""
			}
			return "goanalyze runs only in the harness repo"
		},
		fix: []string{".goanalyze", "-fix", "{files}"}, dry: []string{".goanalyze", "{files}"}, dryParse: parseGoanalyzeFmt,
		cmd: []string{".goanalyze", "{pkgs}"}},
	{kind: kindPython, gate: gatePyCompile, globs: []string{pyGlob}, install: "install python3", parse: parsePyCompile,
		cmd: []string{"python3", "-m", "py_compile", "{files}"}},
	{kind: kindPython, gate: gateRuff, globs: []string{pyGlob}, install: "install ruff", parse: parseRuff,
		ready: configured(gateRuff, hasRuffConfig), cmd: []string{"ruff", "check", "--no-fix", "--output-format", "concise", "{files}"}},
	{kind: kindPython, gate: gatePyright, globs: []string{pyGlob}, install: "install pyright", parse: parsePyright,
		ready: configured(gatePyright, hasPyrightConfig), cmd: []string{"pyright", "{files}"}},
	{kind: kindPython, gate: gateMypy, globs: []string{pyGlob}, install: "install mypy", parse: parseMypy,
		ready: configured(gateMypy, hasMypyConfig), cmd: []string{"mypy", "{files}"}},
	{kind: kindTypeScript, gate: gateTsc, globs: tsGlobs, install: "npm install typescript", parse: parseTsc,
		ready: needsFile("tsconfig.json"), cmd: []string{"tsc", "--noEmit", "-p", "."}},
	{kind: kindTypeScript, gate: gateEslint, globs: tsGlobs, install: "npm install eslint", localOnly: true, parse: parseEslint,
		ready: configured(gateEslint, anyFile("eslint.config.*", ".eslintrc*")), cmd: []string{"eslint", "--format", "json", "{files}"}},
	{kind: kindTypeScript, gate: gateBiome, globs: tsGlobs, install: "npm install @biomejs/biome", localOnly: true, parse: parseBiome,
		ready: configured(gateBiome, anyFile("biome.json", "biome.jsonc")), cmd: []string{"biome", "lint", "--reporter=github", "{files}"}},
	{kind: kindRust, gate: gateCargoCheck, globs: []string{"**/*.rs"}, install: "install rustup", parse: parseCargo,
		cmd: []string{"cargo", "check", "--offline", "--message-format", "short"}},
	{kind: kindRust, gate: gateClippy, globs: []string{"**/*.rs"}, install: "install rustup", parse: parseCargo,
		ready: onPath("cargo-clippy"), cmd: []string{"cargo", "clippy", "--offline", "--message-format", "short"}},
	{kind: kindMarkdown, gate: gateDocs, globs: []string{mdGlob}, install: "make mdsmith", parse: parseDocs,
		cmd: []string{"mdsmith", "check", "--no-color", "--", "{files}"}, fix: []string{"mdsmith", "fix", "--no-color", "--", "{files}"}},
	{kind: kindMarkdown, gate: gateSpell, globs: []string{mdGlob}, install: "make typos", optional: true, parse: parseTypos,
		cmd: []string{"typos", "--format", "brief", "--no-check-filenames", "--", "{files}"}},
	{kind: kindYAML, gate: gateYAML, globs: []string{"**/*.yml", "**/*.yaml"}, install: "make install", optional: true,
		parse: parseYamlfmt,
		cmd:   []string{"yamlfmt", "-lint", "{files}"}, fix: []string{"yamlfmt", "{files}"}},
	{kind: kindShell, gate: gateBashN, globs: []string{"**/*.sh", "**/*.bash"}, install: "install bash", perFile: true,
		parse: parseBashN, cmd: []string{"bash", "-n", "{files}"}},
	{kind: kindShell, gate: gateShell, globs: []string{"scripts/*.sh", "scripts/lib/*.sh", "skills/*/scripts/*.sh"},
		install: "install shellcheck; make does not", optional: true, parse: parseShellcheck,
		cmd: []string{"shellcheck", "-S", "error", "-f", "gcc", "{files}"}},
})

// TestRunnerPrefixes are the argv prefixes that run tests; argv[0] is matched by base name (IsTestRunner).
var TestRunnerPrefixes = [][]string{
	{"go", "test"}, {"gotestsum"}, {"pytest"}, {"py.test"}, {"python", "-m", "pytest"}, {"python3", "-m", "pytest"},
	{"python", "-m", "unittest"}, {"python3", "-m", "unittest"}, {"cargo", "test"}, {"cargo", "nextest"},
	{"npm", "test"}, {"npm", "run", "test"}, {"yarn", "test"}, {"pnpm", "test"}, {"bun", "test"}, {"deno", "test"},
	{"node", "--test"}, {"jest"}, {"vitest"}, {"npx", "jest"}, {"npx", "vitest"}, {"make", "test"},
	{"tox"}, {"nox"}, {"mocha"}, {"bunx", "jest"}, {"bunx", "vitest"},
}

// TestRunnerNames is the one list of runner programs, sorted; the suite gate's argument rules key on it.
var TestRunnerNames = sync.OnceValue(func() []string {
	var names []string
	for _, p := range TestRunnerPrefixes {
		names = append(names, p[0])
	}
	slices.Sort(names)
	return slices.Compact(names)
})

// IsTestRunner reports whether argv starts with one of TestRunnerPrefixes.
func IsTestRunner(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	head := append([]string{filepath.Base(argv[0])}, argv[1:]...)
	return slices.ContainsFunc(TestRunnerPrefixes, func(p []string) bool {
		return len(head) >= len(p) && slices.Equal(head[:len(p)], p)
	})
}

// staticSteps refuses a table row that runs a test runner, so no edit can make a static check execute tests.
func staticSteps(rows []step) []step {
	for _, s := range rows {
		if IsTestRunner(s.cmd) || IsTestRunner(s.fix) || IsTestRunner(s.dry) {
			panic("inspect: step " + s.gate + " runs a test runner; the steps table is static checks only")
		}
	}
	return rows
}

func stepFor(gate string) step {
	i := slices.IndexFunc(steps, func(s step) bool { return s.gate == gate })
	return steps[i]
}

// match keeps the paths any glob covers, in order.
func match(files, globs []string) []string {
	var out []string
	for _, p := range files {
		if slices.ContainsFunc(globs, func(g string) bool { return paths.GlobMatch(g, path.Clean(p)) }) {
			out = append(out, p)
		}
	}
	return out
}

// lazyRE compiles its pattern on first use, so a process that never parses tool output pays nothing.
func lazyRE(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// lineRule maps one line shape to a row; the regexp's groups feed build.
type lineRule struct {
	re    func() *regexp.Regexp
	build func(m []string) Finding
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// parseLines applies the first matching rule per line; skip lines are tool chrome, any other line is kept as a row.
func parseLines(tool string, skip func() *regexp.Regexp, rules ...lineRule) parseFn {
	return func(out string) []Finding {
		var rows []Finding
		for l := range strings.Lines(out) {
			l = strings.TrimRight(l, " \t\r\n")
			if strings.TrimSpace(l) == "" || (skip != nil && skip().MatchString(l)) {
				continue
			}
			rows = append(rows, parseLine(tool, l, rules))
		}
		return sortRows(rows)
	}
}

func parseLine(tool, l string, rules []lineRule) Finding {
	for _, r := range rules {
		if m := r.re().FindStringSubmatch(l); m != nil {
			return r.build(m)
		}
	}
	return Finding{Tool: tool, Message: l}
}

// sortRows orders rows by path then line, keeping the tool's own order among equals.
func sortRows(rows []Finding) []Finding {
	slices.SortStableFunc(rows, func(a, b Finding) int { return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line)) })
	seen := map[Finding]bool{} // go vet repeats a package's error for its test variant
	return slices.DeleteFunc(rows, func(f Finding) bool {
		dup := seen[f]
		seen[f] = true
		return dup
	})
}

var (
	reCompile   = lazyRE(`^(?:vet: )?(.+?\.go):(\d+):\d+: (.*)$`)
	reGofmtName = lazyRE(`^.+\.go$`)
	reGolangci  = lazyRE(`^(.+?):(\d+):\d+: (.*) \(([\w-]+)\)$`)
	reCaret     = lazyRE(`^\s*\^\s*$`)
	reLintTail  = lazyRE(`^(\d+ issues?:|\* [\w-]+: \d+)$`)
	reMdsmith   = lazyRE(`^(.+?):(\d+):\d+ (MDS\d+) (.*)$`)
	reTypos     = lazyRE(`^(.+?):(\d+):\d+: error: (.*)$`)
	reParity    = lazyRE(`^mdlint/parity: (.*)$`)
	reMemory    = lazyRE(`^(.+?\.md): memory fmt --check: (.*)$`)
	reMdChrome  = lazyRE(`^(\s*\d+ \| ?.*|[·\s]*\^|stats: .*)$`)
	reFmtDiff   = lazyRE(`^diff (.+)\.orig .+$`)
	reYamlHead  = lazyRE(`^(.+?\.ya?ml):$`)
	reYamlChrom = lazyRE(`^(The following formatting differences.*|- .*|\s.*)$`)
	reShell     = lazyRE(`^(.+?):(\d+):\d+: \w+: (.*) \[(SC\d+)\]$`)
	reComplex   = lazyRE(`^(.+?) line (\d+) \[(\w+)\] (\S+): (.*)$`)
	reSmell     = lazyRE(`^(\S+) (\S+) \[(\w+)\] (\S+): (.*)$`)
	reQuality   = lazyRE(`^(.+?):(\d+): (.*)$`)
	reQualEnd   = lazyRE(`^(\d+ new violation|no new )`)
	reTestPkg   = lazyRE(`^FAIL\t(\S+)\t`)
	reTestLine  = lazyRE(`^\s+(.+?\.go):(\d+): (.*)$`)
	reTestChrom = lazyRE(`^(ok\s|\?\s|FAIL$|=== |--- PASS|PASS$)`)
)

func compileRule(tool string) lineRule {
	return lineRule{reCompile, func(m []string) Finding { return Finding{m[1], atoi(m[2]), tool, "", m[3]} }}
}

// parseGoOutput reads `go build|vet` output: `# pkg` headers are chrome, `path:line:col: msg` rows.
func parseGoOutput(tool string) parseFn {
	return parseLines(tool, lazyRE(`^# `), compileRule(tool))
}

func parseGofmt(out string) []Finding {
	return parseLines("gofmt", nil, compileRule("gofmt"), lineRule{reGofmtName, func(m []string) Finding {
		return Finding{Path: m[0], Tool: "gofmt", Message: "needs formatting"}
	}})(out)
}

// parseGolangci reads golangci-lint's default text: each issue may be followed by its source line and a caret line.
func parseGolangci(out string) []Finding {
	var rows []Finding
	afterIssue := false
	for l := range strings.Lines(out) {
		l = strings.TrimRight(l, " \t\r\n")
		switch m := reGolangci().FindStringSubmatch(l); {
		case strings.TrimSpace(l) == "" || reLintTail().MatchString(l) || reCaret().MatchString(l):
			afterIssue = false
		case m != nil:
			rows, afterIssue = append(rows, Finding{m[1], atoi(m[2]), "golangci-lint", m[4], m[3]}), true
		case afterIssue && !reQuality().MatchString(l):
			afterIssue = false // the source line printed under an issue
		default:
			rows, afterIssue = append(rows, Finding{Tool: "golangci-lint", Message: l}), false
		}
	}
	return sortRows(rows)
}

// harnessModule is the go.mod module path of this repo, the one goanalyze's rules are written for.
const harnessModule = "github.com/edotau/claude-code"

// isHarnessRepo reports whether dir is the root of the harness module.
func isHarnessRepo(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`) == harnessModule
		}
	}
	return false
}

// hasGolangciConfig reports whether dir ships its own golangci-lint config.
var hasGolangciConfig = anyFile(".golangci.yml", ".golangci.yaml", ".golangci.toml", ".golangci.json")

// parseGoanalyzeFmt keeps the goimports rows of goanalyze's output: the files its -fix would rewrite.
func parseGoanalyzeFmt(out string) []Finding {
	return slices.DeleteFunc(parseGoanalyze(out), func(f Finding) bool { return f.Tool != "goimports" })
}

// parseGoanalyze reads bin/.goanalyze's JSON lines, already in Finding's shape; any other line is kept as a row.
func parseGoanalyze(out string) []Finding {
	var rows []Finding
	for l := range strings.Lines(out) {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		var f Finding
		if json.Unmarshal([]byte(l), &f) != nil || f.Tool == "" {
			f = Finding{Tool: gateGoanalyze, Message: l}
		}
		rows = append(rows, f)
	}
	return sortRows(rows)
}

var parseDocs = parseLines("docs", reMdChrome,
	lineRule{reMdsmith, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "mdsmith", m[3], m[4]} }},
	lineRule{reMemory, func(m []string) Finding { return Finding{Path: m[1], Tool: "memory-fmt", Message: m[2]} }},
	lineRule{reParity, func(m []string) Finding {
		return Finding{Path: mdlint.RulesFile, Tool: "mdlint", Rule: "parity", Message: m[1]}
	}})

var parseTypos = parseLines("typos", nil,
	lineRule{reTypos, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "typos", "", m[3]} }})

// parseFmtDiff reads `golangci-lint fmt -d`: one `diff a.go.orig a.go` header per file it would rewrite.
var parseFmtDiff = parseLines("golangci-lint", nil, lineRule{reFmtDiff, func(m []string) Finding {
	return Finding{Path: m[1], Tool: "golangci-lint", Message: "needs formatting"}
}})

var parseYamlfmt = parseLines("yamlfmt", reYamlChrom, lineRule{reYamlHead, func(m []string) Finding {
	return Finding{Path: m[1], Tool: "yamlfmt", Message: "needs formatting"}
}})

var parseShellcheck = parseLines("shellcheck", nil,
	lineRule{reShell, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "shellcheck", m[4], m[3]} }})

// parseComplexity reads the complexity gate's own lines (see simplifyReport.findings).
var parseComplexity = parseLines("complexity", nil,
	lineRule{reComplex, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "complexity", m[4], m[3] + " " + m[5]} }},
	lineRule{reSmell, func(m []string) Finding { return Finding{m[1], 0, "complexity", m[4], m[2] + " " + m[3] + " " + m[5]} }})

// parseQuality reads `review simplify --fail`: `path:line: message`, then a count line.
var parseQuality = parseLines("quality", reQualEnd,
	lineRule{reQuality, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "quality", "", m[3]} }})

var parseTest = parseLines("test", reTestChrom,
	lineRule{reTestPkg, func(m []string) Finding { return Finding{Path: m[1], Tool: "test", Message: "FAIL"} }},
	lineRule{reTestLine, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "test", "", m[3]} }})

var (
	rePyFile     = lazyRE(`^\s*File "(.+)", line (\d+)`)
	rePyError    = lazyRE(`^(?:Sorry: )?(\w+(?:Error|Warning)): (.*?)(?: \((.+), line (\d+)\))?$`)
	reRuff       = lazyRE(`^(.+?):(\d+):\d+: ([A-Z]+\d+) (.*)$`)
	reRuffChrome = lazyRE(`^(Found \d+ errors?|\[\*\] .*|No fixes available.*|All checks passed!?)\.?$`)
	reMypy       = lazyRE(`^(.+?):(\d+): (?:error|note): (.*?)(?:  \[([\w-]+)\])?$`)
	reMypyEnd    = lazyRE(`^(Found \d+ errors? in .*|Success: .*)$`)
	rePyright    = lazyRE(`^\s+(.+?):(\d+):\d+ - (?:error|warning): (.*?)(?: \((\w+)\))?$`)
	rePyrChrome  = lazyRE(`^(\S.*\.pyi?|\d+ errors?, .*|No configuration file found.*)$`)
	reTsc        = lazyRE(`^(.+?)\((\d+),\d+\): error (TS\d+): (.*)$`)
	reTscChrome  = lazyRE(`^(\s+.*|Found \d+ errors?.*)$`)
	reBiome      = lazyRE(`^::(?:error|warning) title=([^,]+),file=([^,]+),line=(\d+)[^:]*::(.*)$`)
	reCargo      = lazyRE(`^(.+?):(\d+):\d+: (?:error|warning)(?:\[(\w+)\])?: (.*)$`)
	reCargoChrom = lazyRE(`^(\s*(Checking|Compiling|Finished|Blocking|Locking|Updating)\b.*|(error|warning): (could not compile|.* generated \d+ ).*)$`)
	reBashN      = lazyRE(`^(.+?): line (\d+): (.*)$`)
)

// parsePyCompile reads py_compile's traceback: the File line gives path and line, the Error line the message.
func parsePyCompile(out string) []Finding {
	var rows []Finding
	cur := Finding{Tool: gatePyCompile}
	for l := range strings.Lines(out) {
		l = strings.TrimRight(l, " \t\r\n")
		if m := rePyFile().FindStringSubmatch(l); m != nil {
			cur.Path, cur.Line = m[1], atoi(m[2])
		} else if m := rePyError().FindStringSubmatch(l); m != nil {
			cur.Rule, cur.Message = m[1], m[2]
			if m[3] != "" { // the one-line form: SyntaxError: msg (file, line N)
				cur.Path, cur.Line = m[3], atoi(m[4])
			}
			rows, cur = append(rows, cur), Finding{Tool: gatePyCompile}
		}
	}
	if len(rows) == 0 {
		return parseLines(gatePyCompile, nil)(out)
	}
	return sortRows(rows)
}

var parseRuff = parseLines(gateRuff, reRuffChrome,
	lineRule{reRuff, func(m []string) Finding { return Finding{m[1], atoi(m[2]), gateRuff, m[3], m[4]} }})

var parseMypy = parseLines(gateMypy, reMypyEnd,
	lineRule{reMypy, func(m []string) Finding { return Finding{m[1], atoi(m[2]), gateMypy, m[4], m[3]} }})

var parsePyright = parseLines(gatePyright, rePyrChrome,
	lineRule{rePyright, func(m []string) Finding { return Finding{m[1], atoi(m[2]), gatePyright, m[4], m[3]} }})

var parseTsc = parseLines(gateTsc, reTscChrome,
	lineRule{reTsc, func(m []string) Finding { return Finding{m[1], atoi(m[2]), gateTsc, m[3], m[4]} }})

var parseBiome = parseLines(gateBiome, nil,
	lineRule{reBiome, func(m []string) Finding { return Finding{m[2], atoi(m[3]), gateBiome, m[1], m[4]} }})

var parseCargo = parseLines("cargo", reCargoChrom,
	lineRule{reCargo, func(m []string) Finding { return Finding{m[1], atoi(m[2]), "cargo", m[3], m[4]} }})

var parseBashN = parseLines(gateBashN, nil,
	lineRule{reBashN, func(m []string) Finding { return Finding{m[1], atoi(m[2]), gateBashN, "", m[3]} }})

// parseEslint reads `eslint --format json`; output that is not that JSON is kept line by line.
func parseEslint(out string) []Finding {
	var files []struct {
		FilePath string `json:"filePath"`
		Messages []struct {
			Line    int    `json:"line"`
			RuleID  string `json:"ruleId"`
			Message string `json:"message"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(out), &files) != nil {
		return parseLines(gateEslint, nil)(out)
	}
	var rows []Finding
	for _, f := range files {
		for _, m := range f.Messages {
			rows = append(rows, Finding{f.FilePath, m.Line, gateEslint, m.RuleID, m.Message})
		}
	}
	return sortRows(rows)
}

// capRows keeps every parsed row but at most limit rows with no path, then one row counting the rest.
func capRows(tool string, rows []Finding, limit int) []Finding {
	var out []Finding
	extra := 0
	kept := 0
	for _, r := range rows {
		if r.Path == "" && kept >= limit {
			extra++
			continue
		}
		if r.Path == "" {
			kept++
		}
		out = append(out, r)
	}
	if extra > 0 {
		out = append(out, Finding{Tool: tool, Message: fmt.Sprintf("+%d more lines cut", extra)})
	}
	return out
}
