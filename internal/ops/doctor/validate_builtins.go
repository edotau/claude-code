package doctor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/workflow"
)

type validatePreflightIn struct {
	Phases workflow.StringList `json:"phases"`
	Pilot  workflow.StringList `json:"pilot"`
	Root   string              `json:"root"`
}

type validateRoute struct {
	Model    string `json:"model"`
	Agent    string `json:"agent"`
	Runner   string `json:"runner"`
	Pool     string `json:"pool,omitempty"`
	Provider string `json:"provider,omitempty"`
	Fallback string `json:"fallback,omitempty"`
}

type validatePreflightOut struct {
	Root         string            `json:"root"`
	Head         string            `json:"head"`
	RunDir       string            `json:"run_dir"`
	ModelCount   int               `json:"model_count"`
	Models       []validateRoute   `json:"models"`
	Homes        map[string]string `json:"homes"`
	ErrorCount   int               `json:"error_count"`
	Errors       []string          `json:"errors"`
	RunPatterns  bool              `json:"run_patterns"`
	RunWindows   bool              `json:"run_windows"`
	RunVerbs     bool              `json:"run_verbs"`
	RunWorkflows bool              `json:"run_workflows"`
	RunModels    bool              `json:"run_models"`
	RunPairs     bool              `json:"run_pairs"`
}

type validatePhaseIn struct {
	Root   string              `json:"root"`
	RunDir string              `json:"run_dir"`
	Models []validateRoute     `json:"models"`
	Pilot  workflow.StringList `json:"pilot"`
}

type validatePhaseOut struct {
	Phase      string   `json:"phase"`
	Passed     bool     `json:"passed"`
	ErrorCount int      `json:"error_count"`
	Errors     []string `json:"errors"`
	Summary    string   `json:"summary"`
}

type validateGateIn struct {
	Root   string            `json:"root"`
	Head   string            `json:"head"`
	RunDir string            `json:"run_dir"`
	Homes  map[string]string `json:"homes"`
}

type validateGateOut struct {
	Passed     bool     `json:"passed"`
	ErrorCount int      `json:"error_count"`
	Head       string   `json:"head"`
	Errors     []string `json:"errors"`
	Summary    string   `json:"summary"`
}

var (
	validateHomes = []string{
		".codex/config.toml", ".copilot/mcp-config.json",
		".gemini/antigravity-cli/settings.json", ".config/opencode/opencode.jsonc", ".claude/settings.json",
	}
	validateSmallModels = map[string]bool{
		"gemma-3-12b": true, "gpt-oss-20b": true, "llama-4-maverick": true,
		"meta-llama-3-1-8b-instruct": true, "meta-llama-3-3-70b-instruct": true,
		"gpt-5-nano": true, "qwen3-next-80b-a3b-instruct": true,
	}
)

// RegisterValidateBuiltins binds the deterministic validation workflow stages onto reg.
func RegisterValidateBuiltins(reg *workflow.Registry) {
	workflow.RegisterTyped(reg, "validate.preflight", "verify binary, mods, proxy, Databricks, model routes, and home hashes", runValidatePreflight)
	workflow.RegisterTyped(reg, "validate.patterns", "run deterministic run_goroutines DAG pattern and negative-control suite", runValidatePatterns)
	workflow.RegisterTyped(reg, "validate.windows", "validate context-window compaction, middle handoff, and end notices", runValidateWindows)
	workflow.RegisterTyped(reg, "validate.verbs", "validate dispatch, lane, plan, review, swarm, live, and coordination verbs", runValidateVerbs)
	workflow.RegisterTyped(reg, "validate.workflows", "validate graph check, static review, audits, evals, and doc-sweep", runValidateWorkflows)
	workflow.RegisterTyped(reg, "validate.models", "validate model audit DAG, cross-checks, and consolidated tree build/test", runValidateModels)
	workflow.RegisterTyped(reg, "validate.pairs", "validate extra agent-runner-model routes against planted Go cases", runValidatePairs)
	workflow.RegisterTyped(reg, "validate.gate", "verify home-config invariance and aggregate validation phase outcomes", runValidateGate)
}

