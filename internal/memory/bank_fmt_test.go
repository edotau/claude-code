package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// xword is a fixed-width filler token so first-line/continuation capacity is hand-computable.
const xword = "xxxxxxxxxx" // 10 runes

func BenchmarkBankFmtTokenize(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"prose", strings.Repeat("memory formatting preserves words  ", 16)},
		{"protected", strings.Repeat("read `inline code` [the note](https://example.com) <!-- id:deadbeef --> ", 8)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.text)))
			for b.Loop() {
				_ = bankFmtTokenize(tc.text)
			}
		})
	}
}

func BenchmarkFormatBankMarkdown(b *testing.B) {
	text := strings.Repeat("- "+strings.Repeat("memory formatting preserves words ", 8)+"\n", 16)
	b.ReportAllocs()
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		_ = FormatMarkdown(text)
	}
}

// repeatWords returns n copies of xword, space-joined.
func repeatWords(n int) []string {
	w := make([]string, n)
	for i := range w {
		w[i] = xword
	}
	return w
}

func TestFormatBankMarkdownMatchesFenceRun(t *testing.T) {
	t.Parallel()
	words := repeatWords(15)
	longLine := strings.Join(words, " ")
	wrapped := strings.Join(words[:11], " ") + "\n" + strings.Join(words[11:], " ")
	cases := []struct{ name, open, inner, close string }{
		{"backtick ignores tilde", "```md", "~~~", "```"},
		{"tilde ignores backtick", "~~~md", "```", "~~~"},
		{"shorter run does not close", "````md", "```", "`````"},
		{"info string does not close", "```md", "```go", "```"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fenced := c.open + "\n" + c.inner + "\n- " + longLine + "\n  continuation\n" + c.close + "\n"
			input, want := fenced+longLine, fenced+wrapped
			if got := FormatMarkdown(input); got != want {
				t.Fatalf("fenced code or following prose changed incorrectly:\n got: %q\nwant: %q", got, want)
			}
			if got := logicalLineCount(want); got != 6 {
				t.Fatalf("logicalLineCount = %d, want 6 (each fenced line separate, prose joined)", got)
			}
		})
	}
}

// A span wider than the wrap cap is kept whole, over-width.
func TestFormatBankMarkdownNeverSplitsProtectedSpans(t *testing.T) {
	t.Parallel()
	assertProtectedCodeSpan(t)

	link := "[" + strings.Join(repeatWords(6), " ") + "](http://example.com/a/b/c/with/a/long/path/here)"
	line := "read " + link + " " + strings.Join(repeatWords(10), " ")
	out := FormatMarkdown(line)
	if !strings.Contains(out, link) {
		t.Fatalf("link split or altered:\n%s", out)
	}

	marker := "<!-- id:abcdef0123456789 -->"
	line = "- " + strings.Join(repeatWords(12), " ") + " " + marker + " " + strings.Join(repeatWords(3), " ")
	out = FormatMarkdown(line)
	if !strings.Contains(out, marker) {
		t.Fatalf("HTML comment marker split or altered:\n%s", out)
	}
}

func assertProtectedCodeSpan(t *testing.T) {
	t.Helper()
	longCode := "`" + strings.Join(repeatWords(13), " ") + "`" // spaces inside: 13*10+12 = 142 runes, >120
	line := "see " + longCode + " for details"
	out := FormatMarkdown(line)
	if !strings.Contains(out, longCode) {
		t.Fatalf("code span split or altered:\n%s", out)
	}
	for l := range strings.SplitSeq(out, "\n") {
		if l == longCode && utf8RuneCount(l) <= mdlint.Width {
			t.Errorf("expected the lone code-span line to stay over-width (unsplit), got %d runes", utf8RuneCount(l))
		}
	}
}

func utf8RuneCount(s string) int { return len([]rune(s)) }

func TestFormatBankMarkdownUnsplittableTokenStaysOverWidth(t *testing.T) {
	t.Parallel()
	token := strings.Repeat("y", 150)
	out := FormatMarkdown("- " + token)
	assertUnsplittableTokenLine(t, out, token)
}

func assertUnsplittableTokenLine(t *testing.T, out, token string) {
	t.Helper()
	lines := strings.Split(out, "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1 (one unsplittable token): %q", len(lines), out)
	}
	if !strings.Contains(lines[0], token) {
		t.Fatalf("token was altered: %q", lines[0])
	}
	if utf8RuneCount(lines[0]) <= mdlint.Width {
		t.Errorf("expected the unsplittable-token line to stay over-width, got %d runes", utf8RuneCount(lines[0]))
	}
}

