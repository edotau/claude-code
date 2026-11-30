package rtkwrap

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestNamesAreRTKWords keeps every shim a command rtk rewrites, so a shim never wraps what rtk cannot compress.
func TestNamesAreRTKWords(t *testing.T) {
	words := ruleWords()
	for _, n := range Names {
		if !words[n] {
			t.Errorf("%s is shimmed but not in ruleWords", n)
		}
	}
}

// Guards H1: the rewrite words derive from the Go rule table; rtk's own subcommands are not rewritable heads.
func TestRuleWordsDeriveFromRules(t *testing.T) {
	words := ruleWords()
	for _, w := range []string{"git", "cat", "env"} {
		if !words[w] {
			t.Errorf("ruleWords lacks %q", w)
		}
	}
	for _, w := range []string{"gain", "definitelynotacommand"} {
		if words[w] {
			t.Errorf("ruleWords holds %q", w)
		}
	}
}

func TestEnsureConcurrentLeavesValidDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shims are unix-only")
	}
	bin := filepath.Join(t.TempDir(), "shim")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))
	dir := filepath.Join(t.TempDir(), "bin")
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { errs[i] = Ensure(dir, bin) })
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	for _, n := range Names {
		if got, err := os.Readlink(filepath.Join(dir, n)); err != nil || got != bin {
			t.Fatalf("%s -> %q, %v; want %q", n, got, err, bin)
		}
	}
}

func TestLaunchSetsBashEnvOnlyWhenWrapping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shims are unix-only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	must(t, os.MkdirAll(filepath.Dir(Binary()), 0o755))
	must(t, os.WriteFile(Binary(), []byte("#!/bin/sh\n"), 0o755))
	file := filepath.Join(Dir(), bashEnvName)
	env := Launch([]string{"BASH_ENV=/u/rc"}, "", io.Discard)
	if !slices.Contains(env, "BASH_ENV="+file) || !slices.Contains(env, UserBashEnvVar+"=/u/rc") || slices.Contains(env, "BASH_ENV=/u/rc") {
		t.Errorf("wrapping: env = %v", env)
	}
	if raw, err := os.ReadFile(file); err != nil || !strings.Contains(string(raw), "trap : EXIT") {
		t.Errorf("%s = %q, %v", file, raw, err)
	}
	for _, mode := range []string{"on", "only"} { // code mode after a wrapped launch gets the user's BASH_ENV back
		if got := Launch(env, mode, io.Discard); !slices.Contains(got, "BASH_ENV=/u/rc") || slices.Contains(got, "BASH_ENV="+file) {
			t.Errorf("code mode %s: env = %v", mode, got)
		}
	}
}

func clearCodeModeVars(t *testing.T) {
	t.Helper()
	t.Setenv(CodemodeEnv, "")
	for _, v := range vendorVars() {
		t.Setenv(v, "")
	}
}

func TestCodeModeOffAndEmptyReadFalse(t *testing.T) {
	for v, want := range map[string]bool{"": false, "off": false, "on": true, "only": true, "ON": true, "1": true, "true": true, "no": false} {
		clearCodeModeVars(t)
		t.Setenv(CodemodeEnv, v)
		if got := CodeMode(); got != want {
			t.Errorf("%s=%q: CodeMode() = %v, want %v", CodemodeEnv, v, got, want)
		}
	}
}

func TestLaunchPinsCodemodeOverInherited(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no shim binary: the unusable-shims path
	for mode, want := range map[string]string{"": "CODEMODE=", "off": "CODEMODE=off", "on": "CODEMODE=on"} {
		got := Launch([]string{"CODEMODE=on", "A=1"}, mode, io.Discard)
		if !slices.Contains(got, want) || slices.Contains(got, "CODEMODE=on") != (mode == "on") {
			t.Errorf("Launch(%q) env = %v, want %s only", mode, got, want)
		}
	}
}

func TestCodeModeReadsVendorVariable(t *testing.T) {
	for _, vendor := range []string{"CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "OPENCODE_EXPERIMENTAL_CODE_MODE"} {
		for _, tc := range []struct{ codemode, vendor, src string }{
			{"", "on", vendor}, {"", "1", vendor}, {"", "true", vendor}, {"", "ON", vendor}, {"", "off", ""}, {"", "", ""},
			{"on", "off", CodemodeEnv}, {"off", "on", vendor}, {"on", "on", CodemodeEnv},
		} {
			clearCodeModeVars(t)
			t.Setenv(CodemodeEnv, tc.codemode)
			t.Setenv(vendor, tc.vendor)
			if got, src := CodeMode(), CodeModeSource(); got != (tc.src != "") || src != tc.src {
				t.Errorf("%s=%q %s=%q: CodeMode() = %v, source %q, want %q", CodemodeEnv, tc.codemode, vendor, tc.vendor, got, src, tc.src)
			}
		}
	}
}
