package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// A carried pair is one row, the child's model and route; only a Pi takeover shows "codex→pi".
func TestFoldCarriesOneRowPerJob(t *testing.T) {
	now := time.Now()
	outer := Dispatch{ID: "1-codex", Agent: "codex", Model: "auto", Status: statusRunning, Duration: "2m43s", carry: true, launch: "dev", Route: "databricks:dev"}
	child := Dispatch{ID: "2-codex", Agent: "codex", Model: "databricks-gpt-6-astra", Status: statusRunning, Parent: "1-codex",
		Usage: &wire.Usage{InputTokens: 1_200_000, OutputTokens: 9100}, LastSignal: now.Add(-7 * time.Second)}
	rows := jobRows([]Dispatch{outer, child})
	if len(rows) != 1 || rows[0].ID != "1-codex" {
		t.Fatalf("rows = %+v, want the one carry row", rows)
	}
	want := []string{"codex", "gpt-6-astra", "databricks", "dev", "↑1.2M", "↓9.1k", "7s", "2m43s"}
	if got := jobCells(rows[0].Dispatch, now); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("cells = %q, want %q", got, want)
	}
	pi := Dispatch{ID: "3-pi", Agent: "pi", Model: "databricks-claude-opus-5-5", Status: statusRunning, Parent: "1-codex"}
	if rows := jobRows([]Dispatch{outer, child, pi}); len(rows) != 1 || rows[0].Agent != "codex" {
		t.Errorf("carried pi rows = %+v, want one codex row", rows)
	}
	pi.takeover = true
	if rows := jobRows([]Dispatch{outer, child, pi}); len(rows) != 1 || rows[0].Agent != "codex→pi" {
		t.Errorf("takeover rows = %+v, want one codex→pi row", rows)
	}
}

