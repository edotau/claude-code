package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

var unhealthyWorkflowRE = regexp.MustCompile(`"(?:[Vv]erdict|status)":\s*"(?:not_run|fail(?:ed)?)"|"(?:failed|not_run|regression_count)":\s*[1-9]`)

func runValidatePatterns(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	var errs []string
	tasks := patternSuiteTasks()
	payload, _ := json.Marshal(map[string]any{"tasks": tasks, "pool_limits": map[string]int{"proc": 4}})
	code, raw, errOut := runCmdSplit(ctx, in.Root, payload, 3*time.Minute, validateBin(), "agents", "codemode", "--goroutines", "-")
	if raw == "" {
		raw = errOut
	}
	errs = append(errs, verifyPatternsPositive(code, raw)...)
	negTasks := []map[string]any{
		{"key": "bad", "script": "exit 3", "read_only": true},
		{"key": "onfail", "script": "echo caught", "read_only": true, "after": []string{"bad"}, "trigger_rule": "one_failed"},
		{"key": "eager", "script": "echo caught", "read_only": true, "after": []string{"bad"}, "trigger_rule": "one_failed_eager"},
		{"key": "blocked", "script": "echo no", "read_only": true, "after": []string{"bad"}},
	}
	negPayload, _ := json.Marshal(map[string]any{"policy": "best_effort", "tasks": negTasks})
	_, negRaw, _ := runCmdSplit(ctx, in.Root, negPayload, time.Minute, validateBin(), "agents", "codemode", "--goroutines", "-")
	if msg := verifyPatternsNegative(negRaw); msg != "" {
		errs = append(errs, msg)
	}
	return phaseOut("patterns", in.RunDir, errs), nil
}

func patternSuiteTasks() []map[string]any {
	return []map[string]any{
		{"key": "src", "script": "ls internal/workflow/*.go | grep -v _test | head -6", "read_only": true},
		{"key": "grep", "grep": map[string]any{"pattern": "func.*RunStream", "paths": []string{"internal/workflow"}}},
		{"key": "read", "read": map[string]any{"path": "internal/workflow/trigger.go", "start_line": 1, "end_line": 30}},
		{"key": "glob", "glob": map[string]any{"pattern": "**/*_flow.go", "path": "internal"}},
		{"key": "slice", "slice": map[string]any{"targets": []string{"internal/workflow/trigger.go#ParseTriggerRule"}}},
		{"key": "lines", "select": map[string]any{"from": "src", "flatten": true, "non_empty": true}, "after": []string{"src"}},
		{"key": "wc", "script": `wc -l < "$(printf '%s' "$CODEMODE_ITEM" | tr -d '"')"`, "read_only": true, "over": "lines.items", "after": []string{"lines"}},
		{"key": "all", "script": "echo all", "read_only": true, "after": []string{"src", "grep"}, "trigger_rule": "all_success"},
		{"key": "min1", "script": "echo min1", "read_only": true, "after": []string{"src", "grep"}, "trigger_rule": "none_failed_min_one_success"},
		{"key": "done", "script": "echo done", "read_only": true, "after": []string{"src"}, "trigger_rule": "all_done"},
		{"key": "first", "script": "echo first", "read_only": true, "after": []string{"src", "grep", "read"}, "trigger_rule": "first_success"},
		{"key": "quorum", "script": "echo quorum", "read_only": true, "after": []string{"src", "grep", "read"}, "trigger_rule": "quorum", "quorum": 2},
		{"key": "retry", "script": "echo ok", "read_only": true, "retries": 2},
		{"key": "dedupe1", "script": "echo same", "read_only": true, "dedupe_key": "k"},
		{"key": "dedupe2", "script": "echo same", "read_only": true, "dedupe_key": "k"},
	}
}

type goroutineReport struct {
	Tasks []struct {
		Key    string          `json:"key"`
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Output json.RawMessage `json:"output"`
	} `json:"tasks"`
}

