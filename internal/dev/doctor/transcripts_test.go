package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	secretredact "github.com/edotau/claude-code/internal/platform/redact"
)

func TestTranscriptFix(t *testing.T) {
	files, original, young, outside := transcriptFixture(t)
	report := transcriptRun(t, 1, "secrets", "--since", "1")
	if !strings.Contains(report, "matches 8") {
		t.Fatal("report missed placeholder matches")
	}
	transcriptUnchanged(t, append(files, young, outside), original)
	fixed := transcriptRun(t, 0, "secrets", "--fix", "--since", "1")
	for _, want := range []string{"masked files 3, matches masked 6", "temporary task outputs: scanned 1, with matches 1, matches 2, masked files 1", "skipped: not idle 1", "skipped: symlink or outside root 1", "skipped: not yet enabled 1"} {
		if !strings.Contains(fixed, want) {
			t.Fatalf("missing count: %s", want)
		}
	}
	transcriptMasked(t, files, original)
	transcriptUnchanged(t, []string{young, outside}, original)
	again := transcriptRun(t, 0, "secrets", "--fix", "--since", "1")
	if strings.Contains(again, "masked files 1") || strings.Contains(again, "masked files 3") {
		t.Fatal("repeat changed files")
	}
	invalid := filepath.Join(filepath.Dir(young), "invalid.jsonl")
	transcriptWrite(t, invalid, []byte(transcriptFake), 20*time.Minute)
	result := transcriptRun(t, 0, "secrets", "--fix", invalid)
	if !strings.Contains(result, "skipped: would not stay valid 1") {
		t.Fatal("missing invalid-file skip")
	}
	transcriptUnchanged(t, []string{invalid}, []byte(transcriptFake))
}

const transcriptFake = "not a credential! Zq9"

func useTranscriptValues(t *testing.T, records map[string]string) string {
	t.Helper()
	cfg := resolvedPath(doctorVaultScratch(t))
	old := transcriptValues
	t.Cleanup(func() { transcriptValues = old })
	transcriptValues = func() (map[string]string, error) { return records, nil }
	return cfg
}

func transcriptFixture(t *testing.T) ([]string, []byte, string, string) {
	t.Helper()
	escaped := "not a credential! Zq9\"cd\\ef"
	cfg := useTranscriptValues(t, map[string]string{"FAKE_TOKEN": transcriptFake, "FAKE_ESCAPED": escaped})
	home := t.TempDir()
	t.Setenv("HOME", home)
	tmp := t.TempDir() // unresolved: macOS /var is a link, and the store under it must still be fixed
	t.Setenv("TMPDIR", tmp)
	prev := taskOutputRoot
	taskOutputRoot = func() string { return tmp }
	t.Cleanup(func() { taskOutputRoot = prev })
	t.Setenv("TMP", tmp)
	t.Chdir(doctorGitFixture(t, false))
	b, err := json.Marshal(map[string]string{"raw": transcriptFake, "escaped": escaped})
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	var files []string
	for _, rel := range []string{"projects/p/s.jsonl", "projects/p/s/subagents/agent-a.jsonl", "projects/p/s/tool-results/a.txt", "tasks/a.output", "state/harness/dispatch/a.log", "state/harness/results/a.txt", "memory/reports/a.md", "history.jsonl", "state/harness/proxy.log"} {
		path := filepath.Join(cfg, rel)
		transcriptWrite(t, path, b, 20*time.Minute)
		files = append(files, path)
	}
	task := filepath.Join(tmp, fmt.Sprintf("claude-%d", os.Getuid()), "p", "tasks", "a.output")
	transcriptWrite(t, task, b, 20*time.Minute)
	files = append(files, task)
	young := filepath.Join(cfg, "projects/p/young.jsonl")
	transcriptWrite(t, young, b, time.Minute)
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	transcriptWrite(t, outside, b, 20*time.Minute)
	if err := os.Symlink(outside, filepath.Join(cfg, "projects/p/link.jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".codex/sessions/a.jsonl", ".copilot/session-state/a/events.jsonl"} {
		transcriptWrite(t, filepath.Join(home, rel), b, 20*time.Minute)
	}
	return files, b, young, outside
}

func transcriptWrite(t *testing.T, path string, b []byte, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func transcriptRun(t *testing.T, want int, args ...string) string {
	t.Helper()
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return Run(args) })
	if code != want {
		t.Fatalf("exit=%d want=%d stderr-bytes=%d", code, want, len(stderr))
	}
	if strings.Contains(out+stderr, transcriptFake) {
		t.Fatal("value leaked")
	}
	return out
}