// bankFmtFixture is synthetic text shaped like real decisionLog.md/sessionHistory.md entries.
const bankFmtFixture = `# decisionLog

harness_kind: bank

## 2026-10-21 — a long decision about wrap behavior and continuation indent columns for list items

why: because the implementation needed to wrap list items and plain paragraph lines at word boundaries without
ever splitting an inline code span, a markdown link, or an HTML comment marker, and the fix for the continuation
indent bug is covered by its own idempotence case.

- a bullet entry whose text runs well past the one hundred and twenty rune wrap column so it must be
  rewrapped at a word boundary with the continuation indented to the bullet's own content column
- short bullet
  - a nested bullet entry that also runs long enough to need wrapping onto a second continuation line too
1. a numbered item with enough words in it to push well past the wrap column and need its own rewrap
2. short item

See the [full note](http://example.com/some/long/path/that/keeps/the/whole/link/token/glued/together) and
run ` + "`claude-code memory fmt --check`" + ` before committing. <!-- id:deadbeef0123 -->
`

func TestFormatBankMarkdownIdempotent(t *testing.T) {
	t.Parallel()
	once := FormatMarkdown(bankFmtFixture)
	twice := FormatMarkdown(once)
	if once != twice {
		t.Fatalf("not idempotent on the fixture:\nonce:\n%s\ntwice:\n%s", once, twice)
	}

	indented := "   " + strings.Join(repeatWords(15), " ")
	once = FormatMarkdown(indented)
	twice = FormatMarkdown(once)
	if once != twice {
		t.Fatalf("not idempotent on an indented paragraph:\nonce:\n%s\ntwice:\n%s", once, twice)
	}
	for l := range strings.SplitSeq(once, "\n") {
		if !strings.HasPrefix(l, "   ") {
			t.Errorf("continuation line lost its original indent: %q", l)
		}
	}
}

// bankFmtRepoStore builds a cut-over store with one registered repo, returning the store dir.
func bankFmtRepoStore(t *testing.T) (globalDir string) {
	t.Helper()
	isolatedConfig1(t)
	initStore(t)
	if _, err := Init(); err != nil {
		t.Fatal(err)
	}
	return paths.MemoryStoreDir()
}

func TestBankFmtTargetsCoversSixFilesPlusColdTiersNeverMemoryOrIndex(t *testing.T) {
	global := bankFmtRepoStore(t)
	for _, name := range bankFiles {
		write(t, Path(name), "# "+name+"\nbody\n")
	}
	write(t, paths.MemorySub("archive", "sessionHistory-2026-01.md"), "# archived\nbody\n")
	write(t, paths.MemorySub("handoffs", "2026-01-01-x.md"), "# handoff\nbody\n")
	write(t, paths.MemorySub("reports", "review.md"), "# report\nbody\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), nativeIndexFile), "native MEMORY.md\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), catalogFile), "catalog\n")
	write(t, filepath.Join(global, "decisionLog.md"), "# decisionLog\nbody\n")

	files, err := bankFmtTargets()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		Path("activeContext.md"):                                true,
		Path("progress.md"):                                     true,
		Path("decisionLog.md"):                                  true,
		Path("conventions.md"):                                  true,
		Path("sessionHistory.md"):                               true,
		paths.MemorySub("archive", "sessionHistory-2026-01.md"): true,
		paths.MemorySub("handoffs", "2026-01-01-x.md"):          true,
		paths.MemorySub("reports", "review.md"):                 true,
		filepath.Join(global, "decisionLog.md"):                 true,
	}
	got := map[string]bool{}
	for _, f := range files {
		got[f] = true
	}
	for f := range want {
		if !got[f] {
			t.Errorf("bankFmtTargets missing %s", f)
		}
	}
	for _, never := range []string{filepath.Join(paths.MemoryStoreDir(), nativeIndexFile), filepath.Join(paths.MemoryStoreDir(), catalogFile)} {
		if got[never] {
			t.Errorf("bankFmtTargets included %s, want never", never)
		}
	}
}

func TestFormatBankCheckWritesNothingAndListsFiles(t *testing.T) {
	global := bankFmtRepoStore(t)
	target := filepath.Join(global, "decisionLog.md")
	longLine := "- " + strings.Join(repeatWords(15), " ")
	write(t, target, "# decisionLog\n\n"+longLine+"\n")
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	beforeData, _ := os.ReadFile(target)
	headBefore := StoreRepo().headOrEmpty(t)

	changed, err := formatBank(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != target {
		t.Fatalf("changed = %v, want exactly [%s]", changed, target)
	}
	after, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Error("--check mode wrote the file (mtime changed)")
	}
	afterData, _ := os.ReadFile(target)
	if string(beforeData) != string(afterData) {
		t.Error("--check mode wrote the file (bytes changed)")
	}
	if headBefore != StoreRepo().headOrEmpty(t) {
		t.Error("--check mode committed the store")
	}
}

