package instruction

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const customContextPackYAML = `
timeout_ms: 150
max_var_bytes: 32
max_total_bytes: 256
timed_out_value: "<slow>"
error_value: ""
vars:
  branch: git branch --show-current
  secret: echo token
  slow: sleep 5
  broken: false
template: |
  branch={{.branch}}
  secret={{.secret}}
  slow={{.slow}}
  broken={{.broken}}
`

func TestLoadAndRenderShellContextPack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "custom.yaml"), []byte(customContextPackYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	pack, err := LoadShellContext(dir, "custom")
	if err != nil {
		t.Fatalf("LoadShellContext: %v", err)
	}
	fakeRunner := func(_ context.Context, _, _, command string) (string, error) {
		switch command {
		case "git branch --show-current":
			return "  main\n", nil
		case "echo token":
			return "ghp_1234567890abcdefghijklmnopqrstuvwxyz", nil
		case "sleep 5":
			return "", context.DeadlineExceeded
		default:
			return "", errors.New("exit 1")
		}
	}
	res, err := pack.Render(context.Background(), dir, fakeRunner)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(res.Text, "branch=main") || !strings.Contains(res.Text, "slow=<slow>") {
		t.Fatalf("rendered = %q", res.Text)
	}
	if strings.Contains(res.Text, "ghp_1234567890") {
		t.Fatalf("secret was not redacted: %q", res.Text)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "timed out") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestShellContextRejectsPathTraversalAndUnknownField(t *testing.T) {
	if _, err := LoadShellContext(t.TempDir(), "../etc/passwd"); err == nil {
		t.Fatal("expected invalid pack name error")
	}
	if _, err := ParseShellContext("bad", []byte("unknown_key: 1\ntemplate: ok\n")); err == nil {
		t.Fatal("expected unknown field error")
	}
	if p, err := LoadShellContext(t.TempDir(), "git"); err != nil || p.Name != "git" {
		t.Fatalf("builtin git load = %+v, err = %v", p, err)
	}
}
