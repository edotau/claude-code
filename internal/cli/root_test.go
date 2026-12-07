package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/verb/menu"
)

func TestAppDispatchAndErrors(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var gotArgs []string
	app := NewApp(
		verb.Verb{Name: "alpha", Summary: "old", Run: func(_ context.Context, _ []string, _ verb.IO) int { return verb.ExitRuntime }},
		verb.Verb{Name: "alpha", Summary: "latest", Run: func(_ context.Context, args []string, s verb.IO) int {
			gotArgs = args
			_, _ = s.Out.Write([]byte("ran alpha\n"))
			return verb.ExitOK
		}},
	)

	var out, errBuf bytes.Buffer
	ioStreams := verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(context.Background(), []string{"alpha", "--flag", "v"}, ioStreams); code != verb.ExitOK {
		t.Fatalf("Run(alpha) = %d, want %d", code, verb.ExitOK)
	}
	if strings.Join(gotArgs, " ") != "--flag v" || !strings.Contains(out.String(), "ran alpha") {
		t.Errorf("dispatch mismatch: args=%v out=%q", gotArgs, out.String())
	}
	if code := app.Run(context.Background(), []string{"help", "alpha"}, ioStreams); code != verb.ExitOK || len(gotArgs) != 1 || gotArgs[0] != "-h" {
		t.Errorf("help alpha: code=%d args=%v, want ExitOK and [-h]", code, gotArgs)
	}
	out.Reset()
	if code := app.Run(context.Background(), []string{"version"}, ioStreams); code != verb.ExitOK || !strings.HasPrefix(out.String(), "claude-code ") {
		t.Errorf("version: code=%d out=%q", code, out.String())
	}
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"no-such-verb"}, ioStreams); code != verb.ExitUsage || errBuf.Len() == 0 {
		t.Errorf("unknown verb: code=%d err=%q, want ExitUsage", code, errBuf.String())
	}
}

func TestAppMenuAndCompletion(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	ran := false
	app := NewApp(verb.Verb{Name: "alpha", Summary: "first verb", Run: func(_ context.Context, _ []string, _ verb.IO) int {
		ran = true
		return verb.ExitOK
	}}).withCompletion()

	var out, errBuf bytes.Buffer
	streams := verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(context.Background(), []string{"menu", "--format", "json"}, streams); code != verb.ExitOK {
		t.Fatalf("menu --format json = %d, err=%q", code, errBuf.String())
	}
	var sections []menu.GroupSection
	if err := json.Unmarshal(out.Bytes(), &sections); err != nil || len(sections) == 0 {
		t.Fatalf("decode menu json: err=%v sections=%v", err, sections)
	}
	if code := app.Run(context.Background(), []string{"menu", "--format", "yaml"}, streams); code != verb.ExitUsage {
		t.Errorf("invalid menu format = %d, want ExitUsage", code)
	}
	if code := app.Run(context.Background(), []string{"menu", "--pick"}, verb.IO{In: strings.NewReader("alpha\n"), Out: &out, Err: &errBuf}); code != verb.ExitOK || !ran {
		t.Errorf("menu --pick: code=%d ran=%v", code, ran)
	}
	out.Reset()
	if code := app.Run(context.Background(), []string{"__complete", "al"}, streams); code != verb.ExitOK || strings.TrimSpace(out.String()) != "alpha" {
		t.Errorf("__complete al: code=%d out=%q", code, out.String())
	}
	if code := app.Run(context.Background(), []string{"completion", "fish"}, streams); code != verb.ExitUsage {
		t.Errorf("completion fish = %d, want ExitUsage", code)
	}
}

func TestPathsPlansCommand(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PLANS_DIR", "")
	t.Setenv("PLAN_DRAFTS_DIR", "")

	app := NewApp(NewPathsVerb())
	root := t.TempDir()
	customPlans := filepath.Join(t.TempDir(), "custom-plans")
	var out, errBuf bytes.Buffer
	streams := verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}

	code := app.Run(context.Background(), []string{"paths", "plans", "--root", root, "--plans-dir", customPlans, "--format", "json"}, streams)
	if code != verb.ExitOK {
		t.Fatalf("paths plans = %d, err=%q", code, errBuf.String())
	}
	var got paths.PlansPaths
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode paths json: %v", err)
	}
	if got.Plans != customPlans || got.PlansSource != paths.SourceFlag || got.DraftsSource != paths.SourceDefault {
		t.Errorf("unexpected resolved paths: %+v", got)
	}
	if code := app.Run(context.Background(), []string{"paths", "unknown"}, streams); code != verb.ExitUsage {
		t.Errorf("paths unknown = %d, want ExitUsage", code)
	}
	if code := app.Run(context.Background(), []string{"paths", "plans", "--format", "xml"}, streams); code != verb.ExitUsage {
		t.Errorf("paths plans bad format = %d, want ExitUsage", code)
	}
	verifyWorkflowCLI(t)
	verifySelfRelay(t)
}

func writeWorkflowFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	plansDir := filepath.Join(root, "plans")
	if err := os.MkdirAll(plansDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plansDir, "README.md"), []byte("# Plans\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(root, "SKILL.md")
	doc := "---\nname: demo-wf\ndescription: demo\n---\n\n### Step check\n\n```yaml\nkey: check\nkind: builtin\nuse: analyze.check_plans\n```\n"
	if err := os.WriteFile(skillPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, skillPath
}

func verifyWorkflowCLI(t *testing.T) {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root, skillPath := writeWorkflowFixture(t)
	app := NewApp(NewWorkflowVerb(nil))
	var out, errBuf bytes.Buffer
	streams := verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(t.Context(), []string{"workflow", "inspect", skillPath, "--format", "json"}, streams); code != verb.ExitOK {
		t.Fatalf("workflow inspect = %d err=%q", code, errBuf.String())
	}
	var insp workflow.InspectReport
	if err := json.Unmarshal(out.Bytes(), &insp); err != nil || len(insp.Stages) != 1 || !insp.Stages[0].Registered {
		t.Fatalf("workflow inspect = (%+v, %v)", insp, err)
	}
	out.Reset()
	errBuf.Reset()
	args := []string{
		"workflow", "run", skillPath, "--workdir", root,
		"--var", "root=" + root, "--var", "plans_dir=plans",
		"--parallel-policy", "fail_fast", "--auto-memory",
		"--format", "stream", "--text-only", "--buffer-size", "8", "--flush-interval", "25ms",
	}
	if code := app.Run(t.Context(), args, streams); code != verb.ExitOK {
		t.Fatalf("workflow run stream = %d err=%q", code, errBuf.String())
	}
	if code := app.Run(t.Context(), []string{"workflow", "run", skillPath, "--parallel-policy", "bogus"}, streams); code != verb.ExitUsage {
		t.Fatalf("invalid parallel-policy = %d, want ExitUsage", code)
	}
	var sawDone bool
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var ev workflow.StreamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Output != nil {
			t.Fatalf("bad stream event %q: err=%v ev=%+v", line, err, ev)
		}
		if ev.Kind == workflow.EventWorkflowDone {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatalf("missing workflow_done in stream: %s", out.String())
	}
}

func verifySelfRelay(t *testing.T) {
	t.Helper()
	var errBuf bytes.Buffer
	t.Setenv(agents.DispatchIDEnv, "20261204T120000.000-codex")
	agents.WarnSelfRelay(&errBuf, "codex")
	if !strings.Contains(errBuf.String(), "self-relay") {
		t.Fatalf("expected self-relay warning, got %q", errBuf.String())
	}
	errBuf.Reset()
	agents.WarnSelfRelay(&errBuf, "gemini")
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected cross-family warning: %q", errBuf.String())
	}
	verifySharedRegistryMemoryNotStaleCached(t)
}

func verifySharedRegistryMemoryNotStaleCached(t *testing.T) {
	t.Helper()
	wm := bank.NewWorkingMemory(nil, "")
	ctx := workflow.WithMemory(t.Context(), wm)
	reg := sharedToolRegistry()
	args := map[string]any{"query": "freshnote", "session_id": "cache-test"}
	before, err := reg.CallTool(ctx, bank.ToolNameRecall, args)
	if err != nil {
		t.Fatalf("initial memory.recall: %v", err)
	}
	if hits, _ := before["hits"].([]any); len(hits) != 0 {
		t.Fatalf("expected 0 hits before remember, got %d", len(hits))
	}
	if _, err := reg.CallTool(ctx, bank.ToolNameRemember, map[string]any{
		"session_id": "cache-test", "title": "Fresh", "body": "freshnote value",
	}); err != nil {
		t.Fatalf("memory.remember: %v", err)
	}
	after, err := reg.CallTool(ctx, bank.ToolNameRecall, args)
	if err != nil {
		t.Fatalf("second memory.recall: %v", err)
	}
	if hits, _ := after["hits"].([]any); len(hits) != 1 {
		t.Fatalf("memory.recall returned stale cached hits (%d), want 1", len(hits))
	}
}

