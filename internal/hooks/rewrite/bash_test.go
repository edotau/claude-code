package rewrite_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

func TestRewriteLineWrapKeepAndStrip(t *testing.T) {
	if out := rewrite.DecideLine("git status", false); out.Verdict != shellwrap.VerdictWrapped {
		t.Fatalf("DecideLine(git status) verdict = %q, want %q", out.Verdict, shellwrap.VerdictWrapped)
	}
	got, note, ok := rewrite.RewriteLine("git status", false)
	if !ok || got != "rtk git status" || note == "" {
		t.Fatalf("RewriteLine(git status, false) = (%q, %q, %v); want wrapped with note", got, note, ok)
	}
	got, note, ok = rewrite.RewriteLine("git commit -m msg", false)
	if ok || got != "git commit -m msg" || note != "" {
		t.Fatalf("RewriteLine(git commit, false) = (%q, %q, %v); want untouched keep", got, note, ok)
	}
	got, note, ok = rewrite.RewriteLine("rtk git status", true)
	if !ok || got != "git status" || note == "" {
		t.Fatalf("RewriteLine(rtk git status, true) = (%q, %q, %v); want stripped under CODEMODE", got, note, ok)
	}
}

func TestHandleBashAndCodeModePrecedence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	t.Setenv("CODEMODE", "")
	h := rewrite.New(rewrite.Options{StateDir: tmp})
	if h.Name() != rewrite.ModuleName || len(h.Events()) != 1 || h.Events()[0] != event.PreToolUse {
		t.Fatalf("handler metadata = (%q, %v), want (%q, [PreToolUse])", h.Name(), h.Events(), rewrite.ModuleName)
	}
	ctx := context.Background()

	// Non-bash tools, wrong events, and empty commands pass through unchanged.
	for _, in := range []event.HookInput{
		{Event: event.PreToolUse, ToolName: "Read", ToolInput: map[string]any{"command": "git status"}},
		{Event: event.PostToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "git status"}},
		{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "   "}},
	} {
		if dec, err := h.Handle(ctx, in); err != nil || dec.Action != event.ActionAllow {
			t.Fatalf("passthrough(%+v) = %+v, %v; want allow", in, dec, err)
		}
	}

	// Default mode wraps git status; a session codemode file strips rtk, while explicit CodeMode="off" overrides it.
	dec, err := h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("wrap Bash = %+v, %v; want rewrite to rtk git status", dec, err)
	}
	sessDir := filepath.Join(tmp, "shellwrap", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "sess-cm"), []byte(`{"mode":"on"}`), 0o600); err != nil {
		t.Fatalf("write session mode: %v", err)
	}
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "sess-cm", ToolInput: map[string]any{"command": "rtk git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "git status" {
		t.Fatalf("session codemode strip = %+v, %v; want rewrite to git status", dec, err)
	}
	// Traversal session IDs are rejected, and explicit CodeMode="off" takes precedence over session files.
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "../sess-cm", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("traversal session ID = %+v, %v; want safe fallback wrap", dec, err)
	}
	off := rewrite.New(rewrite.Options{StateDir: tmp, CodeMode: "off"})
	dec, err = off.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "sess-cm", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("explicit off override = %+v, %v; want wrap", dec, err)
	}
}

// rtkContract pins the form each documented command class reaches the shell in; "" means it runs as written.
var rtkContract = []struct{ cmd, want string }{
	{"git status", "rtk git status"},
	{"git log --oneline -5", "rtk git log --oneline -5"},
	{"git diff", "rtk git diff"},
	{"gh pr list", "rtk gh pr list"},
	{"go build ./...", "rtk go build ./..."},
	{"grep foo f", "rtk grep foo f"},
	{"grep foo f | head", "rtk grep foo f | head"},
	{"rg foo", "rtk rg foo"},
	{"find . -name x", "rtk find . -name x"},
	{"ls", "rtk ls"},
	{"tree", "rtk tree"},
	{"diff a b", "rtk diff a b"},
	{"make install", "rtk make install"},
	{"docker ps", "rtk docker ps"},
	{"kubectl get pods", "rtk kubectl get pods"},
	{"kubectl get pods -o json", "rtk kubectl get pods -o json"},
	{"curl https://x", "rtk curl https://x"},
	{"wc -l f", "rtk wc -l f"},
	{"ps aux", "rtk ps aux"},
	{"du -sh .", "rtk du -sh ."},
	{"df -h", "rtk df -h"},
	{"stat f", "rtk stat f"},
	{"jq . f", "rtk jq . f"},
	{"ssh host ls", "rtk ssh host ls"},
	{"golangci-lint run", "rtk golangci-lint run"},
	{"cd x && git status", "cd x && rtk git status"},
	{"FOO=1 git status", "FOO=1 rtk git status"},
	{"oc get pods", ""},
	{"go vet ./...", ""},
	{"ls -la", ""},
	{"rg -n foo", ""},
	{"grep -n foo f", ""},
	{"git grep foo", ""},
	{"rtk bypass git status", ""},
	{"gh pr list --json number", ""},
	{"git log --format=%H", ""},
	{"git status --porcelain", ""},
	{"git ls-files -z", ""},
	{"git rev-parse HEAD", ""},
	{"git config user.name", ""},
	{"git ls-files", ""},
	{"curl -o out https://x", ""},
	{"git commit -m x", ""},
	{"git branch -D x", ""},
	{"go test ./...", ""},
	{"go test -run X ./y", ""},
	{"git status && go test ./...", ""},
	{"rtk git status", ""},
	{"echo hi", ""},
}

