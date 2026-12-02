package memory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const reviseLog = `# Decision Log

## 2026-11-13 — Audit executes tests serially <!-- id:b0000002 -->
Supersedes a0000001. Tests now execute serially.

## 2026-11-13 — Names a missing entry <!-- id:c0000003 -->
Supersedes deadbeef. Unrelated gateway note.

## 2026-11-12 — First of a cycle <!-- id:d0000004 -->
Supersedes e0000005. Gateway cache note.

## 2026-11-12 — Second of a cycle <!-- id:e0000005 -->
Supersedes d0000004. Gateway cache note.

## 2026-11-12 — Keep the old shard layout for audit tests <!-- id:a0000001 -->
Shard layout audit tests run concurrently.
`

// TestSettleStrikesSupersededAndRecallFollows: settle strikes what a newer entry supersedes; recall serves the newer.
func TestSettleStrikesSupersededAndRecallFollows(t *testing.T) {
	tempConfig(t)
	path := Path("decisionLog.md")
	write(t, path, reviseLog)
	if _, err := settleBank(time.Now()); err != nil {
		t.Fatal(err)
	}
	got := mustRead(t, path)
	want := "~~Keep the old shard layout for audit tests~~ <!-- id:a0000001 -->\nReplaced by b0000002 (2026-11-13)."
	if !strings.Contains(got, want) {
		t.Fatalf("old entry not struck with its pointer and id kept; want %q in:\n%s", want, got)
	}
	assertUnmarked(t, got, "c0000003", "d0000004", "e0000005") // a dangling reference and a cycle
	if _, err := settleBank(time.Now()); err != nil || mustRead(t, path) != got {
		t.Fatalf("second settle changed the file (err %v)", err)
	}
	assertRecallFollows(t)
}

// Settle's strike rewrites only the replaced block; unformatted blocks and the header keep their bytes.
func TestSettleSupersedePreservesOtherBlocks(t *testing.T) {
	tempConfig(t)
	long := strings.Repeat("unrelated text with irregular   spaces ", 5)
	keep := []string{"# Log\n>  keep   header\n\n", "## New <!-- id:bbbbbbbb -->\nSupersedes aaaaaaaa.\n\n\n",
		"## Other <!-- id:cccccccc -->\n" + long + "\n\n\n"}
	path := Path("decisionLog.md")
	write(t, path, strings.Join(keep, "")+"## Old <!-- id:aaaaaaaa -->\nOld body.\n")
	if _, err := settleBank(time.Now()); err != nil {
		t.Fatal(err)
	}
	after := mustRead(t, path)
	if !strings.HasPrefix(after, strings.Join(keep, "")) {
		t.Errorf("untouched bytes changed:\n%s", after)
	}
	if !strings.Contains(after, "~~Old~~ <!-- id:aaaaaaaa -->\nReplaced by bbbbbbbb.") {
		t.Errorf("old entry was not marked: %s", after)
	}
}

// A struck conventions title that wraps keeps its id on line 0 and its pointer readable; neighbours keep their bytes.
func TestSettleSupersedeWrappedConventionKeepsPointer(t *testing.T) {
	tempConfig(t)
	old := "- User: " + strings.TrimSpace(strings.Repeat("abcd ", 18)) + " <!-- id:aaaa1111 -->\n" // fits until struck
	other := "- User:   odd " + strings.Repeat("legacy  text ", 14) + "<!-- id:cccc3333 -->\n"
	path := Path("conventions.md")
	write(t, path, "# C\n\n"+old+"\n"+other+"\n- User: new rule <!-- id:bbbb2222 -->\n  Supersedes aaaa1111.\n")
	if _, err := settleBank(time.Now()); err != nil {
		t.Fatal(err)
	}
	after := mustRead(t, path)
	if !strings.Contains(after, "\n"+other+"\n- User: new rule") {
		t.Errorf("untouched entry changed:\n%s", after)
	}
	d := ParseDoc("conventions.md", []byte(after))
	i := slices.IndexFunc(d.Entries, func(e DocEntry) bool { return e.ID == "aaaa1111" })
	if i < 0 {
		t.Fatalf("struck entry lost its id:\n%s", after)
	}
	block := strings.TrimRight(d.Entries[i].block(), "\n")
	if replacedBy(block) != "bbbb2222" || len(d.Entries[i].Lines) < 3 {
		t.Errorf("pointer unreadable or title not wrapped: %q", block)
	}
	assertLintClean(t, block)
	if _, err := settleBank(time.Now()); err != nil || mustRead(t, path) != after {
		t.Errorf("second settle changed the file (err %v)", err)
	}
}

