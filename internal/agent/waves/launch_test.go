package waves

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

func launchExecutable(t *testing.T) string {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ask")
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=^TestLaunchHelper$ -- \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAVES_LAUNCH_HELPER", "1")
	return path
}

func TestLaunchHelper(t *testing.T) {
	if os.Getenv("WAVES_LAUNCH_HELPER") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	args = args[1:]
	if len(args) < 3 || args[0] != "agents" {
		os.Exit(2)
	}
	if args[1] == "result" {
		launchHelperSave(args)
	}

	want := []string{"agents", "dispatch", "--batch", "-", "--jobs", os.Getenv("WAVES_LAUNCH_JOBS"), "--format", "json"}
	if route := os.Getenv("WAVES_LAUNCH_ROUTE"); route != "" {
		want = append(want, strings.Split(route, "\x1f")...)
	}
	if !reflect.DeepEqual(args, want) {
		os.Exit(5)
	}
	lines := launchHelperLines()
	for i, line := range slices.Backward(lines) {
		fmt.Printf("{\"task_id\":%q,\"dispatch_id\":%q,\"status\":%q}\n", line.ID, "job-"+line.ID, launchHelperStatus(i))
	}
	if len(lines) > 1 {
		os.Exit(1)
	}
	os.Exit(0)
}

func launchHelperStatus(i int) string {
	if i == 1 {
		if os.Getenv("WAVES_LAUNCH_BAD_ENVELOPE") == "1" {
			return "invalid"
		}
		return "error"
	}
	return "ok"
}

func launchHelperLines() []launchLine {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(6)
	}
	if err := os.WriteFile(os.Getenv("WAVES_LAUNCH_STDIN"), data, 0600); err != nil {
		os.Exit(7)
	}
	var lines []launchLine
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		var line launchLine
		if json.Unmarshal(scanner.Bytes(), &line) != nil {
			os.Exit(8)
		}
		lines = append(lines, line)
	}
	if scanner.Err() != nil {
		os.Exit(9)
	}
	return lines
}

