package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// smokeRun is one smoke check: this binary, a temp folder for its repositories, and the model picked per need.
type smokeRun struct {
	self, root string
	programs   []doctor.SmokeProgram
	pick       smokeModels
}

// smokeStep is one area proved on real models; an error names what did not hold.
type smokeStep struct {
	name string
	run  func(smokeRun, context.Context) error
}

var smokeSteps = []smokeStep{
	{"every agent fixes a planted bug in its own worktree, and the folded tree is right", smokeRun.fanOut},
	{"a reviewer fixes what it finds", smokeRun.review},
	{"a run past its context window compacts and reports", smokeRun.window},
	{"the OpenCode middle works through a Pi worker on the chosen model", smokeRun.middle},
	{"a background run is waited for, announced, canceled and taken over", smokeRun.background},
	{"a live session is steered and closed", smokeRun.live},
}

// smokeHomes are the owner's files that no dispatch may change.
var smokeHomes = []string{".codex/config.toml", ".copilot/mcp-config.json", ".gemini/antigravity-cli/settings.json",
	".config/opencode/opencode.jsonc", ".claude/settings.json"}

// checkSmoke proves the dispatch paths end to end on real models in temp repositories.
func checkSmoke(ctx context.Context) []doctor.Finding {
	fail := func(what string, err error) []doctor.Finding {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: what, Detail: err.Error()}}
	}
	self, err := os.Executable()
	if err != nil {
		return fail("own binary path unknown", err)
	}
	root, err := os.MkdirTemp("", "smoke-")
	if err != nil {
		return fail("no temp folder", err)
	}
	s := smokeRun{self: self, root: root}
	if s.programs, err = doctor.SmokePrograms(); err != nil {
		return fail("planted programs unreadable", err)
	}
	if s.pick, err = pickSmokeModels(ctx, self); err != nil {
		return fail("no models to run", err)
	}
	before := homeState(ctx)
	out, _ := parallel.Map(ctx, doctor.LiveWorkers, smokeSteps, func(ctx context.Context, st smokeStep) (doctor.Finding, error) {
		start := time.Now()
		if err := st.run(s, ctx); err != nil {
			return doctor.Finding{Status: doctor.StatusFail, Summary: st.name, Detail: err.Error() + " (files kept in " + root + ")"}, nil
		}
		return doctor.Finding{Status: doctor.StatusOK, Summary: st.name + " (" + time.Since(start).Round(time.Second).String() + ")"}, nil
	})
	if after := homeState(ctx); after != before {
		out = append(out, doctor.Finding{Status: doctor.StatusFail, Summary: "a run changed the agents' home configs or the main checkout"})
	}
	if !slices.ContainsFunc(out, func(f doctor.Finding) bool { return f.Status == doctor.StatusFail }) {
		removeSmoke(context.WithoutCancel(ctx), root)
	}
	return out
}

// removeSmoke deletes the temp repositories and the worktrees their fan-outs kept warm in the shared lane root.
func removeSmoke(ctx context.Context, root string) {
	repos, _ := filepath.Glob(filepath.Join(root, "*"))
	for _, repo := range repos {
		trees, err := gitx.WorktreeList(ctx, repo)
		if err != nil || len(trees) < 2 {
			continue
		}
		for _, tree := range trees[1:] {
			_ = gitx.WorktreeRemove(ctx, repo, tree.Path, true)
		}
		_ = os.Remove(filepath.Dir(trees[1].Path))
	}
	_ = os.RemoveAll(root)
}

// homeState sums the owner's agent configs and the main checkout's changes.
func homeState(ctx context.Context) string {
	home, _ := os.UserHomeDir()
	sum := sha256.New()
	for _, name := range smokeHomes {
		raw, _ := os.ReadFile(filepath.Join(home, name))
		fmt.Fprintf(sum, "%s %x\n", name, sha256.Sum256(raw))
	}
	changed, _ := proc.Git(ctx, paths.ConfigDir(), "status", "--porcelain")
	fmt.Fprintf(sum, "%v", changed)
	return fmt.Sprintf("%x", sum.Sum(nil))
}

// smokeModels are the models the steps run on, picked from the catalog and what the workspaces serve.
type smokeModels struct {
	edits []route.Overlay
	fast  route.ModelID
	small models.ModelMeta
}

