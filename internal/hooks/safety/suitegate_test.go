package safety

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// suiteRuns are whole-suite test runs in every language and wrapper the gate reads (point 2 of the plan).
var suiteRuns = []string{
	"go test ./...", "go test ...", "go test all", "go test $(go list ./...)",
	"go test `go list ./...`", "go test -count=1 -race ./...", "go test -v -timeout 5m ./...",
	"rtk go test ./...", "rtk bypass go test ./...", "FOO=1 go test ./...", "env FOO=1 go test ./...",
	"time go test ./...", "ls && go test ./...", "go build ./... ; go test ./...", "go test ./... 2>&1 | tail -5",
	"go test ./... # the suite", "bash -c 'go test ./...'", `sh -c "cd x && go test ./..."`, "eval 'go test ./...'",
	`bash -c "sh -c 'eval go test ./...'"`, "eval eval eval eval go test ./...", "go test ./... -args -test.v",
	"make test", "make audit", "make verify", "rtk make test", "make -j4 test", "make test build",
	"pytest", "pytest src/", "pytest src/*.py", "pytest -q -x tests", "pytest -n 4", "pytest . --ignore=tests/slow", "pytest --junitxml report.xml", "pytest tests.v2/", "python -m pytest",
	"python3 -m pytest tests", "python3 -u -m pytest", "tox", "tox -- tests/",
	"npm test", "npm run test", "npm run test:unit", "pnpm test", "pnpm -r test", "yarn test", "bun test",
	"npm run vitest ./src", "npm run jest", "npm test src", "npx vitest", "npx vitest run src", "npx jest", "vitest run",
	"jest", "npx vitest run --reporter dot",
	"cargo test", "cargo test --workspace", "cargo test -- --nocapture",
	"mvn test", "mvn clean test", "mvn test -DskipTests=false", "./mvnw test", "gradle test", "./gradlew test", "./gradlew clean test",
	"claude-code worktree gate --run", "claude-code worktree gate --run --scope=''",
	"claude-code worktree gate --run --scope=' , '", "claude-code worktree gate -run", "claude-code worktree gate --run=TRUE", "claude-code worktree land --full-verify",
	"claude-code agents diff --check --all",
}

// agentSuiteRuns are tree-wide Go build/vet, scoped gate runs and test-running diff checks denied only to subagents.
var agentSuiteRuns = []string{
	"go build ./...", "go vet ./...", "rtk go build ./...", "claude-code agents diff --check --gates lint,test --path internal/x",
	"claude-code agents diff --check --gates all --path internal/x", "claude-code worktree gate --run --scope internal/x",
}

// diffRewrites are an agent's gate-less diff checks: rewritten to carry the lint,complexity gates, not denied.
var diffRewrites = []struct{ cmd, want string }{
	{"claude-code agents diff --check", "claude-code agents diff --check --gates lint,complexity"},
	{"claude-code agents diff --check --path internal/x", "claude-code agents diff --check --path internal/x --gates lint,complexity"},
	{"cd internal/x && claude-code agents diff --check 2>&1 && echo ok",
		"cd internal/x && claude-code agents diff --check 2>&1 --gates lint,complexity && echo ok"},
}

// diffStillDenied are shapes the rewrite declines, so the deny stands: a value-less last flag, `--`, a subshell.
var diffStillDenied = []string{
	"claude-code agents diff --check --path", "claude-code agents diff --check -- x", "bash -c 'claude-code agents diff --check'",
	"claude-code agents diff --check # note",
}

