package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/ops/devices"
	"github.com/edotau/claude-code/internal/verb"
)

func newTestPeerRPCServer(t *testing.T, run dispatchCmdRunner) (*devices.Client, *[]byte) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // the owner's state opts dispatch into a live Jev call (0.4 s each)
	var gotRaw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req devices.RPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode rpc request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.Method != "dispatches.start" {
			t.Errorf("unexpected method %q", req.Method)
		}
		gotRaw = append([]byte(nil), req.Params...)
		res, err := rpcDispatchesStartWith(r.Context(), req.Params, run)
		resp := devices.RPCResponse{Schema: devices.Schema, ID: req.ID, OK: err == nil}
		if err != nil {
			resp.Error = &devices.Error{Schema: devices.Schema, Code: "failed", Message: err.Error()}
		} else {
			resp.Result, _ = json.Marshal(res)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return devices.NewClient(srv.URL, ""), &gotRaw
}

func TestPeerDispatchForwardsAllFlags(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	workdir := t.TempDir()
	var gotArgs []string
	var gotStdin string
	run := func(_ context.Context, args []string, stdin string) ([]byte, []byte, error) {
		gotArgs = append([]string(nil), args...)
		gotStdin = stdin
		out, _ := json.Marshal(bgDispatchReport{
			ID: "20261207T000000.000-claude", Agent: route.AgentClaude, Model: "claude-opus-4-6", Status: "running",
		})
		return out, nil, nil
	}
	c, gotRaw := newTestPeerRPCServer(t, run)

	args := []string{
		"--agent", "claude", "--provider", "databricks", "--profile", "work", "--model", "opus",
		"--pool", "databricks", "--tier", "deep", "--runner", "pi", "--effort", "high",
		"--fallback", "none", "--role", "reviewer", "--timeout", "2m", "--direct",
		"--tools=false", "--ability", "code-mode=native", "--ability", "fan-out",
		"--workdir", workdir, "--format", "json", "--", "audit auth",
	}
	var out, errBuf bytes.Buffer
	code := peerDispatch(context.Background(), c, args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf})
	if code != verb.ExitOK {
		t.Fatalf("peerDispatch = %d, err=%q", code, errBuf.String())
	}
	assertFullDispatchParams(t, *gotRaw, workdir)
	assertFullDispatchChildArgs(t, gotArgs, gotStdin, workdir)
}

func assertFullDispatchParams(t *testing.T, raw []byte, workdir string) {
	t.Helper()
	var p dispatchesStartParams
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("unmarshal params: %v", err)
	}
	if p.Pool != "databricks" || p.Tier != "deep" || p.Runner != "pi" || p.Fallback != "none" || p.Role != "reviewer" {
		t.Errorf("routing params mismatch: %+v", p)
	}
	if p.Timeout != "2m0s" || !p.Direct || p.DryRun || p.Workdir != workdir {
		t.Errorf("execution params mismatch: %+v", p)
	}
	if p.Tools == nil || *p.Tools {
		t.Errorf("Tools = %v, want *false", p.Tools)
	}
	wantAbilities := []string{"code-mode=native", "fan-out"}
	if !reflect.DeepEqual(p.Abilities, wantAbilities) {
		t.Errorf("Abilities = %v, want %v", p.Abilities, wantAbilities)
	}
}

func assertFullDispatchChildArgs(t *testing.T, gotArgs []string, gotStdin, workdir string) {
	t.Helper()
	want := []string{
		"agents", "dispatch", "--background", "--format", "json",
		"--agent", "claude", "--provider", "databricks", "--profile", "work", "--model", "opus",
		"--runner", "pi", "--tier", "deep", "--effort", "high", "--pool", "databricks",
		"--fallback", "none", "--role", "reviewer", "--timeout", "2m0s", "--workdir", workdir,
		"--direct", "--tools=false", "--ability", "code-mode=native", "--ability", "fan-out",
		"--", "-",
	}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Errorf("child args =\n%v\nwant:\n%v", gotArgs, want)
	}
	if gotStdin != "audit auth" {
		t.Errorf("child stdin = %q, want %q", gotStdin, "audit auth")
	}
}