// assertWrappedKeepsWords checks the rewritten file has no over-width line and still holds every word of longLine.
func assertWrappedKeepsWords(t *testing.T, target, longLine string) {
	t.Helper()
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.SplitSeq(string(data), "\n") {
		if utf8RuneCount(l) > mdlint.Width {
			t.Errorf("rewritten file still has an over-width line: %q", l)
		}
	}
	if before, after := strings.Fields(longLine), strings.Fields(string(data)); !wordsSubsequence(before, after) {
		t.Errorf("word content of the wrapped line lost: want words %v present in %v", before, after)
	}
}

func TestFormatBankWritesAndCommitsOnlyOnChange(t *testing.T) {
	global := bankFmtRepoStore(t)
	target := filepath.Join(global, "decisionLog.md")
	longLine := "- " + strings.Join(repeatWords(15), " ")
	write(t, target, "# decisionLog\n\n"+longLine+"\n")

	changed, err := formatBank(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != target {
		t.Fatalf("changed = %v, want exactly [%s]", changed, target)
	}
	assertWrappedKeepsWords(t, target, longLine)
	headAfterFirst := StoreRepo().headOrEmpty(t)
	if headAfterFirst == "" {
		t.Fatal("expected a commit after a real change, got no HEAD")
	}
	if st, err := StoreRepo().status(storeRels(changed)...); err != nil || len(st) != 0 {
		t.Fatalf("formatted file dirty after fmt commit: status=%v err=%v", st, err)
	}

	assertBankFmtNoOp(t, headAfterFirst)
}

func assertBankFmtNoOp(t *testing.T, headAfterFirst string) {
	t.Helper()
	changed, err := formatBank(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 0 {
		t.Fatalf("second pass changed = %v, want none (already wrapped)", changed)
	}
	if headAfterFirst != StoreRepo().headOrEmpty(t) {
		t.Error("a no-op pass created a new commit")
	}
}

// headOrEmpty is Head() with the error folded away ("" when there is no commit yet).
func (r storeRepo) headOrEmpty(t *testing.T) string {
	t.Helper()
	h, _ := r.head()
	return h
}

// wordsSubsequence reports whether every word in want appears, in order, somewhere in got.
func wordsSubsequence(want, got []string) bool {
	i := 0
	for _, w := range got {
		if i < len(want) && w == want[i] {
			i++
		}
	}
	return i == len(want)
}

// A wrapped line keeps its closing id marker on line 0, the only line entryID reads; no line opens as heading or fence.
func TestWrapKeepsIDOnFirstLine(t *testing.T) {
	t.Parallel()
	for n := 16; n < 26; n++ { // slide "##" and "~~~" across the break column
		in := "- " + strings.Repeat("word ", n) + "## not a heading ~~~ not a fence " + strings.Repeat("tail ", 14) +
			"<!-- id:0a1b2c3d -->"
		out := FormatMarkdown(in)
		lines := strings.Split(out, "\n")
		if len(lines) < 2 || entryID(lines) != "0a1b2c3d" || !strings.HasSuffix(lines[0], " <!-- id:0a1b2c3d -->") {
			t.Fatalf("marker left line 0:\n%s", out)
		}
		for _, ln := range lines[1:] {
			if t0 := strings.TrimSpace(ln); strings.HasPrefix(t0, "#") || strings.HasPrefix(t0, "~~~") {
				t.Errorf("continuation opens as structure: %q", ln)
			}
		}
		assertLintClean(t, out)
	}
}

// assertLintClean fails unless block is a fixed point of the bank renderer and fits mdlint.Width.
func assertLintClean(t *testing.T, block string) {
	t.Helper()
	if cleanNewBlock(block) != block {
		t.Errorf("block lacks a blank line around a heading, list or fence:\n%s", block)
	}
	assertWrapped(t, block)
}

// assertWrapped fails unless the wrap leaves block as it is and every line fits mdlint.Width.
func assertWrapped(t *testing.T, block string) {
	t.Helper()
	if FormatMarkdown(block) != block {
		t.Errorf("block is not wrapped:\n%s", block)
	}
	for ln := range strings.SplitSeq(block, "\n") {
		if utf8RuneCount(ln) > mdlint.Width {
			t.Errorf("line over %d runes: %q", mdlint.Width, ln)
		}
	}
}