// narrowRuns never match: narrowed or non-test runs, and runner words that are only text (point 3 of the plan).
var narrowRuns = []string{
	"go test -run '^TestX$' ./internal/pkg", "go test -run '^TestX$' ./...", "go test -run=TestX ./...",
	"go test -bench . ./...", "go test -list . ./...", "go test -fuzz FuzzX ./internal/pkg", "go test -c ./...",
	"go test ./... -args -test.run=TestX", "go test ./internal/pkg", "go test",
	"go test -coverpkg ./... ./internal/x", "go test -n ./...", "go test -run . ./...", "go test ./... -run", "go test $(printf ./internal/x)",
	"go build ./internal/pkg", "go vet ./internal/pkg", "go build -n ./...",
	"claude-code agents diff --check --gates lint,complexity --path internal/x",
	"claude-code agents diff --check --all --path internal/x --gates lint,complexity",
	"pytest tests/test_x.py::test_y", "pytest -k name", "pytest -kname src", "pytest tests/test_x.py",
	"python -m pytest -k foo src", "pytest --collect-only", "pytest README.md",
	"pytest 'tests/test_x.py[param]'", "python -X",
	"pytest -mfast", `pytest "$TEST_TARGET"`, "pytest --setup-plan", "python -h -m pytest", "tox -e lint", "tox -- tests/test_x.py::test_y",
	"jest -t name", "npx jest -t name", "vitest run src/x.test.ts", "npx vitest run src/x.test.ts",
	"npm test -- -t foo", "npm run vitest src/x.test.ts", "pnpm test src/a.test.ts", "npx jest src/x", "npx vitest 'src/**/*.test.ts'",
	"npx jest --testPathPatterns=src/x.test.ts", "npx jest 'src/x[.]test[.]tsx?$'", "npm install", "npm run build",
	"cargo test name", "cargo test -p crate", "cargo build", "mvn test -Dtest=FooTest", "mvn package", "mvn test -DskipTests", "mvn --log-file test validate", "mvn test -D test=FooTest",
	"cargo test -pmycrate", "gradle --project-dir test tasks",
	"gradle test --tests FooTest", "gradle build -x test", "gradle test -x test", "gradle test --exclude-task=test",
	"claude-code worktree land", "claude-code worktree gate",
	"claude-code worktree gate --run=false", "claude-code worktree land --full-verify=false",
	"claude-code worktree gate --run --help", "claude-code worktree gate --run --run=false",
	"make build", "make -n test", "make -ns test", "make --include-dir test build", "make lint",
	"echo go test ./...", "echo 'make test'", "grep -rn 'go test ./...' docs", "git commit -m 'run go test ./...'",
	"git log --grep 'go test ./...'", "ls # go test ./...", "# go test ./...\nls",
	"cat <<'EOF' > notes.md\ngo test ./...\npytest\nnpm test\nEOF", "cat <<pytest > f\ntext\npytest",
	"cat <<A <<B\nfirst\nA\ngo test ./...\nB",
	"git commit -m \"$(cat <<'EOF'\nrun make test and go test ./...\nEOF\n)\"",
	"", "echo 'unterminated go test ./...", "ls -la",
}