func TestPeerDispatchToolsTriState(t *testing.T) {
	cases := []struct {
		name      string
		flagArgs  []string
		wantNil   bool
		wantVal   bool
		wantChild string
	}{
		{name: "unset", wantNil: true},
		{name: "false", flagArgs: []string{"--tools=false"}, wantVal: false, wantChild: "--tools=false"},
		{name: "true", flagArgs: []string{"--tools=true"}, wantVal: true, wantChild: "--tools=true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotArgs []string
			run := func(_ context.Context, args []string, _ string) ([]byte, []byte, error) {
				gotArgs = append([]string(nil), args...)
				out, _ := json.Marshal(bgDispatchReport{ID: "id-1", Status: "running"})
				return out, nil, nil
			}
			c, gotRaw := newTestPeerRPCServer(t, run)
			args := append(append([]string{}, tc.flagArgs...), "--", "hello")
			var out, errBuf bytes.Buffer
			if code := peerDispatch(context.Background(), c, args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}); code != verb.ExitOK {
				t.Fatalf("peerDispatch = %d, err=%q", code, errBuf.String())
			}
			var p dispatchesStartParams
			_ = json.Unmarshal(*gotRaw, &p)
			if tc.wantNil {
				if p.Tools != nil || slices.Contains(gotArgs, "--tools=true") || slices.Contains(gotArgs, "--tools=false") {
					t.Errorf("unset tools leaked: param=%v args=%v", p.Tools, gotArgs)
				}
				return
			}
			if p.Tools == nil || *p.Tools != tc.wantVal || !slices.Contains(gotArgs, tc.wantChild) {
				t.Errorf("explicit tools mismatch: param=%v args=%v want=%s", p.Tools, gotArgs, tc.wantChild)
			}
		})
	}
}

func TestPeerDispatchDryRunNoBackground(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	preview := dispatchPreview{
		Plan: route.RoutePlan{
			Request: route.RouteRequest{Overlay: route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks}},
			Hops:    []route.Hop{{Route: route.Resolved{Agent: route.AgentClaude, Provider: "databricks", Model: "claude-opus-4-6", Runner: route.RunnerPi}}},
		},
		Abilities: []subagents.AbilityPlan{{Ability: subagents.AbilityCodeMode, Asked: subagents.ViaNative, Used: subagents.ViaNative, Applied: true}},
	}
	var gotArgs []string
	run := func(_ context.Context, args []string, _ string) ([]byte, []byte, error) {
		gotArgs = append([]string(nil), args...)
		out, _ := json.Marshal(preview)
		return out, nil, nil
	}
	c, _ := newTestPeerRPCServer(t, run)

	for _, format := range []string{"json", "text"} {
		gotArgs = nil
		var out, errBuf bytes.Buffer
		args := []string{"--pool", "databricks", "--dry-run", "--format", format, "--", "plan only"}
		code := peerDispatch(context.Background(), c, args, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf})
		if code != verb.ExitOK {
			t.Fatalf("format=%s peerDispatch(--dry-run) = %d, err=%q", format, code, errBuf.String())
		}
		if slices.Contains(gotArgs, "--background") {
			t.Fatalf("dry-run must never pass --background: %v", gotArgs)
		}
		if !slices.Contains(gotArgs, "--dry-run") || !slices.Contains(gotArgs, "--pool") {
			t.Errorf("dry-run child args missing expected flags: %v", gotArgs)
		}
		if format == "json" {
			var decoded dispatchPreview
			if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || len(decoded.Plan.Hops) != 1 {
				t.Errorf("dry-run json output invalid: err=%v out=%q", err, out.String())
			}
		} else if !strings.Contains(out.String(), "databricks") {
			t.Errorf("dry-run text output missing provider: %q", out.String())
		}
	}
}

func TestPeerDispatchDryRunNoRouteAndError(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	noRoute := dispatchPreview{Plan: route.RoutePlan{Reason: "no matching provider in pool databricks"}}
	runNoRoute := func(_ context.Context, args []string, _ string) ([]byte, []byte, error) {
		if slices.Contains(args, "--background") {
			t.Fatalf("dry-run must never pass --background: %v", args)
		}
		out, _ := json.Marshal(noRoute)
		return out, nil, errors.New("exit status 1")
	}
	c, _ := newTestPeerRPCServer(t, runNoRoute)
	var out, errBuf bytes.Buffer
	code := peerDispatch(context.Background(), c, []string{"--pool", "databricks", "--dry-run", "--format", "json", "--", "check"},
		verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf})
	if code != verb.ExitRuntime {
		t.Fatalf("no-route dry-run code = %d, want %d", code, verb.ExitRuntime)
	}
	var got dispatchPreview
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Plan.Reason != noRoute.Plan.Reason {
		t.Errorf("no-route dry-run preview = %+v (err=%v), want reason %q", got, err, noRoute.Plan.Reason)
	}

	raw, _ := json.Marshal(dispatchesStartParams{Task: "check", DryRun: true})
	_, err := rpcDispatchesStartWith(context.Background(), raw, func(context.Context, []string, string) ([]byte, []byte, error) {
		return nil, []byte("vault locked"), errors.New("exit status 1")
	})
	if err == nil || !strings.Contains(err.Error(), "vault locked") {
		t.Errorf("dry-run failure without preview = %v, want stderr message", err)
	}
}