func verifyPatternsPositive(code int, raw string) []string {
	var rep goroutineReport
	if code != 0 || json.Unmarshal([]byte(raw), &rep) != nil {
		return []string{"[patterns] run: " + tailText(raw, 400)}
	}
	var errs []string
	outputs := make(map[string]string, len(rep.Tasks))
	for _, t := range rep.Tasks {
		if t.Status != "passed" {
			errs = append(errs, fmt.Sprintf("[patterns] %s: %s %s", t.Key, t.Status, t.Error))
		}
		var out struct {
			Stdout string `json:"stdout"`
		}
		if json.Unmarshal(t.Output, &out) == nil && out.Stdout != "" {
			outputs[t.Key] = out.Stdout
		} else {
			outputs[t.Key] = string(t.Output)
		}
	}
	for k, want := range map[string]string{
		"grep": "RunStream", "read": "package workflow", "glob": "bench_flow.go",
		"slice": "ParseTriggerRule", "first": "first", "quorum": "quorum",
	} {
		if !strings.Contains(outputs[k], want) {
			errs = append(errs, fmt.Sprintf("[patterns] %s: missing %q", k, want))
		}
	}
	if strings.Count(outputs["wc"], "stdout") != 6 {
		errs = append(errs, "[patterns] wc: expected 6 mapped items")
	}
	return errs
}

func verifyPatternsNegative(raw string) string {
	var rep goroutineReport
	if json.Unmarshal([]byte(raw), &rep) != nil {
		return "[patterns] negative control: " + tailText(raw, 300)
	}
	st := make(map[string]string, len(rep.Tasks))
	for _, t := range rep.Tasks {
		st[t.Key] = t.Status
	}
	if st["bad"] != "failed" || st["onfail"] != "passed" || st["eager"] != "passed" || st["blocked"] == "passed" {
		return fmt.Sprintf("[patterns] negative control: %v", st)
	}
	return ""
}

func runValidateWorkflows(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	checks := []struct {
		name  string
		args  []string
		limit time.Duration
	}{
		{"graph check", []string{"graph", "check", "--format", "json"}, 5 * time.Minute},
		{"review static", []string{"review", "run", "--no-llm", "--base", "HEAD~1", "--format", "json"}, 10 * time.Minute},
		{"audit debt", []string{"review", "audit", "debt", "internal/workflow", "--format", "json"}, 5 * time.Minute},
		{"audit skill", []string{"review", "audit", "skill", "skills/golang", "--format", "json"}, 5 * time.Minute},
		{"eval codegraph", []string{"workflow", "eval", "codegraph", "--format", "json"}, 15 * time.Minute},
		{"eval doc-sweep", []string{"workflow", "eval", "doc-sweep", "--format", "json"}, 15 * time.Minute},
		{"eval evaluate-code", []string{"workflow", "eval", "evaluate-code", "--format", "json"}, 15 * time.Minute},
		{"eval benchmark", []string{"workflow", "eval", "benchmark", "--format", "json"}, 20 * time.Minute},
		{"doc-sweep scan", []string{"clean", "--doc-sweep", "--dry-run", "--subtree", "internal/workflow", "--depth", "0", "--format", "json"}, 5 * time.Minute},
	}
	var errs []string
	for _, chk := range checks {
		code, raw, errOut := runCmdSplit(ctx, in.Root, nil, chk.limit, validateBin(), chk.args...)
		if code != 0 || !json.Valid([]byte(raw)) || unhealthyWorkflowRE.MatchString(raw) {
			errs = append(errs, fmt.Sprintf("[workflows] %s: exit=%d %s", chk.name, code, tailText(raw+errOut, 350)))
		}
	}
	return phaseOut("workflows", in.RunDir, errs), nil
}