// suiteCheckouts makes a main checkout and a linked worktree of it, shaped as git lays them on disk.
func suiteCheckouts(t *testing.T) (mainDir, linked string) {
	t.Helper()
	root := t.TempDir()
	mainDir, linked = filepath.Join(root, "repo"), filepath.Join(root, "wt")
	gitdir := filepath.Join(mainDir, ".git", "worktrees", "wt")
	for _, d := range []string{gitdir, linked} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writes := map[string]string{filepath.Join(mainDir, ".git", "HEAD"): "ref: refs/heads/main\n",
		filepath.Join(linked, ".git"): "gitdir: " + gitdir + "\n", filepath.Join(gitdir, "commondir"): "../..\n"}
	for p, body := range writes {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return mainDir, linked
}

func suitePayload(cmd, cwd, agent string) *core.Input {
	doc := map[string]any{"tool_name": "Bash", "cwd": cwd, "tool_input": map[string]any{"command": cmd}}
	if agent != "" {
		doc["agent_id"] = agent
	}
	payload, _ := json.Marshal(doc)
	return core.ParseInput(bytes.NewReader(payload))
}

// piPayload is a dispatched Pi agent's Bash call: its guard path cannot carry an updatedInput.
func piPayload(cmd, cwd string) *core.Input {
	doc, _ := json.Marshal(map[string]any{"tool_name": "Bash", "cwd": cwd, "agent_id": "a1", "harness_agent": "pi",
		"tool_input": map[string]any{"command": cmd}})
	return core.ParseInput(bytes.NewReader(doc))
}

// The suite is denied to any agent; the main session runs it, with a note in a linked worktree.
func TestSuiteVerdict(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	mainDir, linked := suiteCheckouts(t)
	callers := []struct {
		name, cwd, agent string
		denied           bool
	}{{"main session, main checkout", mainDir, "", false}, {"main session, linked worktree", linked, "", true},
		{"subagent, main checkout", mainDir, "a1", true}, {"subagent, linked worktree", linked, "a1", true}}
	for _, c := range callers {
		checkSuiteCaller(t, c.name, c.cwd, c.agent, c.denied)
	}
	suiteMainSessionMoves(t, mainDir, linked)
	if r := suiteVerdict(suitePayload("go test ./...", mainDir, "")); r.Reason != "" {
		t.Errorf("allowed run carries a reason %q", r.Reason)
	}
	suiteDenyNamesNext(t, mainDir, linked)
	t.Setenv(proc.DispatchIDEnv, "d1")
	r := Scan(suitePayload("go test ./...", mainDir, ""))
	if !leafStopped(r) || r.Decision == core.Block && !strings.Contains(r.Reason, lintVerb) {
		t.Errorf("Scan, dispatched agent: got %v %q %v, want a block or rewrite naming %q", r.Decision, r.Reason, r.UpdatedInput, lintVerb)
	}
	if r := suiteVerdict(suitePayload("claude-code worktree gate --run --scope internal/x", mainDir, "a1")); r.Decision != core.Block || !strings.Contains(r.Reason, diffForm) {
		t.Errorf("scoped gate, subagent: got %v %q, want block naming %q", r.Decision, r.Reason, diffForm)
	}
}

// suiteDenyNamesNext: a leaf is told it runs no test (lintVerb instead); the main session in a lane runs named tests.
func suiteDenyNamesNext(t *testing.T, mainDir, linked string) {
	t.Helper()
	if r := suiteVerdict(suitePayload("make test", mainDir, "a1")); r.Decision != core.Block ||
		!strings.Contains(r.Reason, "Leaves run no test") || !strings.Contains(r.Reason, lintVerb) || strings.Contains(r.Reason, goForm) {
		t.Errorf("make test, subagent: got %v %q, want a block saying leaves run no test, naming %q", r.Decision, r.Reason, lintVerb)
	}
	if r := suiteVerdict(suitePayload("go test ./...", linked, "")); r.Decision != core.Allow || !strings.Contains(r.Context, goForm) {
		t.Errorf("main session, linked worktree: got %v %q, want an allow with a note naming %q", r.Decision, r.Context, goForm)
	}
}

// A Claude agent's gate-less diff check is rewritten; Pi cannot carry it (deny); the main session is untouched.
func TestSuiteDiffRewrite(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	mainDir, _ := suiteCheckouts(t)
	for _, c := range diffRewrites {
		r := suiteVerdict(suitePayload(c.cmd, mainDir, "a1"))
		if got, _ := r.UpdatedInput["command"].(string); r.Verdict != core.VerdictRewrite || got != c.want {
			t.Errorf("agent %q: got %v %q, want rewrite to %q", c.cmd, r.Decision, got, c.want)
		}
		if r := suiteVerdict(suitePayload(c.cmd, mainDir, "")); r.Decision != core.Allow || r.UpdatedInput != nil {
			t.Errorf("main session %q: got %v %v, want untouched allow", c.cmd, r.Decision, r.UpdatedInput)
		}
		if r := suiteVerdict(piPayload(c.cmd, mainDir)); r.Decision != core.Block || r.UpdatedInput != nil {
			t.Errorf("pi %q: got %v %v, want deny with no rewrite", c.cmd, r.Decision, r.UpdatedInput)
		}
	}
	suiteDiffDeniedAndScanned(t, mainDir)
}

// TestSuiteVerdictRTKJudge: rtk-rewrite's safety-scan stand-in (Verdict) gives Scan's suite verdict to every agent.
func TestSuiteVerdictRTKJudge(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	mainDir, linked := suiteCheckouts(t)
	for _, c := range []struct {
		agent, cwd, cmd string
		want            core.Decision
	}{
		{"codex", linked, "go test ./...", core.Allow}, {"opencode", linked, "go test ./...", core.Allow},
		{"codex", linked, "rtk go test ./...", core.Allow}, {"", mainDir, "go test ./...", core.Allow},
		{"codex", mainDir, "go test ./...", core.Allow}, {"codex", linked, "go test -run '^TestX$' ./internal/x", core.Allow},
	} {
		doc := map[string]any{"tool_name": "Bash", "cwd": c.cwd, "tool_input": map[string]any{"command": c.cmd}}
		if c.agent != "" {
			doc["harness_agent"] = c.agent
		}
		payload, _ := json.Marshal(doc)
		in := core.ParseInput(bytes.NewReader(payload))
		r := Scan(in)
		if r.Decision != c.want || Verdict(in) != c.want || c.want == core.Block && !strings.Contains(r.Reason, suiteWhy) {
			t.Errorf("%s in %s: %q: Scan %v %q, Verdict %v; want %v", c.agent, filepath.Base(c.cwd), c.cmd, r.Decision,
				r.Reason, Verdict(in), c.want)
		}
	}
}

// suiteDiffDeniedAndScanned: declined shapes stay denied; Scan judges the rewritten command, so a footer still blocks.
func suiteDiffDeniedAndScanned(t *testing.T, mainDir string) {
	t.Helper()
	for _, cmd := range diffStillDenied {
		if r := suiteVerdict(suitePayload(cmd, mainDir, "a1")); r.Decision != core.Block {
			t.Errorf("agent %q: got %v, want deny", cmd, r.Decision)
		}
	}
	t.Setenv(proc.DispatchIDEnv, "d1")
	r := Scan(suitePayload("claude-code agents diff --check && git commit -m 'Co-Authored-By: Claude <a@b.c>'", mainDir, ""))
	if r.Decision != core.Block {
		t.Errorf("Scan: a rewritten command is still judged by the deny rules, got %v", r.Decision)
	}
}

// leafStopped: the call was blocked, or rewritten to the static check with no test runner left to run.
func leafStopped(r core.Result) bool {
	cmd, _ := r.UpdatedInput["command"].(string)
	return r.Decision == core.Block || strings.Contains(cmd, lintVerb) && !strings.Contains(cmd, "go test")
}

// checkLeafTestRuns: a leaf's narrowed test run is stopped too, while compile, vet and text mentions pass untouched.
func checkLeafTestRuns(t *testing.T, name, cwd, agent string) {
	t.Helper()
	for _, cmd := range []string{"go test -run '^TestX$' ./internal/pkg", "go test ./internal/pkg", "go test", "go test -bench . ./...",
		"pytest tests/test_x.py::test_y", "python -m pytest -k foo src", "jest -t name", "npm test -- -t foo", "cargo test name"} {
		if r := suiteVerdict(suitePayload(cmd, cwd, agent)); !leafStopped(r) {
			t.Errorf("%s: %q: got %v %v, want a block or a rewrite to %s", name, cmd, r.Decision, r.UpdatedInput, lintVerb)
		}
	}
	for _, cmd := range []string{"go build ./internal/pkg", "go vet ./internal/pkg", "make lint", "echo go test ./...",
		"git commit -m 'run go test ./...'", "grep -rn 'go test ./...' docs", "ls -la"} {
		if r := suiteVerdict(suitePayload(cmd, cwd, agent)); r.Decision != core.Allow || r.UpdatedInput != nil {
			t.Errorf("%s: %q: got %v %v, want an untouched allow", name, cmd, r.Decision, r.UpdatedInput)
		}
	}
}

// TestSuiteScopedSubtree: FP-1 main subtree run and FP-7 leaf `go test -list` pass; a leaf's subtree run stays refused.
func TestSuiteScopedSubtree(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	_, linked := suiteCheckouts(t)
	if r := suiteVerdict(suitePayload("go test ./internal/hooks/...", linked, "")); r.Decision != core.Allow {
		t.Errorf("main session subtree: got %v %q, want allow", r.Decision, r.Reason)
	}
	if r := suiteVerdict(suitePayload("go test ./internal/... ./...", linked, "")); r.Decision != core.Allow || r.Context == "" {
		t.Errorf("main session subtree plus root: got %v %q, want an allow with a note", r.Decision, r.Context)
	}
	if r := suiteVerdict(suitePayload("go test -list . ./internal/x", linked, "a1")); r.Decision != core.Allow || r.UpdatedInput != nil {
		t.Errorf("leaf -list: got %v %v, want untouched allow", r.Decision, r.UpdatedInput)
	}
	if r := suiteVerdict(suitePayload("go test ./internal/...", linked, "a1")); !leafStopped(r) {
		t.Errorf("leaf subtree: got %v, want stopped", r.Decision)
	}
}

// checkMainSuiteRuns: the main session's suite runs are denied only where denied says; narrowed runs always pass.
func checkMainSuiteRuns(t *testing.T, name, cwd string, denied bool) {
	t.Helper()
	for _, cmd := range suiteRuns {
		r := suiteVerdict(suitePayload(cmd, cwd, ""))
		if r.Decision != core.Allow || r.UpdatedInput != nil || denied != strings.Contains(r.Context, "main session") {
			t.Errorf("%s: %q: got %v %q, want an allow, noted=%v", name, cmd, r.Decision, r.Context, denied)
		}
	}
	for _, cmd := range narrowRuns {
		if r := suiteVerdict(suitePayload(cmd, cwd, "")); r.Decision != core.Allow {
			t.Errorf("%s: %q: got %v %q, want allow", name, cmd, r.Decision, r.Reason)
		}
	}
}

// checkLeafSuiteRuns: a leaf's suite run is refused or rewritten to the static check; other narrow commands pass.
func checkLeafSuiteRuns(t *testing.T, name, cwd, agent string) {
	t.Helper()
	for _, cmd := range suiteRuns {
		if r := suiteVerdict(suitePayload(cmd, cwd, agent)); !leafStopped(r) {
			t.Errorf("%s: %q: got %v %v, want a block or a rewrite to %s", name, cmd, r.Decision, r.UpdatedInput, lintVerb)
		}
	}
	for _, cmd := range narrowRuns {
		r := suiteVerdict(suitePayload(cmd, cwd, agent))
		if untouched := r.Decision == core.Allow && r.UpdatedInput == nil; !untouched && !leafStopped(r) {
			t.Errorf("%s: %q: got %v %q, want an allow, a block or a rewrite", name, cmd, r.Decision, r.Reason)
		}
	}
	checkLeafTestRuns(t, name, cwd, agent)
}

func checkSuiteCaller(t *testing.T, name, cwd, agent string, denied bool) {
	t.Helper()
	if agent != "" {
		checkLeafSuiteRuns(t, name, cwd, agent)
	} else {
		checkMainSuiteRuns(t, name, cwd, denied)
	}
	for _, cmd := range agentSuiteRuns {
		r := suiteVerdict(suitePayload(cmd, cwd, agent))
		if (agent != "") != (r.Decision == core.Block) {
			t.Errorf("%s: %q: got %v %q, want agent-denied=%v", name, cmd, r.Decision, r.Reason, agent != "")
		}
	}
}

// suiteMainSessionMoves: the main session is judged in the directory each command runs in, unknown ones allow.
func suiteMainSessionMoves(t *testing.T, mainDir, linked string) {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(linked, alias); err != nil {
		t.Fatal(err)
	}
	long := "cat > f <<'EOF'\n" + strings.Repeat("x\n", 9<<10) + "EOF\ncd " + linked + " ; go test ./..."
	for _, c := range []struct {
		cwd, cmd string
		deny     bool
	}{
		{mainDir, "cd " + linked + " && go test ./...", true}, {mainDir, "env -C " + linked + " go test ./...", true},
		{mainDir, "rtk bypass env -C " + linked + " go test ./...", true}, {mainDir, "make -C " + linked + " test", true},
		{mainDir, "make --directory " + linked + " test", true}, {mainDir, long, true}, {alias, "go test ./...", true},
		{mainDir, "claude-code worktree gate --run --dir " + linked, true},
		{linked, "claude-code worktree gate --run --dir " + mainDir, false},
		{linked, "make -C " + linked + " -C " + mainDir + " test", false},
		{linked, `cd "$DEST" && bash -c 'go test ./...'`, false}, {linked, "env -C " + mainDir + " go test ./...", false},
	} {
		if r := suiteVerdict(suitePayload(c.cmd, c.cwd, "")); r.Decision != core.Allow || (r.Context != "") != c.deny {
			t.Errorf("main session in %s: %.70q: got %v %q, want an allow, noted=%v", filepath.Base(c.cwd), c.cmd, r.Decision, r.Context, c.deny)
		}
	}
}

// BenchmarkSuiteGate is the rule's own cost (the early exit, a narrowed run, a denied run; Scan writes the audit line).
func BenchmarkSuiteGate(b *testing.B) {
	benchSettings(b)
	b.Setenv(proc.DispatchIDEnv, "")
	for _, c := range []struct{ name, cmd, agent string }{
		{"non-test", "git status", "a1"}, {"narrow-go-test", "go test -run '^TestX$' ./internal/x", "a1"},
		{"denied-suite", "go test ./...", "a1"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			in := suitePayload(c.cmd, b.TempDir(), c.agent)
			benchSink = suiteVerdict(in)
			for b.Loop() {
				benchSink = suiteVerdict(in)
			}
		})
	}
}

