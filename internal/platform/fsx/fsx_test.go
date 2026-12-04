package fsx_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

func TestWriteAtomicCreatesParentsAndAppliesPerm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "state.json")

	if err := fsx.WriteAtomic(path, []byte(`{"v":1}`), 0o444); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != `{"v":1}` {
		t.Fatalf("ReadFile = %q, %v; want the written bytes", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The owner-write bit is the one permission every OS reports faithfully.
	if info.Mode().Perm()&0o200 != 0 {
		t.Fatalf("mode = %v; want the read-only perm passed to WriteAtomic", info.Mode().Perm())
	}
}

func TestWriteAtomicReplacesWholeFileAndLeavesNoStaging(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, bytes.Repeat([]byte("old-content "), 64), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fsx.WriteAtomic(path, []byte("new"), 0o644); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "new" {
		t.Fatalf("ReadFile = %q, %v; want exactly the new bytes, no tail of the old file", got, err)
	}
	assertOnlyEntries(t, dir, "config.json")
}

func TestWriteAtomicFailureCleansStagingAndKeepsTarget(t *testing.T) {
	dir := t.TempDir()
	// A non-empty directory at the destination makes the final rename fail on every OS.
	target := filepath.Join(dir, "occupied")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := fsx.WriteAtomic(target, []byte("data"), 0o644); err == nil {
		t.Fatal("WriteAtomic over a non-empty directory succeeded; want an error")
	}
	if info, err := os.Stat(filepath.Join(target, "child")); err != nil || !info.IsDir() {
		t.Fatalf("destination was disturbed: %v", err)
	}
	assertOnlyEntries(t, dir, "occupied")
}

func TestWriteAtomicRejectsFileAsParent(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(blocker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fsx.WriteAtomic(filepath.Join(blocker, "child.json"), []byte("x"), 0o644); err == nil {
		t.Fatal("WriteAtomic under a regular file succeeded; want an error")
	}
	if got, _ := os.ReadFile(blocker); string(got) != "keep" {
		t.Fatalf("blocking file content = %q; want it untouched", got)
	}
}

func TestAppendLineTerminatesEachRecordOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")

	for _, line := range []string{`{"n":1}`, "{\"n\":2}\n", ""} {
		if err := fsx.AppendLine(path, []byte(line), 0o600); err != nil {
			t.Fatalf("AppendLine(%q): %v", line, err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"n\":1}\n{\"n\":2}\n\n"; string(got) != want {
		t.Fatalf("log = %q; want %q", got, want)
	}
}

func TestSHA256BytesMatchesFileDigest(t *testing.T) {
	data := []byte("abc")
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" // FIPS 180-2 vector

	if got := fsx.SHA256Bytes(data); got != want {
		t.Fatalf("SHA256Bytes = %s; want %s", got, want)
	}
	path := filepath.Join(t.TempDir(), "blob")
	if err := fsx.WriteAtomic(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.SHA256File(path)
	if err != nil || got != want {
		t.Fatalf("SHA256File = %s, %v; want %s", got, err, want)
	}
	if fsx.SHA256Bytes([]byte("abd")) == want {
		t.Fatal("different input hashed to the same digest")
	}
	if _, err := fsx.SHA256File(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("SHA256File on a missing file succeeded; want an error")
	}
}

func assertOnlyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("entries in %s = %v; want %v (no leftover staging files)", dir, names, want)
	}
}