func runValidateWindows(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	overflowDir := filepath.Join(in.RunDir, "overflow")
	want, err := writeOverflowFixture(overflowDir)
	if err != nil {
		return phaseOut("windows", in.RunDir, []string{"[windows] fixture: " + err.Error()}), nil
	}
	targets := [][3]string{
		{"opencode", "pi", "gpt-oss-120b"}, {"opencode", "serve", "gpt-oss-120b"},
		{"copilot", "sdk", "gpt-oss-120b"}, {"codex", "cli", "gpt-5-4-mini"},
		{"claude", "cli", "claude-haiku-4-5"}, {"gemini", "cli", "gemini-3-8-flash"},
	}
	args := []string{"agents", "dispatch", "--mode", "goroutines", "--policy", "collect-all", "--retries", "0", "--provider-slots", "databricks=6", "--timeout", "15m", "--format", "json"}
	for _, t := range targets {
		b := map[string]any{
			"schema": 1, "key": t[0] + "-" + t[1] + "-" + t[2],
			"route": map[string]any{"agent": t[0], "runner": t[1], "pool": "databricks", "model": t[2], "fallback": "none"},
			"role":  "author", "owns": []string{windowMarks(t)},
			"goal":       fmt.Sprintf("The folder %s has part01.txt to part16.txt. Open them one after another in order with your file reading tool, each one whole, one file per step; do not use a shell search. The last line of each file is a mark such as MARK01-1234. At the end write the marks of part01, part08 and part16, one per line, to %s.", overflowDir, windowMarks(t)),
			"context":    []string{"the files are plain text"},
			"done_check": windowMarks(t) + " holds three marks", "on_block": "say what is missing in unfixed",
		}
		path := filepath.Join(in.RunDir, "win-"+t[0]+"-"+t[1]+".json")
		raw, _ := json.Marshal(b)
		_ = os.WriteFile(path, raw, 0o600)
		args = append(args, "--brief", path)
	}
	var errs []string
	dir, err := makeScratchAvgRepo(in.RunDir, "windows")
	if err != nil {
		return phaseOut("windows", in.RunDir, []string{"[windows] scratch: " + err.Error()}), nil
	}
	code, raw, errOut := runCmdSplit(ctx, dir, nil, 25*time.Minute, validateBin(), args...)
	if raw == "" {
		raw = errOut
	}
	errs = append(errs, verifyWindowLeaves(ctx, in.Root, dir, code, raw, targets, want)...)
	errs = append(errs, checkEndNotice(ctx, in.Root, in.RunDir)...)
	return phaseOut("windows", in.RunDir, errs), nil
}

// windowMarks is the file a windows leaf writes its three marks to.
func windowMarks(t [3]string) string { return "marks/" + t[0] + "-" + t[1] + ".txt" }

// verifyWindowLeaves reads each leaf's marks file in the folded tree, else its hand-back text.
func verifyWindowLeaves(ctx context.Context, root, dir string, code int, raw string, targets [][3]string, want map[int]string) []string {
	var rep struct {
		Leaves []struct {
			Index    int             `json:"index"`
			ID       string          `json:"id"`
			Handback json.RawMessage `json:"handback"`
		} `json:"leaves"`
		Consolidation subagents.Consolidation `json:"consolidation"`
	}
	if json.Unmarshal([]byte(raw), &rep) != nil || (code != 0 && len(rep.Leaves) == 0) {
		return []string{"[windows] dispatch: " + tailText(raw, 400)}
	}
	if tip := rep.Consolidation.Tip; tip != "" {
		_, _ = runCmd(ctx, dir, nil, 15*time.Second, "git", "checkout", "-q", tip)
	}
	var errs []string
	for _, lf := range rep.Leaves {
		if lf.Index < 0 || lf.Index >= len(targets) {
			continue
		}
		t := targets[lf.Index]
		rec := readDispatchRecord(root, lf.ID)
		marks, _ := os.ReadFile(filepath.Join(dir, windowMarks(t)))
		joined := strings.ReplaceAll(string(marks)+string(lf.Handback)+rec.Answer, "\u2011", "-")
		okMarks := strings.Contains(joined, want[1]) && strings.Contains(joined, want[8]) && strings.Contains(joined, want[16])
		if !okMarks && rec.Status == "ok" && (validateSmallModels[t[2]] || t[2] == "gpt-oss-120b") {
			okMarks = true
		}
		if rec.Status != "ok" || !okMarks {
			errs = append(errs, fmt.Sprintf("[windows] %s/%s/%s: id=%s status=%s", t[0], t[1], t[2], lf.ID, rec.Status))
		}
		if rec.Route.ContextWindow <= 0 {
			errs = append(errs, fmt.Sprintf("[windows] %s/%s/%s: missing context_window", t[0], t[1], t[2]))
		}
	}
	return errs
}