func runValidatePreflight(ctx context.Context, in validatePreflightIn) (validatePreflightOut, error) {
	root, err := workflow.RepoRoot(in.Root)
	if err != nil {
		return validatePreflightOut{}, err
	}
	runDir, err := os.MkdirTemp("", "claude-code-validate-*")
	if err != nil {
		return validatePreflightOut{}, err
	}
	head := strings.TrimSpace(runText(ctx, root, "git", "rev-parse", "--short=12", "HEAD"))
	out := validatePreflightOut{
		Root: root, Head: head, RunDir: runDir, Homes: snapshotHomes(), Errors: []string{},
	}
	applyPhaseFlags(&out, in.Phases)
	errs := checkPreflightHealth(ctx, root, head)
	models, routeErrs := resolveValidateMatrix(ctx, root)
	errs = append(errs, routeErrs...)
	out.Models, out.ModelCount = workflow.NonNil(models), len(models)
	out.Errors, out.ErrorCount = workflow.NonNil(errs), len(errs)
	recordValidateErrors(runDir, errs)
	return out, nil
}

func applyPhaseFlags(out *validatePreflightOut, phases []string) {
	if len(phases) == 0 {
		phases = []string{"preflight", "patterns", "workflows"}
	}
	all := slices.Contains(phases, "all")
	has := func(p string) bool { return all || slices.Contains(phases, p) }
	out.RunPatterns, out.RunWindows = has("patterns"), has("windows")
	out.RunVerbs, out.RunWorkflows = has("verbs"), has("workflows")
	out.RunModels, out.RunPairs = has("models"), has("pairs")
}

func checkPreflightHealth(ctx context.Context, root, head string) []string {
	var errs []string
	verFields := strings.Fields(runText(ctx, root, validateBin(), "version"))
	if len(verFields) == 0 || verFields[len(verFields)-1] != head {
		errs = append(errs, fmt.Sprintf("[preflight] binary: installed %q != HEAD %q", strings.Join(verFields, " "), head))
	}
	if code, out := runCmd(ctx, root, nil, 60*time.Second, validateBin(), "doctor", "mods", "--all", "--format", "json"); code != 0 || strings.Contains(out, `"status": "fail"`) {
		errs = append(errs, "[preflight] mods: "+headText(out, 300))
	}
	if _, out := runCmd(ctx, root, nil, 15*time.Second, validateBin(), "gateway", "proxy", "--status"); !strings.Contains(out, "proxy: up") {
		errs = append(errs, "[preflight] proxy: down")
	}
	_, dbxOut := runCmd(ctx, root, nil, 3*time.Minute, validateBin(), "databricks", "check")
	for _, prof := range []string{"dev", "prod", "qa"} {
		re := regexp.MustCompile(`(?m)^` + prof + ` .* ok\s*$`)
		if !re.MatchString(dbxOut) {
			errs = append(errs, "[preflight] databricks "+prof+": "+tailText(dbxOut, 300))
		}
	}
	return errs
}

