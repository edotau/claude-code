package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/codemode"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/tools/web"
)

type mcpVerifyArgs struct {
	Paths []string `json:"paths,omitempty" jsonschema:"Optional repo paths to check instead of git diff"`
	Base  string   `json:"base,omitempty" jsonschema:"Base git ref for touched discovery (default main)"`
	All   bool     `json:"all,omitempty" jsonschema:"Check the entire repository instead of touched scope"`
	Test  bool     `json:"test,omitempty" jsonschema:"Also run go test -race on touched Go packages"`
}

type mcpFleetSyncArgs struct {
	Hosts     []string `json:"hosts,omitempty" jsonschema:"Tailnet host names or prefixes (empty = auto-discover)"`
	Sync      bool     `json:"sync,omitempty" jsonschema:"True to pull and install; false/omitted runs read-only status"`
	NoPull    bool     `json:"no_pull,omitempty" jsonschema:"Skip git pull --ff-only when sync=true"`
	NoInstall bool     `json:"no_install,omitempty" jsonschema:"Skip make install when sync=true"`
	CheckDBX  bool     `json:"check_dbx,omitempty" jsonschema:"Also run databricks check --no-discover --no-import"`
}

type mcpWorktreeLaneArgs struct {
	Action  string `json:"action" jsonschema:"Action: status, create, gate, land, or sweep"`
	Lane    string `json:"lane,omitempty" jsonschema:"Lane slug (required for create; optional for gate/land)"`
	From    string `json:"from,omitempty" jsonschema:"create: where the new real branch starts, main (fresh) or current (head of this checkout). Ask the user; never choose for them"`
	Base    string `json:"base,omitempty" jsonschema:"create: existing branch a run's worktree works under and lands on, instead of from"`
	Reuse   bool   `json:"reuse,omitempty" jsonschema:"Reuse an existing clean lane on create"`
	Message string `json:"message,omitempty" jsonschema:"Commit message before landing on action=land"`
	Clean   bool   `json:"clean,omitempty" jsonschema:"Remove landed lane worktrees immediately on action=land"`
	GateCmd string `json:"gate_cmd,omitempty" jsonschema:"Override command for gate/land"`
	DryRun  bool   `json:"dry_run,omitempty" jsonschema:"Preview removals without deleting on action=sweep"`
}

type mcpLaneResult struct {
	Schema int    `json:"schema"`
	Action string `json:"action"`
	OK     bool   `json:"ok"`
	Text   string `json:"text"`
	Data   any    `json:"data,omitempty"`
}

func registerOpsMCPTools(s *mcp.Server) {
	registerVerifyTool(s)
	registerFleetSyncTool(s)
	registerWorktreeLaneTool(s)
	registerWebTools(s)
}

// registerWebTools gives every agent CLI the harness's own search, fetch and research, whatever its model route offers.
func registerWebTools(s *mcp.Server) {
	searcher := &gateway.LazyWebSearcher{}
	toolmcp.AddFunctionTools(s, web.NewSearchTool(searcher), web.NewFetchTool(nil), web.NewResearchTool(searcher, nil))
}

func registerVerifyTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "verify_changes",
		Description: "Run touched-scope (or full-repo) gofmt, build, vet, graph check, caps, markdown, mods, and optional tests concurrently.",
		Annotations: codemode.ReadOnlyToolAnn("Verify Workspace Changes"),
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVerifyArgs) (*mcp.CallToolResult, review.VerifyReport, error) {
		rep, err := review.Verify(ctx, review.VerifyOptions{
			Base: in.Base, Paths: in.Paths, All: in.All, Test: in.Test,
		})
		if err != nil {
			return nil, review.VerifyReport{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatMCPVerify(rep)}},
			IsError: !rep.Passed,
		}, rep, nil
	})
}

func registerFleetSyncTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "fleet_sync",
		Description: "Inspect tailnet harness hosts (default read-only) or pass sync=true to fast-forward, install, and check across hosts.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpFleetSyncArgs) (*mcp.CallToolResult, remote.FleetSyncReport, error) {
		rep, err := remote.SyncFleet(ctx, remote.New(remote.Options{}), remote.FleetSyncOptions{
			Hosts: in.Hosts, StatusOnly: !in.Sync, NoPull: in.NoPull, NoInstall: in.NoInstall, CheckDBX: in.CheckDBX,
		})
		if err != nil {
			return nil, remote.FleetSyncReport{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatMCPFleet(rep)}},
			IsError: !rep.Passed,
		}, rep, nil
	})
}

