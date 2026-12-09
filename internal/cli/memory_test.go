package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/bank"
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

func TestMemoryInitCreatesArchiveEnvAndArchiveDryRun(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	dir := t.TempDir()
	out, code := memoryVerb(t, runMemoryInit, dir, "--root", t.TempDir(), "--format", "json")
	if code != verb.ExitOK {
		t.Fatalf("memory init(first) = %d %q", code, out)
	}
	var rep memoryInitReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || !rep.ArchiveEnvCreated || rep.OffDiskArchive {
		t.Fatalf("decode first init report: err=%v rep=%+v", err, rep)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory", "archive")); err != nil {
		t.Fatalf("expected local memory/archive before opt-in: %v", err)
	}
	if out, code := memoryVerb(t, runMemoryArchive, dir, "--dry-run"); code != verb.ExitRuntime || !strings.Contains(out, "not enabled") {
		t.Fatalf("memory archive before opt-in = (%d, %q), want ExitRuntime", code, out)
	}
	optIn := "MEMORY_ARCHIVE_ENABLED=true\nMEMORY_ARCHIVE_REMOTE=primary:vault/memory-archive\n"
	if err := os.WriteFile(rep.ArchiveEnv, []byte(optIn), 0o600); err != nil {
		t.Fatal(err)
	}
	out2, code := memoryVerb(t, runMemoryInit, dir, "--root", t.TempDir(), "--format", "json")
	if code != verb.ExitOK {
		t.Fatalf("memory init(opted-in) = %d %q", code, out2)
	}
	var rep2 memoryInitReport
	if err := json.Unmarshal([]byte(out2), &rep2); err != nil || rep2.ArchiveEnvCreated || !rep2.OffDiskArchive {
		t.Fatalf("opted-in init report: err=%v rep=%+v", err, rep2)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory", "archive")); !os.IsNotExist(err) {
		t.Fatalf("expected empty memory/archive removed after opt-in, stat err=%v", err)
	}
	archOut, code := memoryVerb(t, runMemoryArchive, dir, "--dry-run", "--format", "json")
	if code != verb.ExitOK {
		t.Fatalf("memory archive --dry-run = %d %q", code, archOut)
	}
	var archRep bank.ArchiveReport
	if err := json.Unmarshal([]byte(archOut), &archRep); err != nil || !archRep.DryRun || archRep.CandidateFiles != 0 {
		t.Fatalf("archive dry-run report = (%+v, %v)", archRep, err)
	}
	if _, code := memoryVerb(t, runMemoryArchive, dir, "--list", "--restore", "a.tar.zst"); code != verb.ExitUsage {
		t.Fatalf("--list + --restore = %d, want ExitUsage", code)
	}
}