func bashInput(cmd, session string) event.HookInput {
	return event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: session, ToolInput: map[string]any{"command": cmd}}
}

func clearCodeModeEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"CODEMODE", "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "OPENCODE_FLAGS"} {
		t.Setenv(k, "")
	}
}

func TestCompactCommandPinsRtkContract(t *testing.T) {
	clearCodeModeEnv(t)
	opts := rewrite.Options{StateDir: t.TempDir()}
	for _, c := range rtkContract {
		if got := rewrite.CompactCommand(bashInput(c.cmd, "s1"), opts); got != c.want {
			t.Errorf("CompactCommand(%q) = %q, want %q", c.cmd, got, c.want)
		}
		hook, _, _ := rewrite.RewriteLine(c.cmd, false)
		if c.want != "" && hook != c.want {
			t.Errorf("hook RewriteLine(%q) = %q, mod form %q: the two paths disagree", c.cmd, hook, c.want)
		}
	}
	nonBash := event.HookInput{Event: event.PreToolUse, ToolName: "Read", ToolInput: map[string]any{"command": "git status"}}
	if got := rewrite.CompactCommand(nonBash, opts); got != "" {
		t.Errorf("CompactCommand(Read) = %q, want no rewrite", got)
	}
}

func TestRtkContractCoversEveryShimmedTool(t *testing.T) {
	for _, tool := range shellwrap.ShimTools() {
		pinned := slices.ContainsFunc(rtkContract, func(c struct{ cmd, want string }) bool {
			return strings.HasPrefix(c.cmd, string(tool)+" ") || c.cmd == string(tool)
		})
		if !pinned {
			t.Errorf("shimmed tool %q has no row in rtkContract; pin how its commands reach the shell", tool)
		}
	}
}

func TestCompactCommandHonoursEveryCodeModeSource(t *testing.T) {
	envs := []struct{ key, val string }{
		{"CODEMODE", "on"}, {"CODEMODE", "only"}, {"CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "on"},
		{"OPENCODE_FLAGS", "full_codemode"},
	}
	for _, e := range envs {
		clearCodeModeEnv(t)
		t.Setenv(e.key, e.val)
		opts := rewrite.Options{StateDir: t.TempDir()}
		if got := rewrite.CompactCommand(bashInput("git status", "s1"), opts); got != "" {
			t.Errorf("%s=%s: CompactCommand(git status) = %q, want raw", e.key, e.val, got)
		}
		if got := rewrite.CompactCommand(bashInput("rtk git status", "s1"), opts); got != "git status" {
			t.Errorf("%s=%s: CompactCommand(rtk git status) = %q, want the prefix stripped", e.key, e.val, got)
		}
	}
	clearCodeModeEnv(t)
	tmp := t.TempDir()
	for _, dir := range []string{"shellwrap", "rtkwrap"} {
		sessDir := filepath.Join(tmp, dir, "sessions")
		if err := os.MkdirAll(sessDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sessDir, "cm-"+dir), []byte(`{"mode":"on"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := rewrite.CompactCommand(bashInput("git status", "cm-"+dir), rewrite.Options{StateDir: tmp}); got != "" {
			t.Errorf("session file under %s: CompactCommand(git status) = %q, want raw", dir, got)
		}
	}
	if got := rewrite.CompactCommand(bashInput("git status", "other"), rewrite.Options{StateDir: tmp}); got != "rtk git status" {
		t.Errorf("session without a code-mode file: CompactCommand(git status) = %q, want rtk git status", got)
	}
}
