package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/wire"
)

func TestStampRunnerPiCarriesClaude(t *testing.T) {
	rec := Record{Agent: "claude"}
	res := stampRunner(rec, wire.Result{Agent: "pi", Model: "databricks-grok-4-7", Hops: []wire.Hop{{Agent: "pi"}}})
	if res.Runner != "pi" || res.Asked != "claude" || res.Type != "claude" {
		t.Fatalf("runner %q asked %q type %q", res.Runner, res.Asked, res.Type)
	}
	line := wire.RanOn(res)
	if !strings.HasPrefix(line, "ran on claude · ") {
		t.Fatalf("receipt %q", line)
	}
	rec.Runner, rec.Type = res.Runner, res.Type
	if got := RowLabel(rec); got != "claude" {
		t.Fatalf("row label %q", got)
	}
}

func TestStampRunnerSurvivesWorkspaceRepick(t *testing.T) {
	hops := []wire.Hop{{Agent: "pi"}, {Agent: "pi"}}
	res := stampRunner(Record{Agent: "claude"}, wire.Result{Agent: "pi", Fallback: "claude", Model: "claude-sonnet-5-5", Hops: hops})
	if res.Runner != "pi" || res.Type != "claude" {
		t.Fatalf("runner %q type %q", res.Runner, res.Type)
	}
	hops[0].Agent = "claude"
	if got := stampRunner(Record{Agent: "claude"}, wire.Result{Agent: "pi", Fallback: "claude", Hops: hops}); got.Runner != "" {
		t.Fatalf("a real fallback to pi is no runner: %q", got.Runner)
	}
}

func TestStampRunnerCLIAndCodeMode(t *testing.T) {
	own := stampRunner(Record{Agent: "claude"}, wire.Result{Agent: "claude", Model: "claude-sonnet-5-5"})
	if own.Runner != "" || own.Type != "claude" {
		t.Fatalf("own run: runner %q type %q", own.Runner, own.Type)
	}
	rec := Record{Agent: "pi"}
	rec.Request.Codemode = "on"
	got := stampRunner(rec, wire.Result{Agent: "pi", Model: "databricks-kimi-k3"})
	if label := wire.RunLabel(got.Type, got.Runner); label != "coworker" {
		t.Fatalf("code mode: label %q, want coworker", label)
	}
	got = stampRunner(Record{Agent: "pi"}, wire.Result{Agent: "pi", Model: "databricks-kimi-k3"})
	if got.Type != "kimi" || got.Runner != "pi" || got.Asked != "" {
		t.Fatalf("pi ask: runner %q type %q asked %q", got.Runner, got.Type, got.Asked)
	}
}

func TestCodemodeEnv(t *testing.T) {
	cases := []struct {
		agent, mode string
		want        []string
	}{
		{"claude", "on", []string{"CODEMODE=on"}},
		{"opencode", "on", []string{"CODEMODE=on", "OPENCODE_EXPERIMENTAL_CODE_MODE=on"}},
		{"opencode", "off", nil},
		{"opencode", "", nil},
		{"codex", "on", nil},
		{"pi", "on", nil},
	}
	for _, c := range cases {
		if got := CodemodeEnv(c.agent, c.mode); !slices.Equal(got, c.want) {
			t.Errorf("CodemodeEnv(%s,%s) = %v, want %v", c.agent, c.mode, got, c.want)
		}
	}
}

func TestCodemodeOffDropsEnvAndSetsReason(t *testing.T) {
	req := CodemodeOff(context.Background(), "claude", "why", RunOptions{Codemode: "on", Env: []string{"A=1", "CODEMODE=on"}})
	if req.Codemode != "off" || req.CodemodeReason != "why" || !slices.Equal(req.Env, []string{"A=1"}) {
		t.Fatalf("%+v", req)
	}
}

func TestWithCodemodeEnvOwnCLIRunsOff(t *testing.T) {
	req := withCodemodeEnv("codex", RunOptions{Codemode: "on", Tools: true, Env: []string{"A=1", "CODEMODE=on"}})
	if req.Codemode != "off" || req.CodemodeReason == "" || !slices.Equal(req.Env, []string{"A=1"}) {
		t.Fatalf("codex own hop = %q %q %v, want off with a reason and no CODEMODE", req.Codemode, req.CodemodeReason, req.Env)
	}
	if got := withCodemodeEnv("pi", RunOptions{Codemode: "on", Tools: true}); got.Codemode != "on" {
		t.Fatalf("pi hop = %q, want on", got.Codemode)
	}
}