// TestEveryHelpPageRunsAndStopsNesting walks each registered verb: help exits 0 and nothing nests past one subcommand.
func TestEveryHelpPageRunsAndStopsNesting(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	app := DefaultApp(nil)

	menuPage := helpOf(t, app)
	visible := map[string]bool{}
	for _, v := range app.verbs {
		visible[v.Name] = true
	}
	subPages := 0
	for name := range app.byName {
		if strings.HasPrefix(name, "__") {
			continue
		}
		if listed := strings.Contains(menuPage, "\n  "+name+" "); listed != visible[name] {
			t.Errorf("main menu lists %q = %v, want %v", name, listed, visible[name])
		}
		page := helpOf(t, app, name)
		for _, sub := range positionalRows(page) {
			subPage := helpOf(t, app, name, sub)
			if subPage == page {
				continue // an argument (doctor's areas), not a subcommand
			}
			subPages++
			if deeper := positionalRows(subPage); len(deeper) > 0 {
				t.Errorf("%s %s lists a second subcommand level %q; below a subcommand actions are flags", name, sub, deeper)
			}
		}
	}
	if subPages == 0 {
		t.Fatal("walked no subcommand page: the page parser no longer reads the help layout")
	}
	t.Logf("%d verbs, %d subcommand pages", len(app.byName), subPages)
}

// helpOf runs path with -h in-process and returns stdout; help must exit 0 and touch nothing.
func helpOf(t *testing.T, app *App, path ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	args := append(slices.Clone(path), "-h")
	if code := app.Run(context.Background(), args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errOut}); code != verb.ExitOK {
		t.Fatalf("claude-code %s = %d, stderr %q", strings.Join(args, " "), code, errOut.String())
	}
	return out.String()
}

// pageRows returns each heading of a page with the names of its rows, in page order.
func pageRows(page string) (headings []string, rows map[string][]string) {
	rows = map[string][]string{}
	heading := ""
	for line := range strings.SplitSeq(page, "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "usage:"):
		case line[0] != ' ' && strings.ToUpper(line) == line && strings.ContainsAny(line, "ABCDEFGHIJKLMNOPQRSTUVWXYZ"):
			heading = line
			headings = append(headings, heading)
		case heading != "" && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   "):
			rows[heading] = append(rows[heading], strings.Fields(line)[0])
		case line[0] != ' ':
			heading = "" // notes end the grouped rows
		}
	}
	return headings, rows
}

// positionalRows lists a page's subcommand names: rows outside FLAGS that are not flags.
func positionalRows(page string) []string {
	var names []string
	headings, rows := pageRows(page)
	for _, h := range headings {
		for _, name := range rows[h] {
			if h != verb.FlagsGroup && !strings.HasPrefix(name, "-") {
				names = append(names, name)
			}
		}
	}
	return names
}

// TestSpecHelpSortsGroupsAndRows feeds the generator rows out of order: groups and rows come out A to Z, FLAGS last.
func TestSpecHelpSortsGroupsAndRows(t *testing.T) {
	spec := verb.Spec{
		Name:  "tool",
		Flags: []verb.HelpRow{{Name: "--zeta", Summary: "z"}, {Name: "--alpha", Summary: "a"}},
		Commands: []verb.Command{
			{Name: "write", Group: "store", Summary: "w"},
			{Name: "read", Group: "store", Summary: "r"},
			{Name: "check", Group: "audit", Summary: "c"},
		},
		Notes: []string{"A closing note."},
	}
	var page bytes.Buffer
	spec.Help(&page)
	headings, rows := pageRows(page.String())
	if want := []string{"AUDIT", "STORE", verb.FlagsGroup}; !slices.Equal(headings, want) {
		t.Errorf("headings = %q, want %q", headings, want)
	}
	if got := rows["STORE"]; !slices.Equal(got, []string{"read", "write"}) {
		t.Errorf("rows under STORE = %q, want read then write", got)
	}
	if got := rows[verb.FlagsGroup]; !slices.Equal(got, []string{"--alpha", "--zeta"}) {
		t.Errorf("flag rows = %q, want --alpha then --zeta", got)
	}
	var deep bytes.Buffer
	spec.Under("agents").Help(&deep)
	if got := positionalRows(deep.String()); len(got) > 0 {
		t.Errorf("one level down the commands still list as words: %q", got)
	}
}