// A Claude leaf's test run becomes the static check on the same paths; pi cannot carry a rewrite, so it is told.
func TestLeafTestRunBecomesCheck(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	mainDir, _ := suiteCheckouts(t)
	for cmd, want := range map[string]string{
		"go test ./internal/x -run '^TestA$'":             "claude-code agents lint internal/x",
		"go test ./internal/x | tail -5":                  "claude-code agents lint internal/x | tail -5",
		"pytest tests/test_a.py::test_b -q":               "claude-code agents lint tests/test_a.py",
		"go test ./... ; claude-code agents diff --check": "claude-code agents lint ; claude-code agents diff --check --gates lint,complexity",
	} {
		r := suiteVerdict(suitePayload(cmd, mainDir, "a1"))
		if got, _ := r.UpdatedInput["command"].(string); got != want || !strings.Contains(r.Context, "leaves run no test") {
			t.Errorf("claude leaf %q: got %v %q (%q), want a rewrite to %q with the note", cmd, r.Decision, got, r.Context, want)
		}
		if r := suiteVerdict(piPayload(cmd, mainDir)); r.Decision != core.Block || !strings.Contains(r.Reason, lintVerb) {
			t.Errorf("pi leaf %q: got %v %q, want a block naming %s", cmd, r.Decision, r.Reason, lintVerb)
		}
		if r := suiteVerdict(suitePayload(cmd, mainDir, "")); r.UpdatedInput != nil {
			t.Errorf("main session %q: rewritten to %v, want it left alone", cmd, r.UpdatedInput)
		}
	}
}