// smokeCells are the agent, runner and wire of each editing run; fixed asks for a model with a fixed effort.
var smokeCells = []struct {
	agent  route.AgentID
	runner route.Runner
	wire   route.Wire
	fixed  bool
}{
	{route.AgentClaude, route.RunnerCLI, route.WireAnthropic, false},
	{route.AgentCodex, route.RunnerCLI, route.WireResponses, false},
	{route.AgentCopilot, route.RunnerSDK, route.WireResponses, false},
	{route.AgentGemini, route.RunnerCLI, route.WireGemini, false},
	{route.AgentOpencode, route.RunnerServe, route.WireOpenAI, false},
	{route.AgentOpencode, route.RunnerPi, route.WireAnthropic, false},
	{route.AgentOpencode, route.RunnerPi, route.WireResponses, true},
	{route.AgentOpencode, route.RunnerPi, route.WireGemini, false},
}

func pickSmokeModels(ctx context.Context, self string) (smokeModels, error) {
	var listed struct {
		Rows []struct {
			Provider route.ProviderID `json:"provider"`
			Model    route.ModelID    `json:"model_id"`
			Ready    bool             `json:"ready"`
		} `json:"rows"`
	}
	if err := doctor.SelfJSON(ctx, self, &listed, "gateway", "models", "--format", "json"); err != nil {
		return smokeModels{}, err
	}
	cat, err := models.DefaultCatalog()
	if err != nil {
		return smokeModels{}, err
	}
	var served []models.ModelMeta
	for _, id := range cat.IDs() {
		for _, row := range listed.Rows {
			if meta, ok := cat.Lookup(id); ok && row.Ready && row.Model == id && row.Provider == route.ProviderDatabricks {
				served = append(served, meta)
				break
			}
		}
	}
	slices.SortStableFunc(served, func(a, b models.ModelMeta) int { return cmp.Compare(smokeRank(a), smokeRank(b)) })
	var out smokeModels
	for _, c := range smokeCells {
		i := slices.IndexFunc(served, func(m models.ModelMeta) bool {
			return m.Wire == c.wire && m.Reasoning && !m.TextCalls && m.FixedEffort == c.fixed
		})
		if i < 0 {
			return out, fmt.Errorf("no served %s model for %s on %s", c.wire, c.agent, c.runner)
		}
		out.edits = append(out.edits, route.Overlay{Agent: c.agent, Runner: c.runner, Pool: "databricks", Model: served[i].ID})
	}
	out.fast = out.edits[0].Model
	for _, m := range served {
		if m.Reasoning && m.ContextWindow > 0 && (out.small.ContextWindow == 0 || m.ContextWindow < out.small.ContextWindow) {
			out.small = m
		}
	}
	return out, nil
}

// smokeRank orders models cheapest tier first; a row without a tier comes last.
func smokeRank(m models.ModelMeta) int {
	if i := slices.Index([]route.Tier{route.TierFast, route.TierStandard, route.TierDeep, route.TierFrontier}, m.Tier); i >= 0 {
		return i
	}
	return 9
}

// call runs this binary in dir and returns its stdout; a non-zero exit is an error with what it printed.
func (s smokeRun) call(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: s.self, Args: args, Env: append(os.Environ(), env...)})
	if err != nil {
		text := strings.TrimSpace(string(res.Stderr) + string(res.Stdout))
		return string(res.Stdout), fmt.Errorf("%s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, text[max(0, len(text)-600):])
	}
	return string(res.Stdout), nil
}

// repo makes a repository that holds the given programs.
func (s smokeRun) repo(ctx context.Context, name string, programs ...doctor.SmokeProgram) (string, error) {
	files := map[string]string{}
	for _, p := range programs {
		files[p.Name+"/main.go"] = p.Source
	}
	dir := filepath.Join(s.root, name)
	return dir, doctor.SmokeRepo(ctx, dir, files)
}