func TestWriteOffsetsSkipFrontmatter(t *testing.T) {
	head := "---\nname: example\n## fake <!-- id:11111111 -->\n---\n\n# Log\n\n"
	entry := "## Real <!-- id:12345678 -->\nbody"
	d := newBankDoc("decisionLog.md", head+entry)
	if len(d.blocks) != 1 || insertionOffset("decisionLog.md", head+entry) != len(head) {
		t.Fatalf("frontmatter comment became an entry: %q, %v", d.blocks, d.starts)
	}
	d.setBlock(0, "## Changed <!-- id:12345678 -->\nbody")
	if !strings.HasPrefix(d.text, head) || strings.HasSuffix(d.text, "\n") {
		t.Errorf("header changed or trailing newline added: %q", d.text)
	}
}

// assertRecallFollows: recall serves the new entry for the old one's terms; review reports the two bad refs.
func assertRecallFollows(t *testing.T) {
	t.Helper()
	picks, _ := recallPicks(context.Background(), "", "shard layout audit run concurrently", false, false)
	if len(picks) != 1 || picks[0].entry.id != "b0000002" {
		t.Fatalf("recall = %+v; want only the replacing entry b0000002", picks)
	}
	if p := reviseBankProblems(); len(p) != 2 || !strings.Contains(strings.Join(p, "\n"), "deadbeef") {
		t.Fatalf("review problems = %q; want the dangling id and the cycle", p)
	}
}

// assertUnmarked fails when any of ids has a strike or a pointer in log.
func assertUnmarked(t *testing.T, log string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if b := blockOf(t, log, id); strings.Contains(b, "~~") || replacedBy(b) != "" {
			t.Errorf("%s was marked", id)
		}
	}
}

// blockOf is the block of the decision log text carrying id.
func blockOf(t *testing.T, log, id string) string {
	t.Helper()
	_, blocks := splitHeadingBlocks(log)
	for _, b := range blocks {
		if ownerID(b) == id {
			return b
		}
	}
	t.Fatalf("no block %s", id)
	return ""
}