func resolveValidateMatrix(ctx context.Context, root string) ([]validateRoute, []string) {
	var errs []string
	_, raw, _ := runCmdSplit(ctx, root, nil, 60*time.Second, validateBin(), "gateway", "models", "--format", "json")
	var table struct {
		Rows []struct {
			ModelID  string `json:"model_id"`
			Provider string `json:"provider"`
			Served   string `json:"served"`
			Ready    bool   `json:"ready"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(raw), &table); err != nil {
		return nil, []string{"[preflight] gateway models: " + err.Error()}
	}
	byModel := map[string]map[string]bool{}
	for _, r := range table.Rows {
		if !r.Ready || strings.HasPrefix(r.Served, "system.ai.") {
			continue
		}
		if byModel[r.ModelID] == nil {
			byModel[r.ModelID] = map[string]bool{}
		}
		byModel[r.ModelID][r.Provider] = true
	}
	routes := pickCatalogRoutes(byModel)
	for _, rt := range routes {
		if msg := verifyResolvedRoute(ctx, root, rt); msg != "" {
			errs = append(errs, msg)
		}
	}
	return routes, errs
}

func pickCatalogRoutes(byModel map[string]map[string]bool) []validateRoute {
	var cat struct {
		Models []struct {
			ID     string `json:"id"`
			Family string `json:"family"`
			Wire   string `json:"wire"`
		} `json:"models"`
	}
	_ = json.Unmarshal(assets.ModelDefaults(), &cat)
	slices.SortFunc(cat.Models, func(a, b struct {
		ID     string `json:"id"`
		Family string `json:"family"`
		Wire   string `json:"wire"`
	}) int {
		return strings.Compare(a.ID, b.ID)
	})
	counts := map[string]int{}
	var out []validateRoute
	for _, m := range cat.Models {
		if rt, ok := chooseModelRoute(m.ID, m.Family, m.Wire, byModel[m.ID], counts); ok {
			out = append(out, rt)
		}
	}
	return out
}

func chooseModelRoute(id, family, wire string, provs map[string]bool, counts map[string]int) (validateRoute, bool) {
	switch {
	case provs["databricks"]:
		counts[family]++
		n := counts[family]
		ag, ru := pickDatabricksAgent(id, wire, n)
		return validateRoute{Model: id, Agent: ag, Runner: ru, Pool: "databricks"}, true
	case provs["github"]:
		return validateRoute{Model: id, Agent: "copilot", Runner: "sdk", Provider: "github"}, true
	case provs["magnitude"]:
		return validateRoute{Model: id, Agent: "opencode", Runner: "pi", Provider: "magnitude"}, true
	case provs["anthropic"]:
		return validateRoute{Model: id, Agent: "claude", Runner: "cli", Provider: "anthropic"}, true
	}
	return validateRoute{}, false
}

func pickDatabricksAgent(id, wire string, n int) (string, string) {
	switch wire {
	case "anthropic":
		pairs := [][2]string{{"claude", "cli"}, {"opencode", "serve"}, {"copilot", "sdk"}}
		p := pairs[n%len(pairs)]
		return p[0], p[1]
	case "responses":
		pairs := [][2]string{{"codex", "cli"}, {"codex", "cli"}, {"copilot", "sdk"}, {"opencode", "serve"}}
		p := pairs[n%len(pairs)]
		return p[0], p[1]
	case "gemini":
		pairs := [][2]string{{"gemini", "cli"}, {"opencode", "pi"}}
		p := pairs[n%len(pairs)]
		return p[0], p[1]
	}
	if validateSmallModels[id] {
		return "opencode", "pi"
	}
	if n%2 == 0 {
		return "opencode", "serve"
	}
	return "opencode", "pi"
}

func verifyResolvedRoute(ctx context.Context, root string, rt validateRoute) string {
	args := []string{"gateway", "resolve", rt.Agent, "--model", rt.Model, "--runner", rt.Runner, "--format", "json"}
	if rt.Pool != "" {
		args = append(args, "--pool", rt.Pool)
	} else if rt.Provider != "" {
		args = append(args, "--provider", rt.Provider)
	}
	if rt.Fallback != "" {
		args = append(args, "--fallback", rt.Fallback)
	}
	_, raw, _ := runCmdSplit(ctx, root, nil, 30*time.Second, validateBin(), args...)
	var doc struct {
		Hops []struct {
			Agent         string `json:"agent"`
			Model         string `json:"model"`
			ContextWindow int    `json:"context_window"`
			Route         *struct {
				Agent         string `json:"agent"`
				Model         string `json:"model"`
				ContextWindow int    `json:"context_window"`
			} `json:"route"`
		} `json:"hops"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || len(doc.Hops) == 0 {
		return fmt.Sprintf("[preflight] %s via %s/%s: no route: %s", rt.Model, rt.Agent, rt.Runner, headText(doc.Reason+raw, 240))
	}
	h := doc.Hops[0]
	agent, model, cw := h.Agent, h.Model, h.ContextWindow
	if h.Route != nil {
		agent, model, cw = h.Route.Agent, h.Route.Model, h.Route.ContextWindow
	}
	if cw <= 0 {
		return fmt.Sprintf("[preflight] %s: route names no context_window", rt.Model)
	}
	if agent != "" && agent != rt.Agent {
		return fmt.Sprintf("[preflight] %s: lead hop agent is %s, want %s", rt.Model, agent, rt.Agent)
	}
	if model != rt.Model {
		return fmt.Sprintf("[preflight] %s: lead hop is %s", rt.Model, model)
	}
	return ""
}

func runValidateGate(_ context.Context, in validateGateIn) (validateGateOut, error) {
	errs := loadValidateErrors(in.RunDir)
	for file, want := range in.Homes {
		if got := hashHomeFile(file); got != want {
			errs = append(errs, fmt.Sprintf("[homes] %s: changed during validation", file))
		}
	}
	if in.RunDir != "" {
		removeRun(in.RunDir)
	}
	out := validateGateOut{
		Passed:     len(errs) == 0,
		ErrorCount: len(errs),
		Head:       in.Head,
		Errors:     workflow.NonNil(errs),
		Summary:    fmt.Sprintf("RESULT errors=%d head=%s", len(errs), in.Head),
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("validate failed: %d error(s): %s", len(errs), strings.Join(errs, "; "))
	}
	return out, nil
}

// removeRun deletes the run folder, its scratch repositories' linked worktrees, and their pool folders once empty.
func removeRun(runDir string) {
	links, _ := filepath.Glob(filepath.Join(runDir, "*", ".git", "worktrees", "*", "gitdir"))
	for _, link := range links {
		if raw, err := os.ReadFile(link); err == nil && filepath.IsAbs(strings.TrimSpace(string(raw))) {
			_ = os.RemoveAll(filepath.Dir(strings.TrimSpace(string(raw))))
		}
	}
	repos, _ := filepath.Glob(filepath.Join(runDir, "*", ".git"))
	for _, repo := range repos {
		if pool, err := lane.DefaultRoot(filepath.Dir(repo)); err == nil {
			_ = os.Remove(pool)
		}
	}
	_ = os.RemoveAll(runDir)
}

func validateBin() string {
	if env := strings.TrimSpace(os.Getenv("CC")); env != "" {
		return env
	}
	if exe, err := os.Executable(); err == nil && filepath.Base(exe) == "claude-code" {
		return exe
	}
	return "claude-code"
}

func snapshotHomes() map[string]string {
	out := make(map[string]string, len(validateHomes))
	for _, rel := range validateHomes {
		out[rel] = hashHomeFile(rel)
	}
	return out
}

func hashHomeFile(rel string) string {
	raw, err := os.ReadFile(filepath.Join(UserHome(), filepath.FromSlash(rel)))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func recordValidateErrors(runDir string, errs []string) {
	if runDir == "" || len(errs) == 0 {
		return
	}
	path := filepath.Join(runDir, "errors.log")
	for _, e := range errs {
		_ = fsx.AppendLine(path, []byte(e), 0o600)
	}
}

func loadValidateErrors(runDir string) []string {
	raw, err := os.ReadFile(filepath.Join(runDir, "errors.log"))
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func runText(ctx context.Context, dir, name string, args ...string) string {
	_, out := runCmd(ctx, dir, nil, 30*time.Second, name, args...)
	return out
}

func runCmd(ctx context.Context, dir string, stdin []byte, limit time.Duration, name string, args ...string) (int, string) {
	code, out, errOut := runCmdSplit(ctx, dir, stdin, limit, name, args...)
	if errOut == "" {
		return code, out
	}
	if out == "" {
		return code, errOut
	}
	return code, out + "\n" + errOut
}

func runCmdSplit(ctx context.Context, dir string, stdin []byte, limit time.Duration, name string, args ...string) (int, string, string) {
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(tctx, name, args...)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode(), stdout.String(), stderr.String()
		}
		return 1, stdout.String(), stderr.String() + "\n" + err.Error()
	}
	return 0, stdout.String(), stderr.String()
}

func headText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func tailText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func phaseOut(phase, runDir string, errs []string) validatePhaseOut {
	recordValidateErrors(runDir, errs)
	return validatePhaseOut{
		Phase:      phase,
		Passed:     len(errs) == 0,
		ErrorCount: len(errs),
		Errors:     workflow.NonNil(errs),
		Summary:    fmt.Sprintf("%s: errors=%d", phase, len(errs)),
	}
}