func (s smokeRun) fanOut(ctx context.Context) error {
	programs := s.programs[:min(len(s.programs), len(s.pick.edits))]
	dir, err := s.repo(ctx, "fanout", programs...)
	if err != nil {
		return err
	}
	for _, p := range programs {
		if p.Verify(ctx, dir) == nil {
			return fmt.Errorf("the planted program %s is already right, so it proves nothing", p.Name)
		}
	}
	args := []string{"agents", "dispatch", "--mode", "goroutines", "--policy", "collect-all", "--retries", "0", "--timeout", "8m", "--format", "json"}
	for i, p := range programs {
		ov := s.pick.edits[i]
		path := filepath.Join(s.root, p.Name+".json")
		raw, _ := json.Marshal(map[string]any{"schema": 1, "key": p.Name, "route": ov, "role": "author", "owns": []string{p.Name + "/main.go"},
			"goal":       "The program in " + p.Name + "/main.go breaks what the comment of one of its functions promises. Find the wrong line and correct it in place.",
			"context":    []string{"the comments are right and the code is wrong"},
			"done_check": "go run ./" + p.Name + " prints what the comments promise", "on_block": "say what is missing in unfixed"})
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return err
		}
		args = append(args, "--brief", path)
	}
	out, runErr := s.call(ctx, dir, nil, args...)
	var rep struct {
		Consolidation subagents.Consolidation `json:"consolidation"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		return errors.Join(runErr, err)
	}
	return s.foldedTree(ctx, dir, programs, rep.Consolidation, runErr)
}

// foldedTree runs every program on the folded commit; the checkout drops the same edits left uncommitted in the folder.
func (s smokeRun) foldedTree(
	ctx context.Context, dir string, programs []doctor.SmokeProgram, fold subagents.Consolidation, errs error,
) error {
	for _, g := range fold.Gate {
		if g.Verdict == status.VerdictFail {
			errs = errors.Join(errs, fmt.Errorf("gate %s failed: %s", g.Name, g.Evidence))
		}
	}
	if fold.Tip == "" {
		return errors.Join(errs, errors.New("the fan-out folded no tree"))
	}
	if _, err := proc.Git(ctx, dir, "checkout", "-q", "--force", fold.Tip); err != nil {
		return errors.Join(errs, err)
	}
	for i, p := range programs {
		if err := p.Verify(ctx, dir); err != nil {
			errs = errors.Join(errs, fmt.Errorf("%s on %s with %s: %w", s.pick.edits[i].Agent, s.pick.edits[i].Runner, s.pick.edits[i].Model, err))
		}
	}
	return errs
}

func (s smokeRun) review(ctx context.Context) error {
	p := s.programs[0]
	dir, err := s.repo(ctx, "review")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, p.Name), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, p.Name, "main.go"), []byte(p.Source), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "feat: add " + p.Name}} {
		if _, err := proc.Git(ctx, dir, args...); err != nil {
			return err
		}
	}
	_, err = s.call(ctx, dir, nil, "review", "run", "--base", "HEAD~1", "--author-family", "claude", "--families", "gpt",
		"--pool", "databricks", "--format", "json")
	return errors.Join(err, p.Verify(ctx, dir))
}

// window has the model with the smallest window read more text than it holds.
func (s smokeRun) window(ctx context.Context) error {
	dir := filepath.Join(s.root, "window")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	const parts = 12
	lines := s.pick.small.ContextWindow * 3 / 2 / parts / 20
	name := func(i int) string { return fmt.Sprintf("log-%d.txt", i*7919%997) }
	for i := 1; i <= parts; i++ {
		var b strings.Builder
		for n := range lines {
			fmt.Fprintf(&b, "%d row %d of part %d holds %d and %d\n", n, n*7919, i, n*104729%99991, n*1299709%99989)
		}
		last := "next: " + name(i+1)
		if i == parts {
			last = "end of the chain"
		}
		b.WriteString(last + "\n")
		if err := os.WriteFile(filepath.Join(dir, name(i)), []byte(b.String()), 0o600); err != nil {
			return err
		}
	}
	rec, err := s.dispatch(ctx, dir, nil, "--agent", "opencode", "--runner", "serve", "--model", string(s.pick.small.ID), "--timeout", "10m", "--",
		"Open "+name(1)+" with your file reading tool, whole, not with a shell command. Near its end a line names the next file. Open that "+
			"one the same way, and go on, one file per step, until a file says it is the end of the chain. Then say how many files you read "+
			"and name the last one.")
	if err != nil {
		return err
	}
	if rec.Route.ContextWindow != s.pick.small.ContextWindow {
		return fmt.Errorf("%s ran with a window of %d, the catalog says %d", rec.ID, rec.Route.ContextWindow, s.pick.small.ContextWindow)
	}
	events, err := os.ReadFile(filepath.Join(agents.DispatchDir(), string(rec.ID)+".events.jsonl"))
	if err == nil && !strings.Contains(string(events), "compaction") {
		err = fmt.Errorf("%s ended without filling its window, so no compaction was proved", rec.ID)
	}
	return err
}

// dispatch runs one dispatch to its end and returns its record; a run that did not end ok is an error.
func (s smokeRun) dispatch(ctx context.Context, dir string, env []string, args ...string) (subagents.Dispatch, error) {
	out, runErr := s.call(ctx, dir, env, append([]string{"agents", "dispatch", "--pool", "databricks", "--format", "json"}, args...)...)
	var res struct {
		Record subagents.Dispatch `json:"record"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return res.Record, errors.Join(runErr, err)
	}
	if res.Record.Status != status.DispatchOK {
		return res.Record, fmt.Errorf("%s ended %s: %s", res.Record.ID, res.Record.Status, res.Record.Error)
	}
	return res.Record, nil
}