func TestReviseDeclarationGrammar(t *testing.T) {
	bullet := FormatMarkdown(markReplaced("- "+strings.Repeat("Convention ", 20)+"<!-- id:bbbbbbbb -->\nBody.", "deadbeef", "2026-11-13"))
	if got := replacedBy(bullet); got != "deadbeef" {
		t.Errorf("formatted bullet pointer = %q in %q", got, bullet)
	}
	for _, c := range []struct{ name, body, ref, pointer string }{
		{"plain", "Supersedes aaaaaaaa.", "aaaaaaaa", ""},
		{"bullet", "- Supersedes aaaaaaaa.", "aaaaaaaa", ""},
		{"wrapped declaration", "Supersedes\n aaaaaaaa.", "aaaaaaaa", ""},
		{"inline sentence", "`Example. Supersedes aaaaaaaa.`", "", ""},
		{"quoted sentence", "\"Example. Supersedes aaaaaaaa.\"", "", ""},
		{"backtick id", "supersedes `aaaaaaaa`.", "aaaaaaaa", ""},
		{"quoted title", "SUPERSEDES \"quoted title\" (aaaaaaaa).", "aaaaaaaa", ""},
		{"inline example", "The example `Supersedes aaaaaaaa.` shows syntax.", "", ""},
		{"quoted example", "\"Supersedes aaaaaaaa.\"", "", ""},
		{"blockquote", "> Supersedes aaaaaaaa.", "", ""},
		{"fenced", "```\nSupersedes aaaaaaaa.\nReplaced by deadbeef.\n```", "", ""},
		{"quoted pointer", "\"Replaced by deadbeef.\"", "", ""},
		{"body pointer", "Example follows.\nReplaced by deadbeef.", "", ""},
		{"wrapped pointer", "  Replaced by\n  deadbeef (2026-11-13).\nBody.", "", "deadbeef"},
		{"slug id", "Supersedes `b5ad9e07-semorder`.", "b5ad9e07-semorder", ""},
		{"sentence", "Changed direction. Supersedes aaaaaaaa.", "aaaaaaaa", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := "## Title <!-- id:bbbbbbbb -->\n" + c.body
			if got := strings.Join(revisedIDs(b, "bbbbbbbb"), ","); got != c.ref {
				t.Errorf("refs = %q, want %q", got, c.ref)
			}
			if got := replacedBy(b); got != c.pointer {
				t.Errorf("pointer = %q, want %q", got, c.pointer)
			}
		})
	}
}

func TestReviseRecallBoundaries(t *testing.T) {
	for _, mode := range []string{"missing", "eight hops", "nine hops", "routed", "all"} {
		t.Run(mode, func(t *testing.T) {
			tempConfig(t)
			if mode == "routed" || mode == "all" {
				assertReviseCorpus(t)
				return
			}
			assertReviseChain(t, mode)
		})
	}
}

func assertReviseCorpus(t *testing.T) {
	t.Helper()
	old := markReplaced("## Old <!-- id:aaaaaaaa -->\nunique quasar shard layout audit.", "bbbbbbbb", "")
	write(t, Path("decisionLog.md"), rejoin("# Log", []string{old, "## New <!-- id:bbbbbbbb -->\nNew policy."}))
	hits := SearchBank("projb unique quasar shard layout audit", 1)
	if len(hits) != 1 || hits[0].ID != "bbbbbbbb" {
		t.Fatalf("recall = %+v, want bbbbbbbb", hits)
	}
}

func assertReviseFallback(t *testing.T, mode string, hits []SearchHit) {
	t.Helper()
	if mode == "eight hops" {
		return
	}
	if !hits[0].UnresolvedReplacement {
		t.Fatal("unresolved original was not flagged")
	}
	if candidates, _ := recallTier(hits, false, 1); len(candidates) != 1 {
		t.Fatal("recall filtered unresolved original")
	}
}

func assertReviseChain(t *testing.T, mode string) {
	t.Helper()
	hops := reviseHopCap
	if mode == "nine hops" {
		hops++
	}
	var blocks []string
	for i := 0; i <= hops; i++ {
		b := fmt.Sprintf("## Entry <!-- id:%08x -->\nterminal payload", i+1)
		if i < hops {
			b = markReplaced(b, fmt.Sprintf("%08x", i+2), "")
		}
		blocks = append(blocks, b)
	}
	path := Path("decisionLog.md")
	write(t, path, rejoin("# Log", blocks))
	files := []corpusFile{{bank: "local", path: path, mode: segEntries}}
	if mode == "missing" {
		files = nil
	}
	got := followReplaced([]SearchHit{{ID: "00000001", Block: blocks[0], Score: 5, Matched: 3}}, files, loadSegments(files, true, nil))
	want := fmt.Sprintf("%08x", hops+1)
	if mode != "eight hops" {
		want = "00000001"
	}
	if len(got) != 1 || got[0].ID != want {
		t.Fatalf("follow = %+v, want %s", got, want)
	}
	assertReviseFallback(t, mode, got)
}