func registerWorktreeLaneTool(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        "worktree_lane",
		Description: "Deterministic worktree lane lifecycle: status, create (with warm Pi pre-start), gate, land, or sweep.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWorktreeLaneArgs) (*mcp.CallToolResult, mcpLaneResult, error) {
		res, err := execMCPWorktreeLane(ctx, in)
		if err != nil {
			return nil, mcpLaneResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: res.Text}},
			IsError: !res.OK,
		}, res, nil
	})
}

func execMCPWorktreeLane(ctx context.Context, in mcpWorktreeLaneArgs) (mcpLaneResult, error) {
	repo, err := paths.RepoRoot("")
	if err != nil {
		return mcpLaneResult{}, err
	}
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "", "status":
		return mcpLaneStatus(ctx, repo)
	case "create":
		return mcpLaneCreate(ctx, repo, in)
	case "gate":
		return mcpLaneGate(ctx, repo, in)
	case "land":
		return mcpLaneLand(ctx, repo, in)
	case "sweep":
		return mcpLaneSweep(ctx, repo, in.DryRun)
	default:
		return mcpLaneResult{}, fmt.Errorf("worktree_lane: unknown action %q (want status|create|gate|land|sweep)", in.Action)
	}
}

func mcpLaneStatus(ctx context.Context, repo string) (mcpLaneResult, error) {
	states, err := lane.Inspect(ctx, repo)
	if err != nil {
		return mcpLaneResult{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d lane(s)", len(states))
	for _, st := range states {
		fmt.Fprintf(&b, "\n  %-24s -> %-10s +%d -%d  %s", st.Name, st.Target, st.Ahead, st.Behind, st.Status)
		if st.Dirty {
			b.WriteString(" dirty")
		}
	}
	return mcpLaneResult{Schema: 1, Action: "status", OK: true, Text: b.String(), Data: states}, nil
}

func mcpLaneCreate(ctx context.Context, repo string, in mcpWorktreeLaneArgs) (mcpLaneResult, error) {
	slug := strings.TrimSpace(in.Lane)
	if slug == "" {
		return mcpLaneResult{}, errors.New("worktree_lane create: lane slug is required")
	}
	opts := lane.CreateOpts{Repo: repo, Slug: ids.LaneName(slug), Base: in.Base, Reuse: in.Reuse}
	got, reused, err := lane.Start(ctx, opts, subagents.LaneStart(strings.ToLower(strings.TrimSpace(in.From))))
	if need, ok := errors.AsType[*lane.NeedStartError](err); ok {
		text := need.Choice.Question() + "\nNothing was created. Ask the user which one, then call again with from=main or from=current."
		return mcpLaneResult{Schema: 1, Action: "create", Text: text, Data: need.Choice}, nil
	}
	if err != nil {
		return mcpLaneResult{}, err
	}
	gateway.WarmDaemonPiPool(ctx, got.Path, 1)
	var data any = got
	if in.Reuse {
		data = map[string]any{"lane": got, "reused": reused}
	}
	text := fmt.Sprintf("lane %s ready: path=%s branch=%s real_branch=%s", slug, got.Path, got.Branch, got.Target)
	return mcpLaneResult{Schema: 1, Action: "create", OK: true, Text: text, Data: data}, nil
}

func mcpLaneGate(ctx context.Context, repo string, in mcpWorktreeLaneArgs) (mcpLaneResult, error) {
	dir := repo
	if slug := strings.TrimSpace(in.Lane); slug != "" {
		ln, _, ok, err := lane.Load(ctx, repo, ids.LaneName(slug))
		if err != nil {
			return mcpLaneResult{}, err
		}
		if !ok {
			return mcpLaneResult{}, fmt.Errorf("worktree_lane gate: no lane named %q", slug)
		}
		dir = ln.Path
	}
	var cmdArgs []string
	if strings.TrimSpace(in.GateCmd) != "" {
		cmdArgs = []string{in.GateCmd}
	}
	res, err := lane.RunGate(ctx, dir, cmdArgs...)
	if err != nil {
		return mcpLaneResult{}, err
	}
	state := "pass"
	if !res.Passed {
		state = fmt.Sprintf("fail (exit %d)", res.ExitCode)
	}
	text := fmt.Sprintf("gate %s: %s (%dms)", dir, state, res.Elapsed.Milliseconds())
	if !res.Passed && strings.TrimSpace(res.Output) != "" {
		text += "\n" + strings.TrimSpace(res.Output)
	}
	return mcpLaneResult{Schema: 1, Action: "gate", OK: res.Passed, Text: text, Data: res}, nil
}

func mcpLaneLand(ctx context.Context, repo string, in mcpWorktreeLaneArgs) (mcpLaneResult, error) {
	opts := lane.TrainOptions{Repo: repo, Gate: in.GateCmd}
	if slug := strings.TrimSpace(in.Lane); slug != "" {
		if strings.TrimSpace(in.Message) != "" {
			if ln, _, ok, err := lane.Load(ctx, repo, ids.LaneName(slug)); err == nil && ok {
				if _, cerr := lane.Commit(ctx, ln.Path, in.Message); cerr != nil && !errors.Is(cerr, lane.ErrNothingToCommit) {
					return mcpLaneResult{}, cerr
				}
			}
		}
		entry, err := lane.Enqueue(ctx, repo, slug)
		if err != nil {
			return mcpLaneResult{}, err
		}
		opts.Target = entry.Ref.Target()
	}
	res, err := lane.RunTrain(ctx, opts)
	if err != nil {
		return mcpLaneResult{}, err
	}
	if slug := strings.TrimSpace(in.Lane); slug != "" && opts.Target == slug {
		lane.PresentLanded(ctx, repo, ids.LaneName(slug), &res)
	}
	if in.Clean {
		for _, r := range res.Landed {
			_ = lane.Remove(ctx, repo, string(r.Lane), false)
		}
	}
	text := fmt.Sprintf("landed=%d ejected=%d waiting=%d", len(res.Landed), len(res.Ejected), len(res.Waiting))
	if res.Review != nil {
		text += "\n" + res.Review.Text()
	}
	return mcpLaneResult{Schema: 1, Action: "land", OK: len(res.Ejected) == 0, Text: text, Data: res}, nil
}

func mcpLaneSweep(ctx context.Context, repo string, dryRun bool) (mcpLaneResult, error) {
	rep, err := SweepWorktrees(ctx, repo, dryRun)
	if err != nil {
		return mcpLaneResult{}, err
	}
	text := fmt.Sprintf("sweep removed=%d branches=%d skipped=%d", len(rep.Removed), len(rep.Branches), len(rep.Skipped))
	return mcpLaneResult{Schema: 1, Action: "sweep", OK: true, Text: text, Data: rep}, nil
}

func formatMCPVerify(rep review.VerifyReport) string {
	var b strings.Builder
	state := "pass"
	if !rep.Passed {
		state = "fail"
	}
	fmt.Fprintf(&b, "verify (%s): %s checks=%d files=%d (%dms)", rep.Scope, state, len(rep.Checks), rep.Files, rep.DurationMS)
	if rep.Note != "" {
		fmt.Fprintf(&b, "\n  %s", rep.Note)
	}
	for _, c := range rep.Checks {
		fmt.Fprintf(&b, "\n  %-10s %-4s %dms %s", c.Name, c.Status, c.DurationMS, c.Summary)
		if c.Status == "fail" && c.Output != "" {
			fmt.Fprintf(&b, "\n%s", c.Output)
		}
	}
	return b.String()
}

func formatMCPFleet(rep remote.FleetSyncReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "fleet %s (%dms):", rep.Mode, rep.DurationMS)
	for _, h := range rep.Hosts {
		fmt.Fprintf(&b, "\n  %-18s head=%s pull=%s install=%s proxy=%s dbx=%s status=%s",
			h.Host, h.Head, h.Pull, h.Install, h.Proxy, h.Databricks, h.Status)
		if h.Detail != "" && h.Status == "failed" {
			fmt.Fprintf(&b, "\n    %s", strings.ReplaceAll(h.Detail, "\n", " | "))
		}
	}
	for _, s := range rep.Skipped {
		fmt.Fprintf(&b, "\n  skipped: %s", s)
	}
	return b.String()
}