func (s smokeRun) middle(ctx context.Context) error {
	p := s.programs[0]
	dir, err := s.repo(ctx, "middle", p)
	if err != nil {
		return err
	}
	rec, err := s.dispatch(ctx, dir, nil, "--agent", "opencode", "--runner", "pi", "--mode", "fan-out", "--model", string(s.pick.fast), "--timeout", "8m", "--",
		"The program in "+p.Name+"/main.go breaks what the comment of one of its functions promises. Correct the wrong line in place.")
	if err != nil {
		return err
	}
	records, _ := filepath.Glob(filepath.Join(agents.DispatchDir(), "*.json"))
	for _, path := range records {
		var kid subagents.Dispatch
		if raw, err := os.ReadFile(path); err != nil || json.Unmarshal(raw, &kid) != nil || kid.Trace.Parent != rec.ID {
			continue
		}
		if kid.Status == status.DispatchOK && kid.Route.Runner == route.RunnerPi && kid.Route.Model == s.pick.fast {
			return p.Verify(ctx, dir)
		}
	}
	return fmt.Errorf("%s ran no Pi worker on %s", rec.ID, s.pick.fast)
}

func (s smokeRun) background(ctx context.Context) error {
	dir, err := s.repo(ctx, "background", s.programs[0])
	if err != nil {
		return err
	}
	session := "smoke-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	start := func(prompt string) (string, error) {
		out, err := s.call(ctx, dir, []string{"CLAUDE_CODE_SESSION_ID=" + session}, "agents", "dispatch", "--pool", "databricks", "--agent", "codex",
			"--model", string(s.pick.edits[1].Model), "--background", "--format", "json", "--timeout", "6m", "--", prompt)
		var started struct {
			ID string `json:"id"`
		}
		return started.ID, errors.Join(err, json.Unmarshal([]byte(out), &started))
	}
	first, err := start("Read " + s.programs[0].Name + "/main.go and name the line of its main function.")
	if err != nil {
		return err
	}
	if _, err := s.call(ctx, dir, []string{"CLAUDE_CODE_SESSION_ID=other"}, "agents", "wait", "--timeout", "6m", first); err != nil {
		return err
	}
	told := coord.NewStore(paths.StateDir()).TakeFinished(session)
	if !slices.ContainsFunc(told, func(r coord.FinishedRun) bool { return string(r.ID) == first }) {
		return fmt.Errorf("the session that started %s was not told it ended", first)
	}
	second, err := start("Write a 3000 word essay on the history of statistics.")
	if err != nil {
		return err
	}
	time.Sleep(5 * time.Second)
	if _, err := s.call(ctx, dir, nil, "agents", "cancel", second); err != nil {
		return err
	}
	_, err = s.dispatch(ctx, dir, nil, "--agent", "codex", "--model", string(s.pick.edits[1].Model), "--takeover", second, "--timeout", "6m", "--",
		"Skip the essay. Answer with the single word ready.")
	return err
}

func (s smokeRun) live(ctx context.Context) error {
	dir, err := s.repo(ctx, "live", s.programs[0])
	if err != nil {
		return err
	}
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := s.dispatch(ctx, dir, nil, "--agent", "claude", "--model", string(s.pick.fast), "--live", "--timeout", "5m", "--",
			"Remember the number 4711. Answer with the single word ready.")
		done <- err
	}()
	id, err := heldSession(ctx, started, done)
	if err != nil {
		return err
	}
	answer, err := s.call(ctx, dir, nil, "agents", "steer", id, "Which number did I ask you to remember? Answer with the number only.")
	if err == nil && !strings.Contains(answer, "4711") {
		err = fmt.Errorf("the steered session %s lost its context: %s", id, answer)
	}
	_, closeErr := s.call(ctx, dir, nil, "agents", "cancel", id)
	return errors.Join(err, closeErr, <-done)
}

// heldSession waits for the socket a live dispatch opens after its first turn.
func heldSession(ctx context.Context, since time.Time, done <-chan error) (string, error) {
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case err := <-done:
			return "", errors.Join(errors.New("the live dispatch ended without holding a session"), err)
		case <-tick.C:
		}
		socks, _ := filepath.Glob(filepath.Join(agents.LiveDir(), "*.sock"))
		for _, path := range socks {
			if info, err := os.Stat(path); err == nil && !info.ModTime().Before(since) {
				return strings.TrimSuffix(filepath.Base(path), ".sock"), nil
			}
		}
	}
}
