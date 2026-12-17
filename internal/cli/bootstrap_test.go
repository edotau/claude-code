package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/verb"
)

func bootstrapCLIHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	for _, key := range []string{"CODEX_HOME", "COPILOT_HOME", "GEMINI_CLI_HOME", "OPENCODE_CONFIG_DIR",
		"XDG_CONFIG_HOME", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, "")
	}
	t.Setenv("PATH", home)
	return home
}

func TestBootstrapCLIPlan(t *testing.T) {
	home := bootstrapCLIHome(t)
	var out, stderr bytes.Buffer
	code := NewApp(NewBootstrapVerb()).Run(context.Background(), []string{"bootstrap", "--host", "t3", "--format", "json"},
		verb.IO{Out: &out, Err: &stderr})
	var plan install.BootstrapPlan
	if code != verb.ExitOK || json.Unmarshal(out.Bytes(), &plan) != nil {
		t.Fatalf("code=%d output=%s error=%s", code, &out, &stderr)
	}
	if !plan.ReadOnly || plan.Host.ID != "t3" || plan.Machine.Home != home || plan.MCP.Name != "harness" {
		t.Fatalf("wrong plan: %+v", plan)
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("plan wrote files: %v %v", entries, err)
	}
}

func TestBootstrapCLITextAndControls(t *testing.T) {
	bootstrapCLIHome(t)
	for _, test := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--host", "mcp", "--dry-run"}, verb.ExitOK, "registration still required"},
		{[]string{"--help"}, verb.ExitOK, "--config-dir"},
		{[]string{"--host", "unregistered"}, verb.ExitRuntime, "unknown bootstrap host"},
		{[]string{"--format", "xml"}, verb.ExitUsage, "invalid --format"},
		{[]string{"--apply"}, verb.ExitUsage, "flag provided but not defined"},
		{[]string{"unexpected"}, verb.ExitUsage, "unexpected arguments"},
	} {
		var out, stderr bytes.Buffer
		code := NewBootstrapVerb().Run(context.Background(), test.args, verb.IO{Out: &out, Err: &stderr})
		if code != test.code || !strings.Contains(out.String()+stderr.String(), test.want) {
			t.Errorf("%v: code=%d out=%s err=%s", test.args, code, &out, &stderr)
		}
	}
}

func TestBootstrapCommandQuoting(t *testing.T) {
	command := install.BootstrapCommand{Command: "/portable home/it's/bin/claude-code",
		Args: []string{"agents", "sync", "--dry-run"}, Env: map[string]string{"HOME": "/portable home/it's"}}
	argv, err := shell.SplitWords(bootstrapCommandLine(command))
	want := append([]string{"env", "HOME=/portable home/it's", command.Command}, command.Args...)
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("command quoting changed arguments: %v %v", argv, err)
	}
}
