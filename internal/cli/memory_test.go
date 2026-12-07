package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/verb"
)

// memoryVerb runs one memory subcommand against the test's own bank and returns its output and exit code.
func memoryVerb(t *testing.T, run func(context.Context, []string, verb.IO) int, dir string, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	bank := []string{"--bank", filepath.Join(dir, "memory"), "--db", filepath.Join(dir, "state", "memory.db")}
	code := run(t.Context(), append(bank, args...), verb.IO{In: strings.NewReader(""), Out: &out, Err: &out})
	return out.String(), code
}

func TestMemoryVerbsRememberThenFindTheNote(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	dir := t.TempDir()
	if out, code := memoryVerb(t, runMemoryRemember, dir, "--type", "no-such-type", "text"); code != verb.ExitUsage {
		t.Fatalf("remember with an unknown type = %d %q, want a usage error", code, out)
	}
	text := "The widget cache is flushed before a resize"
	if out, code := memoryVerb(t, runMemoryRemember, dir, "--name", "widget-cache", "--about", "pkg:internal/widget", text); code != verb.ExitOK {
		t.Fatalf("remember = %d %q", code, out)
	}
	for name, tc := range map[string]struct {
		run  func(context.Context, []string, verb.IO) int
		args []string
	}{
		"recall":  {runMemoryRecall, []string{"widget", "resize"}},
		"search":  {runMemorySearch, []string{"widget"}},
		"index":   {runMemoryIndex, nil},
		"reindex": {runMemoryReindex, nil},
	} {
		out, code := memoryVerb(t, tc.run, dir, tc.args...)
		if code != verb.ExitOK || (name != "reindex" && !strings.Contains(out, "widget-cache")) {
			t.Fatalf("memory %s = %d %q, want the remembered note", name, code, out)
		}
	}
	if out, code := memoryVerb(t, runMemoryRecall, dir, "zebra", "quokka"); code != verb.ExitOK || strings.Contains(out, "widget-cache") {
		t.Fatalf("recall of unrelated words = %d %q, want no hit", code, out)
	}
	if out, code := memoryVerb(t, runMemoryStale, dir, "--root", t.TempDir()); code != verb.ExitOK {
		t.Fatalf("stale = %d %q; a report never fails", code, out)
	}
}