func transcriptUnchanged(t *testing.T, files []string, want []byte) {
	t.Helper()
	for _, path := range files {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("file unexpectedly changed")
		}
	}
}

func transcriptMasked(t *testing.T, files []string, original []byte) {
	t.Helper()
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) != len(original) || bytes.Count(b, []byte("[redacted]")) != 2 {
			t.Fatal("size or masking assertion failed")
		}
		if bytes.Contains(b, []byte("not a credential!")) {
			t.Fatal("planted value remains")
		}
		for line := range bytes.SplitSeq(bytes.TrimSpace(b), []byte{'\n'}) {
			if !json.Valid(line) {
				t.Fatal("invalid JSON after masking")
			}
		}
	}
}

func TestTranscriptWindow(t *testing.T) {
	cfg := useTranscriptValues(t, map[string]string{"FAKE_TOKEN": transcriptFake})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	path := filepath.Join(cfg, "projects", "old.jsonl")
	transcriptWrite(t, path, []byte(transcriptFake), 8*24*time.Hour)
	_, opts := doctorFlags("secrets")
	if opts.days != 7 {
		t.Fatal("default window is not seven days")
	}
	var report bytes.Buffer
	if code, _ := transcriptAudit(&report, false, nil, opts.days); code != 0 {
		t.Fatalf("default exit %d", code)
	}
	if !strings.Contains(report.String(), "claude projects: scanned 0") || !strings.Contains(report.String(), "older (include with --days 0) 1") {
		t.Fatal("old transcript not explicitly skipped")
	}
	report.Reset()
	if code, _ := transcriptAudit(&report, false, nil, 0); code != 1 {
		t.Fatalf("all ages exit %d", code)
	}
	if !strings.Contains(report.String(), "claude projects: scanned 1, with matches 1, matches 1") {
		t.Fatal("all ages did not read old transcript")
	}
}