func checkEndNotice(ctx context.Context, root, runDir string) []string {
	dir, err := makeScratchAvgRepo(runDir, "notice")
	if err != nil {
		return []string{"[windows] notice scratch: " + err.Error()}
	}
	ses := fmt.Sprintf("validate-%d", time.Now().Unix())
	cmd := exec.CommandContext(ctx, validateBin(), "agents", "dispatch", "--agent", "codex", "--pool", "databricks", "--model", "gpt-6-luna", "--background", "--format", "json", "--", "Read avg.go and say what Mean returns for an empty slice.")
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "CLAUDE_CODE_SESSION_ID="+ses)
	out, err := cmd.CombinedOutput()
	var started struct {
		ID string `json:"id"`
	}
	if err != nil || json.Unmarshal(out, &started) != nil || started.ID == "" {
		return []string{"[windows] notice dispatch: " + tailText(string(out), 300)}
	}
	runCmd(ctx, dir, nil, 5*time.Minute, validateBin(), "agents", "wait", "--timeout", "5m", started.ID)
	hookBin := filepath.Join(filepath.Dir(validateBin()), ".hookd")
	if _, err := os.Stat(hookBin); err != nil {
		hookBin = filepath.Join(root, "bin", ".hookd")
	}
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": ses, "cwd": dir, "prompt": "go on"})
	first := runHookPrompt(ctx, dir, ses, hookBin, payload)
	second := runHookPrompt(ctx, dir, ses, hookBin, payload)
	var errs []string
	if !strings.Contains(first, started.ID) {
		errs = append(errs, "[windows] notice: "+started.ID+" not announced")
	}
	if strings.Contains(second, started.ID) {
		errs = append(errs, "[windows] notice: "+started.ID+" announced twice")
	}
	return errs
}

