package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func bootstrapScriptFixture(t *testing.T) (string, string, string) {
	t.Helper()
	if os.PathSeparator != '/' {
		t.Skip("the shell installer runs on POSIX hosts or WSL")
	}
	script, err := filepath.Abs("../../../bootstrap.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "checkout with spaces")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setupExecutable(t, filepath.Join(bin, "git"), "#!/bin/sh\nprintf 'git:%s\\n' \"$*\" >> \"$BOOTSTRAP_LOG\"\n"+
		"case \"$3\" in branch) printf '%s\\n' \"${BOOTSTRAP_BRANCH:-main}\" ;; status) printf '%s' \"${BOOTSTRAP_DIRTY:-}\" ;; esac\n")
	setupExecutable(t, filepath.Join(bin, "make"), "#!/bin/sh\nprintf 'make:%s\\n' \"$*\" >> \"$BOOTSTRAP_LOG\"\n")
	setupExecutable(t, filepath.Join(bin, "curl"), "#!/bin/sh\nexit 0\n")
	setupExecutable(t, filepath.Join(bin, "claude-code"), "#!/bin/sh\nprintf 'cc\\n' >> \"$BOOTSTRAP_LOG\"\n"+
		"printf '%s\\n' \"$@\" >> \"$BOOTSTRAP_LOG\"\nif [ \"${1:-}\" = --version ]; then echo fixture; fi\n")
	return script, root, filepath.Join(root, "calls.log")
}

func runBootstrapFixture(t *testing.T, script, root, log string, env, args []string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("/bin/bash", append([]string{script}, args...)...)
	base := []string{"CLAUDE_CONFIG_DIR=" + root, "BOOTSTRAP_LOG=" + log,
		"CLAUDE_CODE_BOOTSTRAP_HOST=", "CLAUDE_CODE_REF=main", "PATH=" + filepath.Join(root, "bin") + ":" + os.Getenv("PATH")}
	cmd.Env = proc.ScriptEnv(append(base, env...)...)
	return cmd.CombinedOutput()
}

func TestBootstrapHostPlanUsesDiscoveredPaths(t *testing.T) {
	for _, tc := range []struct {
		host      string
		args, env []string
	}{
		{"t3", []string{"--host", "t3"}, nil},
		{"mcp", []string{"--host=mcp"}, nil},
		{"t3", nil, []string{"CLAUDE_CODE_BOOTSTRAP_HOST=t3"}},
	} {
		script, root, log := bootstrapScriptFixture(t)
		out, err := runBootstrapFixture(t, script, root, log, tc.env, tc.args)
		if err != nil {
			t.Fatalf("bootstrap: %v %s", err, out)
		}
		calls, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		want := "cc\nbootstrap\n--host\n" + tc.host + "\n--root\n" + root + "\n--config-dir\n" + root + "\n--bin-dir\n" + filepath.Join(root, "bin") + "\n"
		if !strings.Contains(string(calls), want) || strings.Contains(string(calls), " init ") {
			t.Fatalf("host forwarding or gitfile detection failed: %s", calls)
		}
	}
}

func TestBootstrapPreservesDirtyAndDifferentBranches(t *testing.T) {
	for _, env := range [][]string{{"BOOTSTRAP_BRANCH=topic"}, {"BOOTSTRAP_DIRTY= M file.go"}} {
		script, root, log := bootstrapScriptFixture(t)
		out, err := runBootstrapFixture(t, script, root, log, env, nil)
		if err != nil {
			t.Fatalf("bootstrap: %v %s", err, out)
		}
		calls, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(calls), " pull ") || strings.Contains(string(calls), " checkout ") {
			t.Fatalf("existing work changed: %s", calls)
		}
	}
}

func TestBootstrapHelpAndInvalidFlagsDoNotInstall(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"--unknown"}, {"--host"}, {"--host", "bad/name"},
		{"--host", "--help"}, {"--host", ""}, {"--host="}, {"--host", "unknown"}, {"--host=unknown"}} {
		script, root, log := bootstrapScriptFixture(t)
		_, err := runBootstrapFixture(t, script, root, log, nil, args)
		if (args[0] == "--help") != (err == nil) {
			t.Fatalf("args=%v err=%v", args, err)
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatalf("help/invalid args ran setup commands: %v", err)
		}
	}
}