// Report attribution names only supplied records; unrelated prose is not a needle.
func TestTranscriptBreakdown(t *testing.T) {
	cfg := useTranscriptValues(t, map[string]string{"FAKE_TOKEN": transcriptFake})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	const listed = "unrelated model! prose"

	transcriptWrite(t, filepath.Join(cfg, "projects", "s.jsonl"), []byte(listed+" "+transcriptFake+" "+listed+"\n"), time.Hour)
	var report bytes.Buffer
	_, _ = transcriptAudit(&report, false, nil, 0)
	for _, want := range []string{"claude projects: scanned 1, with matches 1, matches 1,", "vault value: 1 from 1 needles",
		fmt.Sprintf(`FAKE_TOKEN "" raw %d B: 1`, len(transcriptFake))} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

func TestTranscriptCountBoundary(t *testing.T) {
	m := secretredact.FromValues([]string{transcriptFake})
	counter := secretredact.NewCounter(m)
	forms := []string{transcriptFake, "prefix: " + transcriptFake + " suffix!"}
	for i, form := range forms {
		for _, delta := range []int{-20, -2, 0, 2} {
			input := append(bytes.Repeat([]byte(" "), secretredact.CountWindow+delta), []byte(form)...)
			input = append(input, '\n')
			want := m.Mask(bytes.Clone(input))
			if want != 1 {
				t.Fatal("fixture must contain exactly one match")
			}
			path := filepath.Join(t.TempDir(), "boundary.jsonl")
			transcriptWrite(t, path, input, time.Hour)
			got, err := counter.File(path)
			if err != nil || got != want {
				t.Fatalf("form %d delta %d: count %d want %d error %v", i, delta, got, want, err)
			}
		}
	}
}

func TestTranscriptCountPrefilter(t *testing.T) {
	m := secretredact.FromValues([]string{transcriptFake})
	counter := secretredact.NewCounter(m)
	forms := []string{"ordinary prose", transcriptFake, "Bearer " + transcriptFake,
		"[redacted]************************", transcriptFake + "; " + transcriptFake,
		"prefix! " + transcriptFake, "Bearer\t" + transcriptFake + "**************************************************",
	}
	for i, form := range forms {
		path := filepath.Join(t.TempDir(), "candidate.txt")
		input := []byte(form)
		transcriptWrite(t, path, input, time.Hour)
		want := m.Mask(bytes.Clone(input))
		got, err := counter.File(path)
		if err != nil || got != want {
			t.Fatalf("case %d: count %d want %d error %v", i, got, want, err)
		}
	}
}

func TestTranscriptCountParity(t *testing.T) {
	values := []string{transcriptFake, transcriptFake[10:] + "!TAIL", "Énergie! qwerty9", "\xffAbc!def ghi012"}
	m := secretredact.FromValues(values)
	counter := secretredact.NewCounter(m)
	random := rand.New(rand.NewPCG(1, 2))
	pieces := []string{"Énergie! qwerty9", "\xffAbc!def ghi012", "plain ", "[redacted]******", transcriptFake,
		transcriptFake[10:] + "!TAIL", "Bearer " + transcriptFake, "\n", " ", "_", "."}
	path := filepath.Join(t.TempDir(), "parity.txt")
	for i := range 200 {
		var input []byte
		for range 20 {
			input = append(input, pieces[random.IntN(len(pieces))]...)
		}
		transcriptWrite(t, path, input, time.Hour)
		want := m.Mask(bytes.Clone(input))
		got, err := counter.File(path)
		if err != nil || got != want {
			t.Fatalf("case %d count %d want %d error %v", i, got, want, err)
		}
	}
}

func BenchmarkTranscriptStore(b *testing.B) {
	for _, count := range []int{1, 500} {
		for _, streaming := range []bool{false, true} {
			b.Run(fmt.Sprintf("files=%d/stream=%t", count, streaming), func(b *testing.B) {
				benchmarkTranscriptStore(b, count, streaming)
			})
		}
	}
}

func benchmarkTranscriptStore(b *testing.B, count int, streaming bool) {
	size := 400 << 10
	if count == 1 {
		size = 300 << 20
	}
	files := transcriptBenchmarkFiles(b, count, size)
	m := secretredact.FromValues([]string{transcriptFake})
	counter := secretredact.NewCounter(m)
	b.SetBytes(int64(count * size))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, path := range files {
			var err error
			if streaming {
				_, err = counter.File(path)
			} else {
				var body []byte
				if body, err = os.ReadFile(path); err == nil {
					m.Mask(body)
				}
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func transcriptBenchmarkFiles(b *testing.B, count, size int) []string {
	b.Helper()
	root := b.TempDir()
	block := bytes.Repeat([]byte("ordinary prose. "), 4096)
	files := make([]string, count)
	for i := range count {
		path := filepath.Join(root, fmt.Sprintf("%d.txt", i))
		f, err := os.Create(path)
		if err != nil {
			b.Fatal(err)
		}
		for written := 0; written < size; {
			n, err := f.Write(block[:min(len(block), size-written)])
			if err != nil {
				b.Fatal(err)
			}
			written += n
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
		files[i] = path
	}
	return files
}

// transcriptIsolate points the stores at temp dirs (config, HOME, TMPDIR, cwd) and returns the config dir.
func transcriptIsolate(t *testing.T) string {
	t.Helper()
	cfg := useTranscriptValues(t, map[string]string{"FAKE_TOKEN": transcriptFake})
	t.Setenv("HOME", t.TempDir())
	t.Chdir(doctorGitFixture(t, false))
	return cfg
}

// Guards H8: --fix never writes through a hard link; both names keep their bytes and the store names the file.
func TestTranscriptFixLeavesHardLinkedFile(t *testing.T) {
	cfg := transcriptIsolate(t)
	body := []byte(`{"raw":"` + transcriptFake + `"}` + "\n")
	a := filepath.Join(cfg, "projects", "p", "a.jsonl")
	transcriptWrite(t, a, body, 20*time.Minute)
	b := filepath.Join(t.TempDir(), "b.jsonl") // outside the store, so only a.jsonl is walked
	if err := os.Link(a, b); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	_, out, _ := hosttest.CaptureOutput(t, func() int { return Run([]string{"secrets", "--fix", "--format", "json"}) })
	transcriptUnchanged(t, []string{a, b}, body)
	var doc secretsJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v", err)
	}
	for _, s := range doc.Transcripts.Stores {
		if s.Name != "claude projects" {
			continue
		}
		if s.Skipped["hard link"] != 1 || len(s.HardLinked) != 1 || filepath.Base(s.HardLinked[0]) != "a.jsonl" {
			t.Fatalf("hard link not reported: skipped=%v hard_linked=%v", s.Skipped, s.HardLinked)
		}
		return
	}
	t.Fatal("claude projects store missing from the document")
}

// A hard-linked file refused under --fix adds nothing to the tally.
func TestTranscriptFileRefusedAddsNoTally(t *testing.T) {
	cfg := transcriptIsolate(t)
	m := secretredact.FromValues([]string{transcriptFake})
	a := filepath.Join(cfg, "projects", "p", "a.jsonl")
	transcriptWrite(t, a, []byte(`{"raw":"`+transcriptFake+`"}`+"\n"), 20*time.Minute)
	if err := os.Link(a, filepath.Join(t.TempDir(), "b.jsonl")); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	c := secretredact.NewCounter(m)
	c.Tally = secretredact.NewTally()
	if _, err := transcriptFile(filepath.Dir(a), a, c, true); !errors.Is(err, secretredact.ErrHardLink) {
		t.Fatalf("err %v, want ErrHardLink", err)
	}
	if len(c.Tally.Kinds)+len(c.Tally.Needles)+len(c.Tally.Masks) != 0 {
		t.Fatalf("tally not empty: %+v", c.Tally)
	}
}

// Guards C3: `secrets --format json` on a clean store prints exactly one JSON document on stdout, with the audits map.
func TestSecretsJSONIsOneDocument(t *testing.T) {
	transcriptIsolate(t)
	_, out, _ := hosttest.CaptureOutput(t, func() int { return Run([]string{"secrets", "--format", "json"}) })
	var doc secretsJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v", err)
	}
	for _, key := range []string{"scan", "git", "vault"} {
		if _, ok := doc.Audits[key]; !ok {
			t.Errorf("audits lacks %q: %v", key, doc.Audits)
		}
	}
}

// A target is a file or a directory: a directory selects the files under it, not a sibling sharing its prefix.
func TestTranscriptSelectedDirectoryTarget(t *testing.T) {
	sep := string(filepath.Separator)
	dir := sep + "store" + sep + "proj"
	for path, want := range map[string]bool{
		dir + sep + "a.jsonl":               true,
		dir + sep + "sub" + sep + "b.jsonl": true,
		dir + "-other" + sep + "c.jsonl":    false,
		sep + "store" + sep + "x.jsonl":     false,
	} {
		if got := transcriptSelected(path, []string{dir}); got != want {
			t.Errorf("dir target, %s: selected %v, want %v", path, got, want)
		}
	}
	if !transcriptSelected(dir+sep+"a.jsonl", []string{dir + sep + "a.jsonl"}) || !transcriptSelected(dir, nil) {
		t.Error("exact file target or no targets must still select")
	}
}