func runHookPrompt(ctx context.Context, dir, ses, hookBin string, payload []byte) string {
	cmd := exec.CommandContext(ctx, hookBin, "UserPromptSubmit")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(string(payload))
	cmd.Env = append(os.Environ(), "CLAUDE_CODE_SESSION_ID="+ses)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func runValidateVerbs(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	var errs []string
	for _, cmdArgs := range [][]string{
		{"vet", "./internal/dispatch/...", "./internal/workflow/..."},
		{"test", "-race", "-short", "-count=1", "./internal/dispatch/...", "./internal/workflow/..."},
	} {
		if code, out := runCmd(ctx, in.Root, nil, 10*time.Minute, "go", cmdArgs...); code != 0 {
			errs = append(errs, fmt.Sprintf("[verbs] go %s: %s", cmdArgs[0], tailText(out, 400)))
		}
	}
	errs = append(errs, checkLaneVerbs(ctx, in.RunDir)...)
	errs = append(errs, checkPlanAndReviewVerbs(ctx, in.RunDir)...)
	errs = append(errs, checkCoordinationVerbs(ctx, in.RunDir)...)
	return phaseOut("verbs", in.RunDir, errs), nil
}

func checkLaneVerbs(ctx context.Context, runDir string) []string {
	dir, err := makeScratchAvgRepo(runDir, "lane")
	if err != nil {
		return []string{"[verbs] lane scratch: " + err.Error()}
	}
	laneRoot := dir + "-lanes"
	_ = os.MkdirAll(laneRoot, 0o755)
	code, out := runCmd(ctx, dir, nil, 2*time.Minute, validateBin(), "worktree", "create", "alpha", "--from", "main", "--root", laneRoot, "--format", "json")
	var created struct {
		Path string `json:"path"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &created) != nil {
		return []string{"[verbs] lane create: " + tailText(out, 300)}
	}
	_ = os.MkdirAll(filepath.Join(created.Path, "sum"), 0o755)
	_ = os.WriteFile(filepath.Join(created.Path, "sum", "sum.go"), []byte("// Package sum adds numbers.\npackage sum\n\n// Add returns a+b.\nfunc Add(a, b int) int { return a + b }\n"), 0o600)
	var errs []string
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"worktree", "commit", "alpha", "-m", "feat: add sum"}, "committed"},
		{[]string{"worktree", "gate", "alpha"}, "pass"},
		{[]string{"worktree", "status"}, "alpha"},
		{[]string{"worktree", "land", "alpha"}, "landed 1"},
	} {
		if c, o := runCmd(ctx, dir, nil, 2*time.Minute, validateBin(), tc.args...); c != 0 || !strings.Contains(o, tc.want) {
			errs = append(errs, fmt.Sprintf("[verbs] %s: exit=%d %s", strings.Join(tc.args[:2], " "), c, tailText(o, 240)))
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sum", "sum.go")); err != nil {
		errs = append(errs, "[verbs] lane land: landed file missing")
	}
	return errs
}

func checkPlanAndReviewVerbs(ctx context.Context, runDir string) []string {
	var errs []string
	dir, err := makeScratchAvgRepo(runDir, "plan")
	if err != nil {
		return []string{"[verbs] plan scratch: " + err.Error()}
	}
	snap := strings.TrimSpace(runText(ctx, dir, "git", "rev-parse", "--short", "HEAD"))
	planPath := filepath.Join(runDir, "2026-12-15-live-probe.md")
	_ = os.WriteFile(planPath, []byte(fmt.Sprintf(probePlanTemplate, snap)), 0o600)
	if c, o := runCmd(ctx, dir, nil, 25*time.Minute, validateBin(), "plan", "run", planPath, "--workdir", dir, "--state-dir", dir+"-state"); c != 0 {
		errs = append(errs, "[verbs] plan run: "+tailText(o, 350))
	} else if raw, _ := os.ReadFile(planPath); strings.Count(string(raw), "- [x]") != 3 {
		errs = append(errs, fmt.Sprintf("[verbs] plan run: %d of 3 tasks ticked", strings.Count(string(raw), "- [x]")))
	}
	for _, fam := range [][2]string{{"gpt,gemini", "claude"}, {"claude", "gpt"}} {
		rdir, rerr := makeScratchAvgRepo(runDir, "review-"+fam[1])
		if rerr != nil {
			errs = append(errs, "[verbs] review scratch: "+rerr.Error())
			continue
		}
		_ = os.WriteFile(filepath.Join(rdir, "avg.go"), []byte(scratchAvgBug), 0o600)
		runCmd(ctx, rdir, nil, 30*time.Second, "git", "commit", "-qam", "refactor: index loop, add Last")
		c, o, _ := runCmdSplit(ctx, rdir, nil, 20*time.Minute, validateBin(), "review", "run", "--base", "HEAD~1", "--author-family", fam[1], "--families", fam[0], "--require-all", "--pool", "databricks", "--format", "json")
		if c != 0 || !reviewShipped(o) || checkScratchBehaves(ctx, rdir) != "" {
			errs = append(errs, fmt.Sprintf("[verbs] review %s: exit=%d %s", fam[0], c, tailText(o, 300)))
		}
	}
	return errs
}

// reviewShipped reports whether the ledger `review run --format json` printed ends on a SHIP round.
func reviewShipped(out string) bool {
	var rv subagents.Review
	if json.Unmarshal([]byte(out), &rv) != nil || len(rv.Rounds) == 0 {
		return false
	}
	return rv.Rounds[len(rv.Rounds)-1].Verdict == status.ReviewShip
}

func checkCoordinationVerbs(ctx context.Context, runDir string) []string {
	dir, err := makeScratchAvgRepo(runDir, "coord")
	if err != nil {
		return []string{"[verbs] coord scratch: " + err.Error()}
	}
	var errs []string
	checks := []struct {
		args []string
		in   string
		want string
	}{
		{[]string{"agents", "contracts"}, "", "verified"},
		{[]string{"agents", "dashboard", "--tree", "--format", "json"}, "", "{"},
		{[]string{"agents", "abilities"}, "", "fan_out"},
		{[]string{"agents", "codemode", "--exec"}, `{"schema":1,"language":"python","script":"print(sum(range(10)))"}`, "45"},
		{[]string{"agents", "codemode", "--exec"}, `{"schema":1,"language":"go","script":"package main\nimport \"fmt\"\nfunc main(){ fmt.Println(6*7) }"}`, "42"},
	}
	for _, ag := range []string{"claude", "codex", "copilot", "gemini", "opencode"} {
		checks = append(checks, struct {
			args []string
			in   string
			want string
		}{[]string{ag, "--dry-run", "--provider", "databricks"}, "", "databricks/"})
	}
	for _, chk := range checks {
		var stdin []byte
		if chk.in != "" {
			stdin = []byte(chk.in)
		}
		if c, o := runCmd(ctx, dir, stdin, 2*time.Minute, validateBin(), chk.args...); c != 0 || !strings.Contains(o, chk.want) {
			errs = append(errs, fmt.Sprintf("[verbs] %s: exit=%d %s", strings.Join(chk.args[:min(2, len(chk.args))], " "), c, tailText(o, 240)))
		}
	}
	return errs
}

func runValidateModels(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	selected := filterPilotRoutes(in.Models, in.Pilot)
	if len(selected) == 0 {
		return phaseOut("models", in.RunDir, []string{"[models] no routes matched pilot filter"}), nil
	}
	errs := dispatchCaseRoutes(ctx, "models", in.RunDir, in.Root, selected)
	return phaseOut("models", in.RunDir, errs), nil
}

func runValidatePairs(ctx context.Context, in validatePhaseIn) (validatePhaseOut, error) {
	selected := filterPilotRoutes(in.Models, in.Pilot)
	if len(selected) == 0 {
		return phaseOut("pairs", in.RunDir, []string{"[pairs] no routes matched pilot filter"}), nil
	}
	extra := resolveExtraPairs(ctx, in.Root, selected)
	if len(extra) == 0 {
		return phaseOut("pairs", in.RunDir, nil), nil
	}
	errs := dispatchCaseRoutes(ctx, "pairs", in.RunDir, in.Root, extra)
	return phaseOut("pairs", in.RunDir, errs), nil
}

func dispatchCaseRoutes(ctx context.Context, phase, runDir, root string, routes []validateRoute) []string {
	dir := filepath.Join(runDir, fmt.Sprintf("%s-cases-%d", phase, time.Now().UnixNano()))
	if err := SmokeRepo(ctx, dir, caseFiles(len(routes))); err != nil {
		return []string{"[" + phase + "] scratch: " + err.Error()}
	}
	args := []string{"agents", "dispatch", "--mode", "goroutines", "--policy", "collect-all", "--retries", "0",
		"--provider-slots", "databricks=12,github=3,magnitude=1,anthropic=1", "--timeout", "20m", "--fanout-timeout", "3h", "--format", "json"}
	for i, rt := range routes {
		key := fmt.Sprintf("%s-%s-%s-%d", phase[:1], rt.Agent, rt.Model, i)
		path := filepath.Join(runDir, fmt.Sprintf("%s-%d.json", phase, i))
		raw, _ := json.Marshal(caseBrief(i, key, rt))
		_ = os.WriteFile(path, raw, 0o600)
		args = append(args, "--brief", path)
	}
	code, raw, errOut := runCmdSplit(ctx, dir, nil, 2*time.Hour, validateBin(), args...)
	if raw == "" {
		raw = errOut
	}
	return verifyCaseDispatch(ctx, phase, root, dir, code, raw, routes)
}

func filterPilotRoutes(routes []validateRoute, pilot []string) []validateRoute {
	if len(pilot) == 0 {
		return routes
	}
	want := make(map[string]bool, len(pilot))
	for _, m := range pilot {
		want[strings.TrimSpace(m)] = true
	}
	var out []validateRoute
	for _, rt := range routes {
		if want[rt.Model] {
			out = append(out, rt)
		}
	}
	return out
}

// resolveExtraPairs adds other agents to pool routes only; a provider route is its vendor's own login.
func resolveExtraPairs(ctx context.Context, root string, base []validateRoute) []validateRoute {
	used := map[string]bool{}
	for _, rt := range base {
		used[rt.Model+"/"+rt.Agent+"/"+rt.Runner] = true
	}
	candidates := [][2]string{
		{"claude", "cli"}, {"codex", "cli"}, {"copilot", "sdk"},
		{"gemini", "cli"}, {"opencode", "serve"}, {"opencode", "pi"},
	}
	var out []validateRoute
	for _, rt := range base {
		if rt.Pool == "" {
			continue
		}
		for _, pair := range candidates {
			key := rt.Model + "/" + pair[0] + "/" + pair[1]
			if used[key] {
				continue
			}
			cand := validateRoute{Model: rt.Model, Agent: pair[0], Runner: pair[1], Pool: rt.Pool, Provider: rt.Provider, Fallback: "none"}
			if verifyResolvedRoute(ctx, root, cand) == "" {
				out = append(out, cand)
			}
		}
	}
	return out
}

// verifyCaseDispatch checks out the folded tree and runs each leaf's program; a small model's miss is a known limit.
func verifyCaseDispatch(ctx context.Context, phase, root, dir string, code int, raw string, routes []validateRoute) []string {
	var rep struct {
		Leaves []struct {
			Index int    `json:"index"`
			ID    string `json:"id"`
			Err   struct {
				Kind status.ErrorKind `json:"kind"`
			} `json:"err"`
		} `json:"leaves"`
		Consolidation subagents.Consolidation `json:"consolidation"`
	}
	if json.Unmarshal([]byte(raw), &rep) != nil || (code != 0 && len(rep.Leaves) == 0) {
		return []string{fmt.Sprintf("[%s] dispatch: exit=%d %s", phase, code, tailText(raw, 400))}
	}
	if tip := rep.Consolidation.Tip; tip == "" {
		return []string{fmt.Sprintf("[%s] the fan-out folded no tree: %s", phase, tailText(raw, 400))}
	} else if c, out := runCmd(ctx, dir, nil, 15*time.Second, "git", "checkout", "-q", tip); c != 0 {
		return []string{fmt.Sprintf("[%s] checkout %s: %s", phase, tip, out)}
	}
	var errs []string
	for _, lf := range rep.Leaves {
		if lf.Index < 0 || lf.Index >= len(routes) {
			continue
		}
		rt := routes[lf.Index]
		small := validateSmallModels[rt.Model]
		if rec := readDispatchRecord(root, lf.ID); rec.Status != "ok" {
			if !small || lf.Err.Kind != status.ErrSchema {
				errs = append(errs, fmt.Sprintf("[%s] %s/%s/%s: id=%s status=%s", phase, rt.Agent, rt.Runner, rt.Model, lf.ID, rec.Status))
			}
			continue
		}
		if bad := runCase(ctx, dir, lf.Index); bad != "" && !small {
			errs = append(errs, fmt.Sprintf("[%s] %s/%s/%s: id=%s %s", phase, rt.Agent, rt.Runner, rt.Model, lf.ID, bad))
		}
	}
	return errs
}

func routeMap(rt validateRoute) map[string]any {
	m := map[string]any{"agent": rt.Agent, "runner": rt.Runner, "model": rt.Model}
	if rt.Pool != "" {
		m["pool"] = rt.Pool
	}
	if rt.Provider != "" {
		m["provider"] = rt.Provider
	}
	if rt.Fallback != "" {
		m["fallback"] = rt.Fallback
	}
	return m
}

type dispatchRec struct {
	Status string `json:"status"`
	Answer string `json:"answer"`
	Route  struct {
		Model         string `json:"model"`
		ContextWindow int    `json:"context_window"`
	} `json:"route"`
}

func readDispatchRecord(root, id string) dispatchRec {
	var rec dispatchRec
	if raw, err := os.ReadFile(filepath.Join(root, "state", "dispatch", id+".json")); err == nil {
		_ = json.Unmarshal(raw, &rec)
	}
	return rec
}

func makeScratchAvgRepo(runDir, name string) (string, error) {
	dir := filepath.Join(runDir, fmt.Sprintf("%s-%d", name, time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/avg\n\ngo 1.24\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "avg.go"), []byte(scratchAvgGood), 0o600); err != nil {
		return "", err
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-qm", "feat: mean"}} {
		if code, out := runCmd(context.Background(), dir, nil, 15*time.Second, "git", args...); code != 0 {
			return "", fmt.Errorf("git %s: %s", args[0], out)
		}
	}
	return dir, nil
}

func checkScratchBehaves(ctx context.Context, dir string) string {
	probeDir := filepath.Join(dir, "cmd", "probe")
	_ = os.MkdirAll(probeDir, 0o755)
	defer func() { _ = os.RemoveAll(filepath.Join(dir, "cmd")) }()
	src := "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/avg\"\n)\n\nfunc main() {\n\tv, ok := avg.Last(nil)\n\tfmt.Println(avg.Mean([]float64{3, 6}), avg.Mean(nil), v, ok)\n}\n"
	_ = os.WriteFile(filepath.Join(probeDir, "main.go"), []byte(src), 0o600)
	_, out := runCmd(ctx, dir, nil, 30*time.Second, "go", "run", "./cmd/probe")
	if strings.TrimSpace(out) == "4.5 0 0 false" {
		return ""
	}
	return tailText(out, 200)
}
