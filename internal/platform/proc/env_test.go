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
