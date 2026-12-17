package proc_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestRunScriptPythonFreshStateAndStartupEnvironment(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	dir := t.TempDir()
	spec := proc.ScriptSpec{Interpreter: "python3", Env: []string{"PATH=" + os.Getenv("PATH"), "PROBE_TOKEN=first", "PYTHONHASHSEED=0"}}
	spec.Args = []string{"-c", "import os,builtins; os.environ['CHILD_ONLY']='yes'; builtins.CHILD_ONLY=1; print(os.getenv('PROBE_TOKEN'))"}
	res, err := proc.RunScript(context.Background(), dir, spec)
	if err != nil || string(res.Stdout) != "first\n" {
		t.Fatalf("first request: %+v %v", res, err)
	}
	spec.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONHASHSEED=0", "PYTHONWARNINGS=error"}
	spec.Args = []string{"-c", "import os,sys,builtins; print(os.getenv('PROBE_TOKEN'), os.getenv('CHILD_ONLY'), hasattr(builtins, 'CHILD_ONLY')); print(sys.flags.isolated, sys.flags.no_site, sys.flags.ignore_environment); print('socket' in sys.modules, 'array' in sys.modules)"}
	res, err = proc.RunScript(context.Background(), dir, spec)
	if err != nil || string(res.Stdout) != "None None False\n0 0 0\nFalse False\n" {
		t.Fatalf("fresh state: %+v %v", res, err)
	}
	spec.Args = []string{"-c", "import warnings; warnings.warn('probe')"}
	res, err = proc.RunScript(context.Background(), dir, spec)
	if err == nil || res.ExitCode != 1 || !strings.Contains(string(res.Stderr), "UserWarning: probe") {
		t.Fatalf("startup env: %+v %v", res, err)
	}
}

func TestRunScriptRechecksProjectPinsAndExplicitSelections(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("shell fixture requires Unix")
	}
	root := t.TempDir()
	shimDir := filepath.Join(root, "pyenv", "shims")
	writeInterpreter(t, filepath.Join(shimDir, "python3"), "shim")
	for _, version := range []string{"3.11", "3.12"} {
		writeInterpreter(t, filepath.Join(root, "pyenv", "versions", version, "bin", "python3"), version)
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := proc.ScriptSpec{Interpreter: "python3", Dir: project, Env: []string{"PATH=" + shimDir}, Args: []string{"-c", "pass"}}
	state := t.TempDir()
	for _, version := range []string{"3.11", "3.12"} {
		if err := os.WriteFile(filepath.Join(project, ".python-version"), []byte(version), 0o600); err != nil {
			t.Fatal(err)
		}
		assertScriptVersion(t, state, spec, version)
	}
	spec.Env = append(spec.Env, "PYENV_VERSION=3.11")
	assertScriptVersion(t, state, spec, "3.11")
	spec.Env = append(spec.Env, "PYENV_DIR="+root)
	assertScriptVersion(t, state, spec, "shim")
}

func writeInterpreter(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' '"+value+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertScriptVersion(t *testing.T, state string, spec proc.ScriptSpec, want string) {
	t.Helper()
	res, err := proc.RunScript(context.Background(), state, spec)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != want {
		t.Fatalf("selection want %s: %+v %v", want, res, err)
	}
}

func BenchmarkWorkerAcquireRelease(b *testing.B) {
	dir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		release, err := proc.AcquireWorker(context.Background(), dir)
		if err != nil {
			b.Fatal(err)
		}
		release()
	}
}
