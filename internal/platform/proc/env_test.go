package proc_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestScrubEnv(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"SECRET_TOKEN=one",
		"KEEP_ME=1",
		"SECRET_KEEP=2",
		"DROP_ME=x",
		"KEEP_ME=3",
	}
	got := proc.ScrubEnv(env, proc.EnvRules{
		DropNames:    []string{"DROP_ME", "KEEP_ME"},
		DropPrefixes: []string{"SECRET_"},
		KeepNames:    []string{"KEEP_ME", "SECRET_KEEP"},
	})
	want := []string{
		"PATH=/usr/bin",
		"KEEP_ME=1",
		"SECRET_KEEP=2",
		"KEEP_ME=3",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScrubEnv = %v, want %v", got, want)
	}
}

func TestMergeEnvAndScriptEnv(t *testing.T) {
	merged := proc.MergeEnv(
		[]string{"A=1", "DROP=x", "B=2"},
		[]string{"B=override", "C=3", "DROP=y"},
		"DROP",
	)
	want := []string{"A=1", "B=2", "C=3"}
	if !slices.Equal(merged, want) {
		t.Fatalf("MergeEnv = %v, want %v", merged, want)
	}
	t.Setenv("BASH_ENV", "/tmp/slow-profile.sh")
	scriptEnv := proc.ScriptEnv("EXTRA_VAR=ok")
	if !slices.Contains(scriptEnv, "CODEMODE=on") || !slices.Contains(scriptEnv, proc.BashEnvLoaded) ||
		!slices.Contains(scriptEnv, "EXTRA_VAR=ok") {
		t.Fatalf("ScriptEnv missing expected entries: %v", scriptEnv)
	}
	for _, kv := range scriptEnv {
		if len(kv) >= 9 && kv[:9] == "BASH_ENV=" {
			t.Fatalf("ScriptEnv retained BASH_ENV: %q", kv)
		}
	}
}