// The route shown is the launch's: record route, then request, then the carried line's --profile, before any pin.
func TestLaunchLabel(t *testing.T) {
	for _, c := range []struct {
		name string
		rec  agent.Record
		want string
	}{
		{"lead", agent.Record{Request: agent.RunOptions{Lead: "qa"}}, "qa"},
		{"carry", agent.Record{Request: agent.RunOptions{Carry: true, CarryArgv: []string{"ask", "--profile", "dev", "-"}}}, "dev"},
		{"overlay", agent.Record{Request: agent.RunOptions{CarryArgv: []string{"--overlay", `{"provider":"databricks","profile":"prod"}`}}}, "prod"},
		{"none", agent.Record{}, ""},
	} {
		if got := launchLabel(c.rec); got != c.want {
			t.Errorf("%s: launchLabel = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBriefTaskSkipsHeader(t *testing.T) {
	if got := briefTask("Owned: [\"a\"]\nMode: x\n\nTask:\nfix it\nnow"); got != "fix it\nnow" {
		t.Errorf("briefTask = %q", got)
	}
	if got := briefTask("plain prompt"); got != "plain prompt" {
		t.Errorf("briefTask(plain) = %q", got)
	}
}

// Through the real renderer at 80 columns: rows never wrap, every column lines up.
func TestJobRowsFitAndAlign(t *testing.T) {
	now := time.Now()
	use := &wire.Usage{InputTokens: 2_300_000, OutputTokens: 14_000}
	ds := []Dispatch{
		{ID: "a", Agent: "codex", Model: "databricks-gpt-6-astra", Status: statusRunning, Duration: "2m43s", launch: "dev",
			Usage: use, LastSignal: now.Add(-7 * time.Second)},
		{ID: "b", Agent: "opencode", Model: "databricks-claude-sonnet-5-5-long-id", Status: statusRunning,
			Duration: "1h2m", launch: "qa", Usage: use, LastSignal: now.Add(-time.Second)},
		{ID: "c", Agent: "gemini", Model: "gemini-4-argon", Status: statusRunning, Duration: "9s", launch: "prod"},
	}
	var b strings.Builder
	renderTree(&b, &Tree{Dispatches: ds}, now, 80, "")
	all := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(all) != 5 || all[0] != "active dispatches (3 running)" {
		t.Fatalf("output:\n%s", b.String())
	}
	lines := all[2:]
	for _, line := range lines {
		if n := textutil.DisplayWidth(line); n > 80 {
			t.Errorf("row is %d columns, want <= 80: %q", n, line)
		}
	}
	assertAligned(t, 80, "job", lines[:2], []int{0, 1}, nil)
	if !strings.HasSuffix(lines[0], "2m43s") || !strings.HasSuffix(lines[1], "1h2m") || !strings.Contains(lines[0], "↑2.3M  ↓14k") {
		t.Errorf("rows = %q, want tokens then since and elapsed", lines[:2])
	}
	ends := func(line string) int { return textutil.DisplayWidth(line) }
	if ends(lines[0]) != ends(lines[1]) {
		t.Errorf("elapsed columns do not end together:\n%s", strings.Join(lines, "\n"))
	}
}

func TestJobRowsTypeLabelsAndAlignedRoute(t *testing.T) {
	now := time.Now()
	run := func(agent, model, kind, profile string) Dispatch {
		return Dispatch{ID: model, Agent: agent, Model: model, Status: statusRunning, Duration: "2s",
			launch: profile, Provider: "databricks", routeKind: kind}
	}
	for _, c := range []struct {
		d    Dispatch
		want string
	}{
		{run("claude", "databricks-claude-sonnet-5-5", "databricks", "qa"), "claude"},
		{run("codex", "databricks-gpt-6-sol", "databricks", "qa"), "codex"},
		{run("gemini", "gemini-4-argon", "databricks", "qa"), "gemini"},
		{run("copilot", "gpt-6-sol", "github", "qa"), "copilot"},
		{run("pi", "databricks-gpt-6-sol", "databricks", "dev"), "codex"},
		{run("pi", "gemini-4-argon", "databricks", "dev"), "gemini"},
		{run("pi", "gpt-6-sol", "github", "dev"), "copilot"},
		{run("pi", "databricks-kimi-k3", "databricks", "dev"), "opencode"},
		{run("pi", "databricks-grok-4-7", "databricks", "dev"), "opencode"},
	} {
		if got := jobCells(c.d, now)[0]; got != c.want {
			t.Errorf("%s on %s: label %q, want %q", c.d.Agent, c.d.Model, got, c.want)
		}
	}
	ds := []Dispatch{run("codex", "databricks-gpt-6-sol", "databricks", "qa"), run("pi", "databricks-kimi-k3", "databricks", "dev")}
	var b strings.Builder
	renderTree(&b, &Tree{Dispatches: ds}, now, 0, "")
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")[2:]
	if strings.Index(lines[0], "databricks") != strings.Index(lines[1], "databricks") ||
		strings.Index(lines[0], "qa") != strings.Index(lines[1], "dev") {
		t.Errorf("route columns not aligned:\n%s", strings.Join(lines, "\n"))
	}
}

// A row exactly the terminal width keeps its profile cell.
func TestJobRowExactWidthKeepsProfile(t *testing.T) {
	var l layout
	l.add(levelJob, "●", "pi", "gpt-6-sol", "databricks", "dev", "", "", "", "9s", "")
	if got := l.lines(41, "")[0]; !strings.Contains(got, "dev") || !strings.HasSuffix(got, "9s") {
		t.Errorf("row = %q, want profile and elapsed at width 41", got)
	}
}

func TestJobSummaryHeaderAndActivity(t *testing.T) {
	now := time.Now()
	ds := []Dispatch{
		{ID: "20261130T175715.873-codex", Agent: "codex", Model: "gpt-6", Status: statusRunning, Duration: "2m",
			Repo: "/tmp/worktrees/claude/feat-a", Live: "4 tools · bash: go test", Task: "ignored when live"},
		{ID: "20261130T175102.000-gemini", Agent: "gemini", Model: "gemini-4", Status: statusRunning, Quiet: true,
			Duration: "8m", Repo: "/tmp/repo-b", Task: "audit dispatch rendering"},
		{ID: "20261130T174209.000-opencode", Agent: "opencode", Model: "gpt-6", Status: statusLost, Duration: "15m",
			Repo: "/tmp/repo-b"},
	}
	var b strings.Builder
	renderTree(&b, &Tree{Dispatches: ds}, now, 0, "")
	out := b.String()
	for _, want := range []string{
		"active dispatches (2 running · 1 quiet · 1 lost)",
		"activity",
		"[wt/feat-a] 175715 · 4 tools · bash: go test",
		"[repo-b] 175102 · audit dispatch rendering",
		"[repo-b] 174209 · lost · run `agents cancel --lost`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestBuildDeduplicatesOwnedDispatchesAndShowsDirectSessionDispatches(t *testing.T) {
	now := time.Now()
	subDisp := Dispatch{ID: "20261130T100001.000-codex", Agent: "codex", Status: statusRunning, Duration: "1m", Task: "sub task"}
	directDisp := Dispatch{ID: "20261130T100002.000-gemini", Agent: "gemini", Status: statusRunning, Duration: "30s", Task: "direct task"}
	standalone := Dispatch{ID: "20261130T100003.000-pi", Agent: "pi", Status: statusLost, Duration: "5m", Task: "orphan task"}
	sessions := []Session{{
		ID: "s1", Cwd: "/tmp/repo", Status: statusIdle, Updated: now.Add(-time.Hour),
		Subagents:  []Subagent{{ID: "sub1", Type: "claude", Status: statusRunning, Dispatches: []Dispatch{subDisp}}},
		Dispatches: []Dispatch{subDisp, directDisp},
	}}
	if !sessions[0].isActive() {
		t.Fatal("session with active dispatches must be active")
	}
	nodes := Build(sessions, []Dispatch{subDisp, directDisp, standalone})
	if len(nodes) != 2 || nodes[0].Kind != KindSession || nodes[1].Kind != KindDispatch || nodes[1].ID != standalone.ID {
		t.Fatalf("nodes = %+v, want session then only standalone dispatch", nodes)
	}
	if len(nodes[0].Children) != 2 || nodes[0].Children[1].Kind != KindDispatch || nodes[0].Children[1].ID != directDisp.ID {
		t.Fatalf("session children = %+v, want subagent + direct dispatch (deduped)", nodes[0].Children)
	}
	// Verify dashboard rendering handles a direct KindDispatch under KindSession without panicking.
	lines := dashLines(dashState{width: 80, height: 24}, nodes, now, "")
	if !strings.Contains(strings.Join(lines, "\n"), "gemini") {
		t.Errorf("dashLines missing direct session dispatch:\n%s", strings.Join(lines, "\n"))
	}
}