func launchHelperSave(args []string) {
	if len(args) != 7 || args[3] != "--save" {
		os.Exit(3)
	}
	if err := os.WriteFile(args[4], []byte(args[2]), 0600); err != nil {
		os.Exit(4)
	}
	fmt.Printf("{\"path\":%q}\n", args[4])
	if strings.HasSuffix(args[2], "1.2") {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestLaunchLive(t *testing.T) {
	executable := launchExecutable(t)
	dir := t.TempDir()
	capture := filepath.Join(dir, "stdin.jsonl")
	t.Setenv("WAVES_LAUNCH_STDIN", capture)
	t.Setenv("WAVES_LAUNCH_JOBS", "3")
	t.Setenv("WAVES_LAUNCH_BAD_ENVELOPE", "1")
	tools := true
	options := LaunchOptions{Slug: "toy", ReportsDir: dir, Profiles: []string{"dev", "qa"}, Tools: &tools, Timeout: time.Minute}
	specs := []Spec{{ID: "1.1", Agent: "codex", Task: "first", Owns: []string{"/tmp/first.go"}, Workdir: dir, Verify: "go vet"},
		{ID: "1.2", Agent: "codex", Task: "second", Owns: []string{"/tmp/second.go"}},
		{ID: "1.3", Agent: "codex", Task: "third", Owns: []string{"/tmp/third.go"}}}
	envelopes, err := Launch(t.Context(), executable, specs, options)
	if err == nil {
		t.Fatal("failed batch exit was lost")
	}
	if len(envelopes) != len(specs) {
		t.Fatalf("envelopes: %+v, %v", envelopes, err)
	}
	launchCheckEnvelopes(t, envelopes, specs)
	launchCheckLines(t, launchReadCapture(t, capture), specs, options)
}

func launchCheckEnvelopes(t *testing.T, envelopes []Envelope, specs []Spec) {
	t.Helper()
	for i, envelope := range envelopes {
		task, status := "toy-"+specs[i].ID, launchHelperStatus(i)
		dispatch := "job-" + task
		if status == "invalid" {
			status, dispatch = "error", ""
		}
		if got := [3]string{envelope.TaskID, envelope.DispatchID, envelope.Status}; got != [3]string{task, dispatch, status} {
			t.Fatalf("mapping: %+v", envelope)
		}
		if envelope.DispatchID != "" {
			data, err := os.ReadFile(envelope.Result)
			if err != nil || string(data) != envelope.DispatchID {
				t.Fatalf("save: %q, %v", data, err)
			}
		}
	}
}

func launchReadCapture(t *testing.T, path string) []launchLine {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []launchLine
	for raw := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var line launchLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	return lines
}

func launchCheckLines(t *testing.T, lines []launchLine, specs []Spec, options LaunchOptions) {
	t.Helper()
	for i, line := range lines {
		launchCheckLine(t, line, specs[i], options.Profiles[i%2], options.ReportsDir)
	}
	if !strings.Contains(lines[0].Prompt, `Owned: ["/tmp/first.go"]`) || !strings.Contains(lines[0].Prompt, "Verify: go vet") || lines[0].Workdir != specs[0].Workdir {
		t.Fatal("brief execution contract lost")
	}
}

func launchCheckLine(t *testing.T, line launchLine, spec Spec, profile, reportsDir string) {
	t.Helper()
	if line.ID != "toy-"+spec.ID || line.Agent != spec.Agent || line.PlanTask != "Phase "+spec.ID {
		t.Fatalf("line: %+v", line)
	}
	if line.Profile != profile || line.Timeout != "1m0s" || line.Tools == nil || !*line.Tools {
		t.Fatalf("routing: %+v", line)
	}
	if !strings.Contains(line.Prompt, spec.Task) || !strings.Contains(line.Prompt, "Report: "+filepath.Join(reportsDir, dateFirst(line.ID, time.Time{})+".md")) {
		t.Fatalf("brief: %s", line.Prompt)
	}
}

func TestLaunchRefusesBeforeChild(t *testing.T) {
	for _, slug := range []string{strings.Repeat("x", 61), "bad/slug", "bad slug"} {
		_, err := Launch(t.Context(), "/must-not-launch", []Spec{{ID: "1.1"}}, LaunchOptions{Slug: slug, ReportsDir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "batch id") {
			t.Fatalf("%q: %v", slug, err)
		}
	}
}

func TestLaunchBatchTags(t *testing.T) {
	source, err := parser.ParseFile(token.NewFileSet(), "../ask/batch.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	ast.Inspect(source, func(node ast.Node) bool {
		spec, ok := node.(*ast.TypeSpec)
		if !ok || spec.Name.Name != "batchLine" {
			return true
		}
		for _, field := range spec.Type.(*ast.StructType).Fields.List {
			tag, err := strconv.Unquote(field.Tag.Value)
			if err != nil {
				t.Fatal(err)
			}
			tags[reflect.StructTag(tag).Get("json")] = true
		}
		return false
	})
	typ := reflect.TypeFor[launchLine]()
	for field := range typ.Fields() {
		tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !tags[tag] {
			t.Errorf("batch parser does not accept %s", tag)
		}
	}
}

func TestLaunchEnvelopeValidation(t *testing.T) {
	options := LaunchOptions{Slug: "toy", ReportsDir: t.TempDir(), Provider: "databricks", Profiles: []string{"dev"}}
	specs := []Spec{{ID: "1.1", Owns: []string{"/tmp/first.go"}}}
	for _, data := range []string{"", "{", `{"task_id":"other","status":"ok"}`, `{"task_id":"toy-1.1","status":"ok"}`, `{"task_id":"toy-1.1","status":"running"}`} {
		siblings := append(slices.Clone(specs), Spec{ID: "1.2"})
		data += "\n" + `{"task_id":"toy-1.2","dispatch_id":"good","status":"ok"}`
		envelopes, err := launchEnvelopes([]byte(data), siblings, options)
		if err == nil {
			t.Fatalf("accepted %q", data)
		}
		if len(envelopes) != 2 || envelopes[0].Status != "error" || envelopes[1].DispatchID != "good" {
			t.Fatalf("lost sibling or missing error envelope: %+v, %v", envelopes, err)
		}
	}
	data, err := launchLines(specs, options)
	if err != nil {
		t.Fatal(err)
	}
	var line launchLine
	if err := json.Unmarshal(data, &line); err != nil {
		t.Fatal(err)
	}
	if line.Profile != "databricks·dev" {
		t.Fatalf("provider routing: %q", line.Profile)
	}
}

func TestLaunchWidthCap(t *testing.T) {
	executable := launchExecutable(t)
	dir := t.TempDir()
	t.Setenv("WAVES_LAUNCH_STDIN", filepath.Join(dir, "stdin.jsonl"))
	t.Setenv("WAVES_LAUNCH_JOBS", "24")
	specs := make([]Spec, 25)
	for i := range specs {
		specs[i] = Spec{ID: fmt.Sprintf("1.%d", i+1), Task: "cap", Owns: []string{"/tmp/first.go"}}
	}
	envelopes, err := Launch(t.Context(), executable, specs, LaunchOptions{Slug: "cap", ReportsDir: dir})
	if len(envelopes) != len(specs) {
		t.Fatalf("width cap: %d envelopes, %v", len(envelopes), err)
	}
}

func TestLaunchTerminalStatuses(t *testing.T) {
	options := LaunchOptions{Slug: "toy", ReportsDir: t.TempDir()}
	for _, status := range []string{"error", "partial", "quota", "stalled"} {
		data := fmt.Sprintf(`{"task_id":"toy-1.1","status":%q}`, status)
		envelopes, err := launchEnvelopes([]byte(data), []Spec{{ID: "1.1"}}, options)
		if err != nil || envelopes[0].Status != status {
			t.Fatalf("%s: %+v, %v", status, envelopes, err)
		}
	}
}

func TestLaunchForwardsRouteFlags(t *testing.T) {
	executable := launchExecutable(t)
	dir := t.TempDir()
	t.Setenv("WAVES_LAUNCH_STDIN", filepath.Join(dir, "stdin.jsonl"))
	t.Setenv("WAVES_LAUNCH_JOBS", "1")
	route := []string{"--overlay", `{"fallback":"none"}`, "--profile", "qa"}
	t.Setenv("WAVES_LAUNCH_ROUTE", strings.Join(route, "\x1f"))
	options := LaunchOptions{Slug: "toy", ReportsDir: dir, Route: route}
	envelopes, err := Launch(t.Context(), executable, []Spec{{ID: "1.1", Agent: "codex", Task: "only", Owns: []string{"/tmp/first.go"}}}, options)
	if err != nil || len(envelopes) != 1 || envelopes[0].Status != "ok" {
		t.Fatalf("Launch with route flags: %+v, %v (a helper exit 5 means the flags did not reach the child)", envelopes, err)
	}
}

func TestWaveRouteOverlayKeepsFallback(t *testing.T) {
	for _, route := range [][]string{{"--overlay", `{"fallback":"none"}`}, {`--overlay={"fallback":"none"}`}} {
		args, err := askArgs(1, LaunchOptions{Provider: "databricks", Profiles: []string{"qa"}, Route: route})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(args, "--overlay")
		var ov agentconfig.Overlay
		if i < 0 || i+2 != len(args) || json.Unmarshal([]byte(args[i+1]), &ov) != nil ||
			ov.Provider != "databricks" || ov.Profile != "qa" || ov.Fallback != "none" {
			t.Fatalf("route %v became %v", route, args)
		}
	}
}

func TestWaveRouteOverlayErrorsBeforeChild(t *testing.T) {
	for _, route := range [][]string{{"--overlay", "/missing/route.json"}, {"--overlay", "{"},
		{"--overlay", "-"}, {"--overlay"}, {"--overlay="},
		{"--overlay", `{"fence":{"profiles":["dev"]}}`}} {
		options := LaunchOptions{Slug: "toy", ReportsDir: t.TempDir(), Provider: "databricks", Profiles: []string{"qa"}, Route: route}
		_, err := launchBatchRun(t.Context(), "/must-not-launch", []Spec{{ID: "1.1", Task: "x", Owns: []string{"/tmp/a"}}}, options)
		if err == nil || !strings.Contains(err.Error(), "wave route:") || strings.Contains(err.Error(), "/must-not-launch") {
			t.Fatalf("%v: %v, want route failure before exec", route, err)
		}
	}
}

func TestWaveRouteOverlayParsing(t *testing.T) {
	unit := agentconfig.Overlay{Provider: "databricks", Profile: "qa"}
	for _, route := range [][]string{{"--", "--overlay", "missing"}, {"--system-prompt", "--overlay"},
		{"--append-system-prompt", "--overlay"}, {"--append-system-prompt", "--"}, {"-append-system-prompt", "--overlay"}} {
		rest, _, err := mergeRouteOverlay(route, unit)
		if err != nil || !slices.Equal(rest, route) {
			t.Fatalf("%v: rest %v, err %v, want untouched non-flag overlay", route, rest, err)
		}
	}
	_, doc, err := mergeRouteOverlay([]string{"--overlay", `{"fallback":"none"}`, "--overlay", `{"fallback":"agents"}`}, unit)
	var ov agentconfig.Overlay
	if err != nil || json.Unmarshal([]byte(doc), &ov) != nil || ov.Fallback != "agents" {
		t.Fatalf("repeated flag: doc %s, err %v, want last value like flag.Parse", doc, err)
	}
	rest, doc, err := mergeRouteOverlay([]string{"--tools", "--overlay", `{"fallback":"none"}`}, unit)
	if err != nil || !slices.Equal(rest, []string{"--tools"}) || json.Unmarshal([]byte(doc), &ov) != nil || ov.Fallback != "none" {
		t.Fatalf("boolean flag: rest %v, doc %s, err %v", rest, doc, err)
	}
}

func TestLaunchEnvelopesReportAndResultNames(t *testing.T) {
	day := time.Date(2020, 1, 2, 23, 59, 0, 0, time.UTC)
	options := LaunchOptions{Slug: "toy", ReportsDir: t.TempDir(), Day: day}
	out, err := launchEnvelopes([]byte(`{"task_id":"toy-1.1","status":"ok","dispatch_id":"d"}`+"\n"), []Spec{{ID: "1.1"}}, options)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(options.ReportsDir, "2020-01-02-toy-1.1.md"); out[0].Report != want {
		t.Errorf("Report = %s, want %s", out[0].Report, want)
	}
	if want := filepath.Join(options.ReportsDir, "2020-01-02-toy-1.1.result.txt"); out[0].Result != want {
		t.Errorf("Result = %s, want %s", out[0].Result, want)
	}
}

// The run's reason is persisted: a panicking batch must not carry its value or stack there.
func TestLaunchPanicErrorHasNoValueOrStack(t *testing.T) {
	original := scopeBatchRun
	t.Cleanup(func() { scopeBatchRun = original })
	scopeBatchRun = func(context.Context, string, []Spec, LaunchOptions) ([]Envelope, error) {
		panic("secret-value")
	}
	wave := scopeWave("claude", "claude")
	envelopes, err := Launch(t.Context(), "must-not-run", wave, LaunchOptions{Slug: "s", ReportsDir: t.TempDir(), Wave: wave})
	if err == nil || len(envelopes) != 0 {
		t.Fatalf("envelopes=%v err=%v, want a failure and no envelopes", envelopes, err)
	}
	if msg := err.Error(); strings.Contains(msg, "goroutine") || strings.Contains(msg, "secret-value") || !strings.Contains(msg, "1.1") {
		t.Fatalf("error %q must name the leaves and omit the panic value and stack", msg)
	}
}

func TestLaunchLineCarriesGroup(t *testing.T) {
	line, err := launchLineFor(0, "leaf-1.1", Spec{ID: "1.1", Agent: "pi", Task: "task", Owns: []string{"/tmp/a"}, Verify: "check"},
		LaunchOptions{Group: "plan-w1"})
	if err != nil {
		t.Fatal(err)
	}
	if line.Group != "plan-w1" {
		t.Errorf("Group = %q, want plan-w1", line.Group)
	}
}

// A swarm partition becomes one launchable leaf per partition, each owning only its own directory.
func TestPartitionSpecsOneLeafPerPartition(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"a/x.go", "a/y.go", "b/z.go", "c/w.go"} {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := plans.Partition(root, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	specs, err := PartitionSpecs(res, "do it", "", root)
	if err != nil || len(specs) != 3 {
		t.Fatalf("specs = %+v, err %v; want 3", specs, err)
	}
	for i, want := range []string{"./a", "./b", "./c"} {
		s := specs[i]
		if s.ID != fmt.Sprintf("1.%d", i+1) || !slices.Equal(s.Owns, []string{want}) || !strings.HasPrefix(s.Task, "do it") || s.Workdir != root {
			t.Errorf("spec %d = %+v, want id 1.%d owning %s", i, s, i+1, want)
		}
	}
	if _, err := launchLines(specs, LaunchOptions{Slug: "partition-x", ReportsDir: t.TempDir()}); err != nil {
		t.Errorf("the specs do not render as batch lines: %v", err)
	}
}

func TestPartitionSpecsWaveOrderAndCallers(t *testing.T) {
	res := plans.PartitionResult{
		Mode: "swarm",
		Partitions: []plans.WorkPartition{
			{Root: "shared/hub", FileCount: 1, Owns: []string{"shared/hub/h.go"}, Wave: 1, IsHub: true, Callers: []string{"svc/a", "svc/b"}},
			{Root: "svc/a/deep", FileCount: 1, Owns: []string{"svc/a/deep/a.go"}, Wave: 2},
		},
	}
	specs, err := PartitionSpecs(res, "refactor", "", "/repo")
	if err != nil || len(specs) != 2 {
		t.Fatalf("PartitionSpecs = %+v, err=%v", specs, err)
	}
	if !strings.Contains(specs[0].Task, "Read-only external callers (keep compatible): svc/a, svc/b") {
		t.Fatalf("hub spec missing caller context: %s", specs[0].Task)
	}
	tiers := PostOrderSpecs(specs)
	if len(tiers) != 2 || tiers[0][0].Wave != 1 || tiers[1][0].Wave != 2 {
		t.Fatalf("PostOrderSpecs = %+v, want Wave 1 hub tier before deeper Wave 2 tier", tiers)
	}
}

func TestContractSpecs(t *testing.T) {
	res := plans.PartitionResult{Mode: "swarm", Partitions: []plans.WorkPartition{
		{Root: "a", Owns: []string{"a/x.go"}},
		{Root: "b", Owns: []string{"b/z.go"}},
	}}
	contracts, err := ContractSpecs(res, "document contracts", "claude", "/repo", "README.md")
	if err != nil || len(contracts) != 2 {
		t.Fatalf("ContractSpecs = %+v, err %v", contracts, err)
	}
	if !slices.Equal(contracts[0].Owns, []string{"./a/README.md"}) || !strings.Contains(contracts[0].Task, "Context: ./a/x.go") ||
		contracts[0].Role != SubOrchestratorRole || !strings.Contains(contracts[0].Task, "target_filename: README.md") {
		t.Fatalf("contract spec 0 = %+v", contracts[0])
	}
}

func TestRosterWorkersPrefersRelayProvider(t *testing.T) {
	opts := []agent.Option{
		{Agent: "gemini", Provider: "databricks", Profile: "ws1", Ready: true},
		{Agent: "gemini", Provider: "databricks", Profile: "ws2", Ready: true},
		{Agent: "gemini", Provider: "google", Profile: "g-login", Ready: true},
		{Agent: "claude", Provider: "databricks", Profile: "ws1", Ready: true},
		{Agent: "claude", Provider: "anthropic", Profile: "a-login", Ready: true},
		{Agent: "codex", Provider: "databricks", Profile: "ws1", Ready: true},
		{Agent: "pi", Provider: "databricks", Profile: "ws2", Ready: true},
		{Agent: "opencode", Provider: "databricks", Profile: "ws3", Ready: false},
	}
	workers := RosterWorkers(opts)
	byAgent := map[string]string{}
	for _, w := range workers {
		byAgent[w.Agent] = w.Provider
	}
	want := map[string]string{"gemini": "google", "claude": "anthropic", "codex": "databricks", "pi": "databricks"}
	if !reflect.DeepEqual(byAgent, want) {
		t.Fatalf("RosterWorkers providers = %v, want %v", byAgent, want)
	}
	specs := AssignRoster([]Spec{{ID: "1.1", Owns: []string{"a"}}, {ID: "1.2", Owns: []string{"b"}}}, workers)
	lines, err := launchLines(specs, LaunchOptions{Slug: "roster-x", ReportsDir: t.TempDir()})
	if err != nil {
		t.Fatalf("launchLines: %v", err)
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(lines)), "\n")
	var row launchLine
	if err := json.Unmarshal([]byte(first), &row); err != nil {
		t.Fatal(err)
	}
	if row.Agent != specs[0].Agent || !strings.Contains(string(row.Overlay), `"provider":"`+specs[0].Provider+`"`) {
		t.Fatalf("line 0 = %+v, want agent %s overlay provider %s", row, specs[0].Agent, specs[0].Provider)
	}
}

func TestPartitionWavesCapsAtMaxWorkers(t *testing.T) {
	var maxBatch int
	var seven []Spec
	for i := range 7 {
		seven = append(seven, Spec{ID: fmt.Sprintf("1.%d", i+1), Owns: []string{fmt.Sprintf("p%d", i+1)}})
	}
	_, _ = PartitionWaves(t.Context(), seven, LaunchOptions{Slug: "cap"}, 10, func(_ context.Context, _ string, batch []Spec, _ LaunchOptions) ([]Envelope, error) {
		maxBatch = max(maxBatch, len(batch))
		return nil, nil
	})
	if maxBatch != MaxPartitionWorkers {
		t.Fatalf("maxBatch = %d, want MaxPartitionWorkers (%d)", maxBatch, MaxPartitionWorkers)
	}
}

func TestLaunchSchemaPerLeaf(t *testing.T) {
	explicit := `{"type":"object"}`
	for _, tc := range []struct {
		name, stored string
		owns, route  []string
		options      string
		want         string
	}{
		{name: "read leaf defaults to the read schema", want: wire.HandbackSchema(false)},
		{name: "writing leaf defaults to the write schema", owns: []string{"/tmp/a.go"}, want: wire.HandbackSchema(true)},
		{name: "wave schema wins", owns: []string{"/tmp/a.go"}, options: explicit, want: explicit},
		{name: "typed route overlay wins", route: []string{"--overlay", `{"outputSchema":` + strconv.Quote(explicit) + `}`}, want: explicit},
		{name: "stored overlay is inherited", stored: `{"outputSchema":` + strconv.Quote(explicit) + `}`, owns: []string{"/tmp/a.go"}},
		{name: "a typed overlay replaces the stored one", stored: `{"outputSchema":` + strconv.Quote(explicit) + `}`,
			route: []string{"--overlay", `{"fallback":"none"}`}, want: wire.HandbackSchema(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COWORKER_OVERLAY", tc.stored)
			got, err := launchSchema(Spec{ID: "1.1", Owns: tc.owns}, LaunchOptions{OutputSchema: tc.options, Route: tc.route})
			if err != nil || got != tc.want {
				t.Fatalf("schema %.60q err %v, want %.60q", got, err, tc.want)
			}
		})
	}
}
