package sdk

import (
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	copilot "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
)

func shellReq(wd, c string) copilot.PermissionRequest {
	return rpc.PermissionRequestShell{FullCommandText: c, ResolvedWorkingDirectory: &wd}
}

func writeReq(f string) copilot.PermissionRequest { return rpc.PermissionRequestWrite{FileName: f} }

// The session loads the harness hooks dir explicitly, on the single-route and registry-route homes alike.
func TestBuildSessionConfigLoadsHookDirectory(t *testing.T) {
	t.Setenv("COPILOT_HOME", "/h/single")
	if got := buildSessionConfig(Options{}).HookDirectories; !slices.Equal(got, []string{"/h/single/hooks"}) {
		t.Fatalf("single route HookDirectories = %v", got)
	}
	got := buildSessionConfig(Options{ChildEnv: []string{"COPILOT_HOME=/h/private"}}).HookDirectories
	if !slices.Equal(got, []string{"/h/private/hooks"}) {
		t.Fatalf("registry route HookDirectories = %v", got)
	}
}

// formerlyScoped are the requests the removed scoped --tools tier refused; the deny rule names each ruleable one.
func formerlyScoped(wd string) []struct {
	name string
	req  copilot.PermissionRequest
	deny string
} {
	outside := filepath.Join(filepath.Dir(wd), "outside.txt")
	return []struct {
		name string
		req  copilot.PermissionRequest
		deny string
	}{
		{"mcp", rpc.PermissionRequestMCP{ServerName: "github", ToolName: "create_issue"}, "mcp__github__create_issue"},
		{"mcp server-wide", &rpc.PermissionRequestMCP{ServerName: "github", ToolName: "create_issue"}, "mcp__github"},
		{"memory", rpc.PermissionRequestMemory{}, ""},
		{"write .git", writeReq(filepath.Join(wd, ".git", "config")), "Edit(.git/**)"},
		{"write .env", writeReq(filepath.Join(wd, ".env")), "Edit(.env)"},
		{"write state", writeReq(filepath.Join(wd, "state", "vault.db")), "Edit(state/**)"},
		{"write outside workdir", writeReq(outside), "Edit(" + outside + ")"},
		{"shell outside former allowlist", shellReq(wd, "rm -rf build"), "Bash(rm:*)"},
	}
}

// With no dispatch rules --tools approves every formerly scoped kind, and managed org settings still win.
func TestToolsTierApprovesFormerlyScoped(t *testing.T) {
	wd := t.TempDir()
	h := buildSessionConfig(Options{AllowAllTools: true, WorkingDirectory: wd}).OnPermissionRequest
	for _, tc := range formerlyScoped(wd) {
		d, err := h(tc.req, copilot.PermissionInvocation{})
		if _, ok := d.(*rpc.PermissionDecisionApproveOnce); err != nil || !ok {
			t.Errorf("%s: decision %T, err %v; want ApproveOnce", tc.name, d, err)
		}
		d, err = h(tc.req, copilot.PermissionInvocation{ManagedSettingsEnabled: true})
		if _, ok := d.(*rpc.PermissionDecisionNoResult); err != nil || !ok {
			t.Errorf("%s managed: decision %T, err %v; want NoResult", tc.name, d, err)
		}
	}
}

// An approved tool request is recorded so a failed run is not replayed; a denied one is not.
func TestPermissionHandlerRecordsApproval(t *testing.T) {
	for _, tc := range []struct {
		o    Options
		req  copilot.PermissionRequest
		want bool
	}{
		{Options{AllowAllTools: true}, rpc.PermissionRequestRead{}, true},
		{Options{AllowAllTools: false}, rpc.PermissionRequestRead{}, false},
	} {
		var ok atomic.Bool
		if _, err := permissionHandler(tc.o, &ok)(tc.req, copilot.PermissionInvocation{}); err != nil {
			t.Fatal(err)
		}
		if ok.Load() != tc.want {
			t.Errorf("%s: approved = %v, want %v", tc.req.Kind(), ok.Load(), tc.want)
		}
	}
}

// decisionName names a decision for the conformance table.
func decisionName(d rpc.PermissionDecision) string {
	switch d.(type) {
	case *rpc.PermissionDecisionApproveOnce:
		return "approve"
	case *rpc.PermissionDecisionNoResult:
		return "noresult"
	case *rpc.PermissionDecisionReject:
		return "reject"
	}
	return "other"
}

// Copilot column, cells C1 C5 C6 C7 C9: no rules or modes here, so only AllowAllTools and managed settings decide.
func TestPermissionConformanceCopilotColumn(t *testing.T) {
	wd := t.TempDir()
	reqs := []copilot.PermissionRequest{rpc.PermissionRequestRead{}, shellReq(wd, "git status")}
	for _, c := range formerlyScoped(wd) {
		reqs = append(reqs, c.req)
	}
	for _, tc := range []struct {
		cell    string
		o       Options
		managed bool
		want    string
		toolsOn bool
	}{
		// C1, C5 and C7 give the same result in the copilot column.
		{"C1 C5 C7 tools on approves", Options{AllowAllTools: true}, false, "approve", true},
		{"C6 fleet leaves the verdict alone", Options{AllowAllTools: true, Fleet: true}, false, "approve", true},
		// The handler records approval before returning noresult; managed settings then decide the verdict.
		{"managed settings win", Options{AllowAllTools: true}, true, "noresult", true},
		{"C9 tools off rejects", Options{}, false, "reject", false},
		{"C9 tools off ignores managed settings", Options{}, true, "reject", false},
	} {
		t.Run(tc.cell, func(t *testing.T) {
			if got := buildSessionConfig(tc.o).AvailableTools == nil; got != tc.toolsOn {
				t.Errorf("%s: tool list left unset = %v, want %v", tc.cell, got, tc.toolsOn)
			}
			for _, r := range reqs {
				var approved atomic.Bool
				inv := copilot.PermissionInvocation{ManagedSettingsEnabled: tc.managed}
				d, err := permissionHandler(tc.o, &approved)(r, inv)
				if err != nil {
					t.Fatalf("%s/%s: %v", tc.cell, r.Kind(), err)
				}
				if got := decisionName(d); got != tc.want || approved.Load() != tc.toolsOn {
					t.Errorf("%s/%s: %s approved %v; want %s %v", tc.cell, r.Kind(), got, approved.Load(), tc.want, tc.toolsOn)
				}
			}
		})
	}
}