// A leaf lints the files it names; asking for a whole tree is refused, while the main session may.
func TestLeafCannotLintATree(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	mainDir, _ := suiteCheckouts(t)
	for _, cmd := range []string{"claude-code agents lint --recursive .", "cd x && claude-code agents lint -recursive internal",
		"rtk claude-code agents lint --recursive=true ."} {
		if r := suiteVerdict(suitePayload(cmd, mainDir, "a1")); r.Decision != core.Block || !strings.Contains(r.Reason, lintVerb) {
			t.Errorf("leaf %q: got %v %q, want a block naming %s", cmd, r.Decision, r.Reason, lintVerb)
		}
		if r := suiteVerdict(suitePayload(cmd, mainDir, "")); r.Decision != core.Allow {
			t.Errorf("main session %q: got %v, want allow", cmd, r.Decision)
		}
	}
	for _, cmd := range []string{"claude-code agents lint internal/x/a.go", "claude-code agents lint internal/x",
		"claude-code agents lint a.go && grep -r --recursive foo ."} {
		if r := suiteVerdict(suitePayload(cmd, mainDir, "a1")); r.Decision != core.Allow || r.UpdatedInput != nil {
			t.Errorf("leaf %q: got %v %v, want an untouched allow", cmd, r.Decision, r.UpdatedInput)
		}
	}
}

// The gate's runner rules and the lint table's runner list name the same programs, bar the listed exemptions.
func TestLeafRunnersMatchLintTable(t *testing.T) {
	known := inspect.TestRunnerNames()
	for name := range leafRunners {
		if !slices.Contains(known, name) {
			t.Errorf("the gate rewrites %q but the lint table does not list it as a test runner", name)
		}
	}
	// no gate rule today for these; adding one is a new restriction (python is ruled through its -m pytest form)
	exempt := []string{"gotestsum", "deno", "node", "make", "python", "python3"}
	for _, name := range known {
		if _, ruled := leafRunners[name]; !ruled && !slices.Contains(exempt, name) {
			t.Errorf("the lint table lists %q as a test runner but the gate has no rule for it", name)
		}
	}
}
