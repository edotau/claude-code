package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// searchBanks ranks root's local, home and archive banks plus native topics; top k (0 = all).
func searchBanks(query string, k int) []SearchHit {
	ranked, _, _ := searchRecallTerms(contentTerms(query), k, true)
	return ranked
}

func writeBank(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(paths.MemoryStoreDir(), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, p, body)
}

func recallEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	t.Setenv("CLAUDE_RECALL_SEMANTIC", "")
}

func TestRecallRowsSupplyCorpus(t *testing.T) {
	recallEnv(t)
	writeBank(t, "conventions.md", "# Conventions\n\n- diskonly body\n")
	old := RowRecall
	t.Cleanup(func() { RowRecall = old })
	RowRecall = func([]string) (map[string][]byte, bool) {
		return map[string][]byte{"conventions.md": []byte("# Conventions\n\n- Row zebrafish storage policy\n\n- Unmatched successor body\n")}, true
	}
	hits, files, segs := searchRecallTerms(contentTerms("zebrafish"), 0, true)
	if len(hits) != 1 || !strings.Contains(hits[0].Block, "Row zebrafish") {
		t.Fatalf("recall did not rank row text: %+v", hits)
	}
	for i, f := range files {
		if filepath.Base(f.path) != "conventions.md" {
			continue
		}
		if segs[i] == nil || segs[i].docs() != 2 {
			t.Fatal("row corpus lost the nonmatching segment needed by semantic recall and replacements")
		}
		block, _ := segs[i].doc(1)
		assertRowSemanticRecall(t, f, block, files, segs, hits)
	}
	if got := SearchBank("diskonly", 0); len(got) != 0 {
		t.Fatalf("current rows fell back to Markdown: %+v", got)
	}
}

func assertRowSemanticRecall(t *testing.T, f corpusFile, block string, files []corpusFile, segs []segView, hits []SearchHit) {
	t.Helper()
	h := SearchHit{Bank: f.bank, File: filepath.Base(f.path), Block: block}
	sem := newSemantic([]float32{1}, map[string]vectorRow{"semantic": {BlockHash: hitHash(h), Vec: encodeVec([]float32{1})}})
	ranked, _, _, status := recallSemantic(semanticReady{sem: sem}, files, segs, nil, 1, hits, nil)
	if len(ranked) != 2 || ranked[1].Block != block || status != "ran" {
		t.Fatalf("semantic recall lost the nonmatching row: %+v (%s)", ranked, status)
	}
}

// wantRecallBodies requires lines to lead with the 2 strongest matches as bodies, regardless of entry type.
func wantRecallBodies(t *testing.T, got string, lines []string) {
	t.Helper()
	bodies := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "- [") {
			bodies++
		}
	}
	if bodies != 2 || !strings.HasPrefix(lines[0], "- [conventions.md] aaaa0005") || !strings.HasPrefix(lines[1], "- [sessionHistory.md] aaaa0004") {
		t.Errorf("want the 2 strongest matches as bodies regardless of type:\n%s", got)
	}
}

// wantRecallPointers requires expandable pointers with one date, newest decision first.
func wantRecallPointers(t *testing.T, got string, pointers []string) {
	t.Helper()
	pointer := regexp.MustCompile(`^- (\S+) · \d{4}-\d{2}-\d{2} — Zebra`)
	for _, l := range pointers {
		m := pointer.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("not a pointer with one date: %q", l)
		}
		if _, _, err := ShowBlock(m[1]); err != nil {
			t.Errorf("pointer id %s does not expand: %v", m[1], err)
		}
	}
	if !strings.Contains(pointers[0], "aaaa0002") || !strings.Contains(pointers[1], "aaaa0001") {
		t.Errorf("newest decision must win an exact relevance tie among pointers:\n%s", got)
	}
}

// One pass: struck entries drop, newest decisions lead, two bodies then pointers, archive only when nothing current.
func TestRecallEntriesFilterOrderAndExpand(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n"+
		"## 2026-10-01 — Zebra quota limiter older choice <!-- id:aaaa0001 -->\n\nzebra quota limiter fallback older rationale\n\n"+
		"## 2026-10-20 — Zebra quota limiter newer choice <!-- id:aaaa0002 -->\n\nzebra quota limiter fallback newer rationale\n\n"+
		"## ~~2026-10-25 — Zebra quota limiter struck choice~~ — SUPERSEDED by aaaa0002 <!-- id:aaaa0003 -->\n\nzebra quota limiter fallback struck rationale\n")
	writeBank(t, "sessionHistory.md", "# S\n\n## 2026-10-28 — Zebra quota limiter session narrative <!-- id:aaaa0004 -->\n\nzebra quota limiter fallback narrative\n")
	writeBank(t, "conventions.md", "# C\n\n- Zebra quota limiter fallback convention rule <!-- id:aaaa0005 -->\n")
	writeBank(t, "archive/decisionLog-2026-09.md", "# D\n\n## 2026-09-01 — Zebra quota limiter archived choice <!-- id:aaaa0006 -->\n\nzebra quota limiter fallback archived\n\n"+
		"## 2026-09-02 — Quokka burrow tunnel survey archived <!-- id:aaaa0007 -->\n\nquokka burrow tunnel survey results\n")
	got := PromptRecall(context.Background(), "s1", "zebra quota limiter fallback", io.Discard)
	if !strings.HasPrefix(got, "<!-- memory-recall;") {
		t.Fatalf("header missing: %q", got)
	}
	for _, absent := range []string{"struck", "archived choice"} {
		if strings.Contains(got, absent) {
			t.Errorf("%q must not be injected (superseded / archive with current matches):\n%s", absent, got)
		}
	}
	lines := strings.Split(got, "\n")[1:]
	if len(lines) != 4 {
		t.Fatalf("want 4 entries (2 bodies + 2 pointers), got %d:\n%s", len(lines), got)
	}
	wantRecallBodies(t, got, lines)
	wantRecallPointers(t, got, lines[2:])
	if again := PromptRecall(context.Background(), "s1", "zebra quota limiter fallback", io.Discard); strings.Contains(again, "aaaa0005") || strings.Contains(again, "aaaa0004") {
		t.Errorf("bodies already in context must not repeat:\n%s", again)
	}

	if arch := PromptRecall(context.Background(), "s2", "quokka burrow tunnel survey", io.Discard); !strings.Contains(arch, "aaaa0007") && !strings.Contains(arch, "Quokka burrow") {
		t.Errorf("archive must answer when nothing current matches: %q", arch)
	}
}

// vecServer embeds a text as [count(gamma|zeta), count(delta), 0.1]; slow > 0 stalls every reply.
func slowVecServer(t *testing.T, slow time.Duration) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow > 0 {
			select {
			case <-time.After(slow):
			case <-release:
				return
			}
		}
		var in struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var data []map[string]any
		for i, s := range in.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float32{float32(strings.Count(s, "gamma") + strings.Count(s, "zeta")), float32(strings.Count(s, "delta")), 0.1}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close so a stalled handler lets go
	return srv
}

func useEmbedServer(t *testing.T, srv *httptest.Server) *EmbedClient {
	t.Helper()
	t.Setenv("CLAUDE_PROFILE", "fake") // embedQuery reads the session profile's cache
	c := &EmbedClient{model: "fake-gte", embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return postEmbeddings(ctx, srv.URL, texts, func(http.Header) error { return nil })
	}}
	prev := openEmbedClient
	openEmbedClient = func(context.Context, string, string) (*EmbedClient, error) { return c, nil }
	t.Cleanup(func() { openEmbedClient = prev })
	return c
}

// seven keyword-equal decisions, five slots: the two closest by vector win a slot only when semantic rank is on.
func seedBlendBank(t *testing.T) {
	var b strings.Builder
	b.WriteString("# D\n\n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&b, "## 2026-10-%02d — Plain walrus harbour choice <!-- id:bbbb000%d -->\n\nwalrus harbour tide ledger plain\n\n", i, i)
	}
	for i := 6; i <= 7; i++ {
		fmt.Fprintf(&b, "## 2026-09-%02d — Gamma walrus harbour choice <!-- id:bbbb000%d -->\n\nwalrus harbour tide ledger gamma gamma gamma pad pad pad pad pad pad pad pad pad pad pad pad pad pad pad\n\n", i, i)
	}
	writeBank(t, "decisionLog.md", b.String())
}

func TestRecallBlendsCosineWithKeyword(t *testing.T) {
	recallEnv(t)
	seedBlendBank(t)
	cwd := t.TempDir()
	const prompt = "walrus harbour tide ledger zeta"

	base := PromptRecall(context.Background(), "a", prompt, io.Discard)
	if strings.Contains(base, "bbbb0006") || strings.Contains(base, "bbbb0007") {
		t.Fatalf("fixture invalid: keyword-only already surfaces the gamma entries:\n%s", base)
	}
	c := useEmbedServer(t, slowVecServer(t, 0))
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	blended := PromptRecall(context.Background(), "b", prompt, io.Discard)
	if !strings.Contains(blended, "bbbb0006") || !strings.Contains(blended, "bbbb0007") {
		t.Errorf("cosine must lift the gamma entries into the five slots:\n%s", blended)
	}
	if len(strings.Split(blended, "\n")) != 6 {
		t.Errorf("filters must still cap at 5 entries:\n%s", blended)
	}
}

// recallPicks reads the session profile for its semantic query from the ctx it is handed, not the process env.
func TestRecallPicksSemanticQueryUsesTheCtxProfile(t *testing.T) {
	recallEnv(t)
	seedBlendBank(t)
	cwd := t.TempDir()
	const prompt = "walrus harbour tide ledger zeta"
	if _, _, err := embedChanged(context.Background(), cwd, useEmbedServer(t, slowVecServer(t, 0))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PROFILE", "") // the process names no profile: only the snapshot does
	snap := proc.WithValues(context.Background(), proc.Values{"CLAUDE_PROFILE": "fake"})
	if _, tr := recallPicks(snap, "", prompt, true, true); tr.embeddings != "ran" {
		t.Errorf("snapshot ctx: embeddings = %q, want the semantic query to run on the snapshot's profile", tr.embeddings)
	}
	_ = os.RemoveAll(filepath.Join(paths.MemoryStateDir(), "queryvec")) // a cached vector would answer without a profile
	if _, tr := recallPicks(context.Background(), "", prompt, true, true); !strings.HasPrefix(tr.embeddings, "keyword-only") {
		t.Errorf("no snapshot: embeddings = %q, want keyword-only", tr.embeddings)
	}
}

// A stalled endpoint costs at most the 1.2s budget and the output is exactly the keyword-only result.
func TestRecallFallsBackToKeywordOnTimeout(t *testing.T) {
	recallEnv(t)
	seedBlendBank(t)
	cwd := t.TempDir()
	const prompt = "walrus harbour tide ledger zeta"
	if _, _, err := embedChanged(context.Background(), cwd, useEmbedServer(t, slowVecServer(t, 0))); err != nil {
		t.Fatal(err)
	}
	want := PromptRecall(context.Background(), "kw", prompt, io.Discard) // semantic on, fast endpoint
	t.Setenv("CLAUDE_RECALL_SEMANTIC", "0")
	keyword := PromptRecall(context.Background(), "kw0", prompt, io.Discard)
	t.Setenv("CLAUDE_RECALL_SEMANTIC", "")
	if want == keyword {
		t.Fatalf("fixture invalid: blend and keyword results are identical:\n%s", keyword)
	}

	prevWait := embedRecallWait
	embedRecallWait = 100 * time.Millisecond
	t.Cleanup(func() { embedRecallWait = prevWait })
	useEmbedServer(t, slowVecServer(t, 10*time.Second))
	_ = os.RemoveAll(filepath.Join(paths.MemoryStateDir(), "queryvec")) // the fast run cached this prompt's vector
	start := time.Now()
	got := PromptRecall(context.Background(), "slow", prompt, io.Discard)
	if el := time.Since(start); el > 600*time.Millisecond {
		t.Errorf("recall took %s with a stalled endpoint, budget is ~100ms", el)
	}
	if got != keyword {
		t.Errorf("timeout must fall back to the keyword result:\n got: %s\nwant: %s", got, keyword)
	}
}

// Once the current decision is in context, the same prompt must not fall back to an older archived one.
func TestRecallNoArchiveFallbackWhenCurrentIsSeen(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n## 2026-10-20 — Zebra quota limiter current <!-- id:aaaa0002 -->\n\nzebra quota limiter fallback current\n")
	writeBank(t, "archive/decisionLog-2026-09.md", "# D\n\n## 2026-09-01 — Zebra quota limiter outdated <!-- id:aaaa0006 -->\n\nzebra quota limiter fallback outdated\n")
	if first := PromptRecall(context.Background(), "s1", "zebra quota limiter fallback", io.Discard); !strings.Contains(first, "aaaa0002") {
		t.Fatalf("setup: %q", first)
	}
	if again := PromptRecall(context.Background(), "s1", "zebra quota limiter fallback", io.Discard); again != "" {
		t.Errorf("seen current entry must not be replaced by the archive:\n%s", again)
	}
}

// A prompt sharing no word with the entry it means still recalls it when the vectors are close.
func TestRecallSemanticReachesZeroOverlapEntry(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n## 2026-10-20 — Quokka burrow gamma choice <!-- id:cccc0001 -->\n\nquokka burrow gamma gamma\n\n"+
		"## 2026-10-19 — Walrus harbour plain choice <!-- id:cccc0002 -->\n\nwalrus harbour plain\n")
	cwd := t.TempDir()
	const prompt = "hello world foo bar zeta"
	if got := PromptRecall(context.Background(), "k", prompt, io.Discard); got != "" {
		t.Fatalf("fixture invalid: keyword-only already answers: %q", got)
	}
	c := useEmbedServer(t, slowVecServer(t, 0))
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	got := PromptRecall(context.Background(), "s", prompt, io.Discard)
	if !strings.Contains(got, "cccc0001") || strings.Contains(got, "cccc0002") {
		t.Errorf("want only the semantically close entry:\n%s", got)
	}
}

// Seen entries must not occupy the semantic top-k: with five of them closest, a sixth still surfaces.
func TestRecallSemanticSkipsSeenBeforeTopK(t *testing.T) {
	recallEnv(t)
	var b strings.Builder
	b.WriteString("# D\n\n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "## 2026-10-%02d — Quokka note %d <!-- id:dddd000%d -->\n\nquokka burrow %s\n\n", i, i, i, strings.Repeat("gamma ", i+1))
	}
	writeBank(t, "decisionLog.md", b.String())
	cwd := t.TempDir()
	c := useEmbedServer(t, slowVecServer(t, 0))
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	var seen []SearchHit
	for _, h := range searchBanks("quokka burrow", 0) {
		if !strings.Contains(h.Block, "dddd0006") {
			seen = append(seen, h)
		}
	}
	markSeen("sess", seen, false) // the five closest are already in context
	got := PromptRecall(context.Background(), "sess", "hello world foo bar zeta", io.Discard)
	if !strings.Contains(got, "dddd0006") {
		t.Errorf("the sixth entry never surfaced:\n%s", got)
	}
}

// A current semantic-only match already in context keeps the archive out, same as a keyword one.
func TestRecallNoArchiveFallbackWhenSemanticMatchSeen(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n## 2026-10-20 — Quokka burrow choice <!-- id:eeee0001 -->\n\nquokka burrow gamma gamma\n")
	writeBank(t, "archive/decisionLog-2026-09.md", "# D\n\n## 2026-09-01 — Hello world outdated <!-- id:eeee0009 -->\n\nhello world foo bar older\n")
	cwd := t.TempDir()
	c := useEmbedServer(t, slowVecServer(t, 0))
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	const prompt = "hello world foo bar zeta"
	if first := PromptRecall(context.Background(), "sm", prompt, io.Discard); !strings.Contains(first, "eeee0001") {
		t.Fatalf("setup: semantic match not recalled: %q", first)
	}
	if again := PromptRecall(context.Background(), "sm", prompt, io.Discard); again != "" {
		t.Errorf("seen semantic match must not let the archive answer:\n%s", again)
	}
}

// An edited entry keeps its full keyword score, so a weaker semantic-only match can fall below the floor.
func TestRecallUncachedEntryKeepsFullKeywordScore(t *testing.T) {
	recallEnv(t)
	plain := func(tail string) string {
		return "# D\n\n## 2026-10-20 — Walrus harbour choice <!-- id:ffff0001 -->\n\nwalrus harbour tide ledger " + tail + "\n\n" +
			"## 2026-10-19 — Quokka burrow choice <!-- id:ffff0002 -->\n\nquokka burrow gamma delta\n"
	}
	writeBank(t, "decisionLog.md", plain("original"))
	cwd := t.TempDir()
	c := useEmbedServer(t, slowVecServer(t, 0))
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	writeBank(t, "decisionLog.md", plain("edited after the index")) // ffff0001 now has no valid vector
	got := PromptRecall(context.Background(), "u", "walrus harbour tide ledger zeta", io.Discard)
	if !strings.Contains(got, "ffff0001") || strings.Contains(got, "ffff0002") {
		t.Errorf("the uncached keyword match must retain its full score and floor out the weaker semantic match:\n%s", got)
	}
}

// TestCapRecallLinesDropsWholeTrailingLinesToFitByteBudget: whole trailing lines drop until the block fits.
func TestCapRecallLinesDropsWholeTrailingLinesToFitByteBudget(t *testing.T) {
	long := "\n- " + strings.Repeat("x", 350)
	block, n := capRecallLines([]string{long, long, long})
	if n != 2 || strings.Count(block, long) != 2 {
		t.Fatalf("kept n=%d, want 2 whole lines: %q", n, block)
	}
	if len(block) > agentRecallBlockCapBytes {
		t.Errorf("block is %d bytes, want <= %d", len(block), agentRecallBlockCapBytes)
	}
	if strings.Contains(block, "x…") || strings.Contains(block, "…") {
		t.Errorf("a line was cut mid-string instead of dropped whole: %q", block)
	}
	if block, n := capRecallLines(nil); block != "" || n != 0 {
		t.Errorf("capRecallLines(nil) = (%q, %d), want (\"\", 0)", block, n)
	}
	if _, n := capRecallLines([]string{strings.Repeat("y", 2000)}); n != 0 {
		t.Errorf("a single line too big alone must drop to empty, got n=%d", n)
	}
}

const recallTask = "stage the deploy pipeline staging signoff rollout"

// seedRecallBank writes n id-marked, strongly matching home-bank blocks so AgentRecall has real hits to rank.
func seedRecallBank(t *testing.T, n int) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# Conventions\n\n")
	for i := range n {
		fmt.Fprintf(&b, "- deploy pipeline staging signoff rule %d %s<!-- id:%08x -->\n", i, strings.Repeat("padding ", 40), i+1)
	}
	writeBank(t, "conventions.md", b.String())
}

// AgentRecall cites at most 3 ids and its block (whole lines only) never exceeds the byte budget.
func TestAgentRecallCappedAtThreeHitsAndByteBudget(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	seedRecallBank(t, 5) // more candidates than the k=3 cap
	block, ids := AgentRecall(context.Background(), "", recallTask)
	if len(ids) == 0 || len(ids) > 3 || strings.Count(block, "\n- ") != len(ids) {
		t.Errorf("ids=%v, want 1-3 matching the block's lines: %q", ids, block)
	}
	if len(block) > agentRecallBlockCapBytes || !strings.HasPrefix(block, "\n\n"+assets.MemoryRecallMarker()) {
		t.Errorf("block is %d bytes, want <= %d and marker-led: %q", len(block), agentRecallBlockCapBytes, block)
	}
}

// A home-bank hit comes back, and a marked task returns nothing.
func TestAgentRecallHitsTheBankAndSkipsMarkedTasks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	seedRecallBank(t, 1)
	block, ids := AgentRecall(context.Background(), "test-session", recallTask)
	if len(ids) != 1 || !strings.Contains(block, assets.MemoryRecallMarker()) {
		t.Errorf("ids=%v block=%q, want the one home-bank hit", ids, block)
	}
	if b, i := AgentRecall(context.Background(), "test-session", recallTask+" "+assets.MemoryRecallMarker()); b != "" || i != nil {
		t.Errorf("a task already carrying the marker must return nothing, got %q %v", b, i)
	}
}

// Access boosts break ties without admitting entries that fail relevance gates.
func TestPickTierAccessBoost(t *testing.T) {
	hit := func(id string, score float64, matched int) SearchHit {
		return SearchHit{Score: score, Matched: matched, Bank: "home", File: "decisionLog.md",
			Block: "## 2026-10-01 — Zebra quota " + id + " <!-- id:" + id + " -->\n\nzebra quota limiter fallback"}
	}
	ranked := []SearchHit{hit("aa000001", 10, 3), hit("bb000002", 10, 3)}
	picks, passed := pickTier(ranked, false, 3, nil, nil, map[string]int{"bb000002": 3}, nil, nil)
	if !passed || len(picks) != 2 || picks[0].entry.id != "bb000002" {
		t.Fatalf("the returned-to entry must rank first: %+v (passed %v)", picks, passed)
	}
	picks, _ = pickTier(ranked, false, 3, nil, nil, nil, nil, nil)
	if len(picks) != 2 || picks[0].entry.id != "aa000001" {
		t.Fatalf("without returns the stable keyword order must hold: %+v", picks)
	}

	weak := []SearchHit{hit("aa000001", 10, 3), hit("cc000003", 2, 1)}
	picks, _ = pickTier(weak, false, 3, nil, nil, map[string]int{"cc000003": recallAccessCap}, nil, nil)
	if len(picks) != 1 || picks[0].entry.id != "aa000001" {
		t.Fatalf("a returned-to entry failing the gate must not be admitted: %+v", picks)
	}

	// A boosted top hit must not raise the relative floor: a hit at half the raw top still survives.
	half := []SearchHit{hit("aa000001", 10, 3), hit("cc000003", 5, 3)}
	picks, _ = pickTier(half, false, 3, nil, nil, map[string]int{"aa000001": recallAccessCap}, nil, nil)
	if len(picks) != 2 {
		t.Fatalf("the boost lifted the floor over a qualifying hit: %+v", picks)
	}
}

// Session-root files age out with their session, but survive while the session's count- file is fresh.
func TestPruneSeenSessionRoots(t *testing.T) {
	isolatedConfig(t)
	state := paths.MemoryStateDir()
	old := time.Now().Add(-2 * seenMaxAge)
	const stale, live = "stale-session", "live-session"
	for _, name := range []string{"root-" + stale, "root-" + stale + ".lock", "root-" + live, "root-" + live + ".lock", "count-" + stale, "count-" + live} {
		write(t, filepath.Join(state, name), "x")
		if name != "count-"+live {
			if err := os.Chtimes(filepath.Join(state, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	pruneSeen(filepath.Join(state, "recall-seen"))
	for name, wantGone := range map[string]bool{
		"root-" + stale: true, "root-" + stale + ".lock": true, "count-" + stale: true,
		"root-" + live: false, "root-" + live + ".lock": false,
	} {
		_, err := os.Stat(filepath.Join(state, name))
		if gone := os.IsNotExist(err); gone != wantGone {
			t.Errorf("%s gone=%v, want %v", name, gone, wantGone)
		}
	}
}

// Synthesized agent transcripts age out after seenMaxAge; a fresh one stays.
func TestPruneSeenAgentTranscripts(t *testing.T) {
	isolatedConfig(t)
	dir := filepath.Join(paths.MemoryStateDir(), "agent-transcripts")
	oldF, newF := filepath.Join(dir, "old.jsonl"), filepath.Join(dir, "new.jsonl")
	write(t, oldF, "x")
	write(t, newF, "x")
	old := time.Now().Add(-seenMaxAge - 24*time.Hour)
	if err := os.Chtimes(oldF, old, old); err != nil {
		t.Fatal(err)
	}
	pruneSeen(filepath.Join(paths.MemoryStateDir(), "recall-seen"))
	if _, err := os.Stat(oldF); !os.IsNotExist(err) {
		t.Errorf("8-day-old agent transcript survived the prune: %v", err)
	}
	if _, err := os.Stat(newF); err != nil {
		t.Errorf("fresh agent transcript was removed: %v", err)
	}
}

// Given a bank file session start cannot read, When resetSeen runs, Then its blocks leave the seen set (not shown).
func TestResetSeenDropsBlocksFromAnUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for this user")
	}
	tempConfig(t)
	const sid = "41111111-2222-4333-8444-555555555555"
	bank := filepath.Join(paths.MemoryStoreDir(), "conventions.md")
	write(t, bank, "# C\n\n- focus rule shown at start\n")
	resetSeen(sid, "- focus rule shown at start\n")
	if len(seenBlocks(sid)) != 1 {
		t.Fatalf("readable file: seen %v, want its one block", seenBlocks(sid))
	}
	if err := os.Chmod(bank, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bank, 0o600) })
	resetSeen(sid, "")
	if seen := seenBlocks(sid); len(seen) != 0 {
		t.Errorf("unreadable file: seen %v, want empty (the surface could not show it)", seen)
	}
}

// --load cuts an over-budget block at a rune boundary within recallLoadCap and loads nothing once the budget is spent.
func TestRecallLoadTruncatesOnRuneBoundary(t *testing.T) {
	tempConfig(t)
	const id = "00000001"
	writeBank(t, "conventions.md", "# Conventions\n\n- Feedback: "+strings.Repeat("—", recallLoadCap)+" <!-- id:"+id+" -->\n")
	_, block, err := ShowBlock(id)
	if err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	recallLoad(&out, &errw, []SearchHit{{ID: id}, {ID: id}}, 2)
	loaded := strings.Split(out.String(), "\n<!-- "+id+" -->\n")
	if len(loaded) < 2 || errw.Len() != 0 {
		t.Fatalf("want loaded blocks and no errors, got stdout %q stderr %q", out.String(), errw.String())
	}
	body := strings.TrimSuffix(loaded[1], "\n")
	room := recallLoadCap - len("\n<!-- "+id+" -->\n\n") // the cap counts each block's id wrapper too
	if out.Len() > recallLoadCap || !strings.HasPrefix(strings.TrimSpace(block), body) || !utf8.ValidString(body) ||
		len(body) <= room-utf8.UTFMax {
		t.Errorf("loaded %d bytes, wrote %d, want a valid-UTF-8 block prefix cut just under %d", len(body), out.Len(), room)
	}
}

// TestRecallLoadStopsAfterCut: a rune-boundary cut leaves 1-2 bytes of budget, which must not print the next hit.
func TestRecallLoadStopsAfterCut(t *testing.T) {
	tempConfig(t)
	const long, short = "00000001", "00000002"
	writeBank(t, "conventions.md", "# Conventions\n\n- Feedback: xx"+strings.Repeat("—", recallLoadCap)+" <!-- id:"+long+" -->\n"+
		"- Feedback: short follow-up fact <!-- id:"+short+" -->\n")
	_, block, err := ShowBlock(long)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneStart(strings.TrimSpace(block)[recallLoadCap]) {
		t.Fatal("fixture: the cap must fall inside a rune so the cut leaves budget over")
	}
	var out, errw bytes.Buffer
	recallLoad(&out, &errw, []SearchHit{{ID: long}, {ID: short}}, 2)
	if strings.Contains(out.String(), "<!-- "+short+" -->") || errw.Len() != 0 {
		t.Errorf("a hit after the cut block was loaded as a fragment:\n%q\nstderr %q", out.String()[out.Len()-60:], errw.String())
	}
}

// TestRecallLoadSkipsWhatDoesNotFit: a too-big block is skipped whole, a smaller later one loads; id wrappers count.
func TestRecallLoadSkipsWhatDoesNotFit(t *testing.T) {
	tempConfig(t)
	facts := []string{strings.Repeat("m", 3000), strings.Repeat("b", 2000), "small fact"}
	for i := range 5 { // five blocks whose text fits the cap but whose wrappers do not
		facts = append(facts, strings.Repeat(string(rune('c'+i)), 780))
	}
	var bank strings.Builder
	var hits []SearchHit
	bank.WriteString("# Conventions\n\n")
	for i, fact := range facts {
		id := fmt.Sprintf("%08x", i+1)
		fmt.Fprintf(&bank, "- Feedback: %s <!-- id:%s -->\n", fact, id)
		hits = append(hits, SearchHit{ID: id})
	}
	writeBank(t, "conventions.md", bank.String())
	hits, even := hits[:3], hits[3:]
	var out, errw bytes.Buffer
	recallLoad(&out, &errw, hits, len(hits))
	if got := out.String(); strings.Contains(got, hits[1].ID) || !strings.Contains(got, "small fact") {
		t.Errorf("want the 2000-byte block skipped and the small one loaded after it, got %d bytes:\n%.200s", len(got), got)
	}
	out.Reset()
	if recallLoad(&out, &errw, even, len(even)); out.Len() > recallLoadCap || errw.Len() != 0 {
		t.Errorf("wrote %d bytes, want at most %d; stderr %q", out.Len(), recallLoadCap, errw.String())
	}
}

// The expand header shows once per session and returns after resetSeen; a native topic hit skips its label.
func TestRecallExpandHeaderOncePerSessionAndNativeLabel(t *testing.T) {
	recallEnv(t)
	writeBank(t, "conventions.md", "# C\n\n- Zebra quota limiter fallback convention rule <!-- id:aaaa0005 -->\n\n"+
		"- Quokka burrow tunnel survey convention rule <!-- id:aaaa0006 -->\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), "notes", "zebra-topic.md"),
		"---\nname: zebra-topic\ndescription: zebra quota limiter fallback guidance\n---\nbody\n")
	const sid = "51111111-2222-4333-8444-555555555555"
	first := PromptRecall(context.Background(), sid, "zebra quota limiter fallback", io.Discard)
	second := PromptRecall(context.Background(), sid, "quokka burrow tunnel survey", io.Discard)
	if !strings.HasPrefix(first, "<!-- memory-recall; expand:") || !strings.HasPrefix(second, "<!-- memory-recall -->") {
		t.Fatalf("expand header must lead the first block only:\n%s\n---\n%s", first, second)
	}
	if strings.Contains(first, "[zebra-topic.md]") || !strings.Contains(first, "zebra-topic —") {
		t.Errorf("native topic line must drop its repeated label:\n%s", first)
	}
	if !strings.Contains(first, "[conventions.md]") {
		t.Errorf("typed-bank hit must keep its label:\n%s", first)
	}
	resetSeen(sid, "")
	if got := PromptRecall(context.Background(), sid, "quokka burrow tunnel survey", io.Discard); !strings.HasPrefix(got, "<!-- memory-recall; expand:") {
		t.Errorf("a restarted seen set must show the expand header again: %q", got)
	}
}

func TestRecallTraceSelectedUsesTheRealHeader(t *testing.T) {
	mk := func(id uint64, title string) recallPick {
		return recallPick{entry: memoryEntry{id: fmt.Sprintf("id%d", id), file: strings.Repeat("f", 216) + ".md",
			typ: "convention", body: strings.Repeat("alpha ", 60), title: title}, hit: SearchHit{sum: id}}
	}
	picks := []recallPick{mk(1, "t"), mk(2, "t"), mk(3, strings.Repeat("p", 80))}
	for _, tc := range []struct {
		expand bool
		want   string
	}{{false, "pointer"}, {true, "over cap"}} {
		tr := &recallTrace{rows: []recallCandidate{{key: picks[2].hit.key()}}}
		tr.selected(picks, tc.expand)
		if got := tr.rows[0].outcome; got != tc.want {
			t.Errorf("expand=%v: outcome %q, want %q", tc.expand, got, tc.want)
		}
	}
}

func TestRecallPreviewCapsAtWordBoundaries(t *testing.T) {
	const id = "abcd1234"
	body := strings.Repeat("éclair ", 21)
	title := strings.Repeat("éclair ", 12)
	pick := recallPick{entry: memoryEntry{id: id, file: "f.md", body: body + "boundary tail", title: title + "boundary tail"}}
	got, hits := recallContext([]recallPick{pick, pick, pick}, true)
	lines := strings.Split(got, "\n")
	if len(hits) != 3 || len(lines) != 4 {
		t.Fatalf("want two bodies and a pointer: %q", got)
	}
	if want := "- [f.md] " + id + " · " + strings.TrimSpace(body) + "…"; lines[1] != want {
		t.Errorf("body = %q, want %q", lines[1], want)
	}
	if want := "- " + id + " · " + strings.TrimSpace(title) + "…"; lines[3] != want {
		t.Errorf("undated pointer = %q, want %q", lines[3], want)
	}
}

const benchRecallPrompt = "stage the deploy pipeline staging signoff before router retry policy archive storm"

var benchRecallVocab = strings.Fields("stage deploy pipeline staging signoff rollout router retry policy archive storm native recall " +
	"memory bank hook gate lint build test review branch commit worktree vault secret provider proxy model agent " +
	"dispatch wave plan task verify cache index segment latency budget cap")

// benchBankFile writes one aged bank file of about limit bytes and returns its size; id counts blocks across files.
func benchBankFile(b *testing.B, name string, fi, limit int, wide bool, id *int, ids *[]string, aged time.Time) int {
	b.Helper()
	vocab := benchRecallVocab
	var sb strings.Builder
	sb.WriteString("# ")
	sb.WriteString(filepath.Base(name))
	sb.WriteString("\n\n")
	for sb.Len() < limit {
		words := make([]string, 14)
		for w := range words { // coprime strides plus one rare token per block keep BM25 scores from tying
			words[w] = vocab[(fi*131+*id*17+w*29)%len(vocab)]
		}
		if wide { // a large vocabulary where the prompt's terms are rare, as in a real bank
			for w := range words {
				words[w] = fmt.Sprintf("w%d", (fi*131+*id*17+w*29)%6000)
			}
			if *id%40 == 0 {
				words[0] = vocab[*id%len(vocab)]
			}
		}
		words[len(words)-1] = fmt.Sprintf("tok%d", *id%97)
		fmt.Fprintf(&sb, "- %s <!-- id:%08x -->\n", strings.Join(words, " "), *id)
		if *id%25 == 0 {
			*ids = append(*ids, fmt.Sprintf("%08x", *id))
		}
		*id++
	}
	p := Path(name + ".md")
	write(b, p, sb.String())
	if err := os.Chtimes(p, aged, aged); err != nil {
		b.Fatal(err)
	}
	return sb.Len()
}

// benchRecallCorpus writes 40 aged bank files (about 300 KB) and a fixed access log; it returns the corpus bytes.
func benchRecallCorpus(b *testing.B) int {
	b.Helper()
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Setenv("HOME", b.TempDir())
	b.Setenv(UpdateChildEnv, "")
	b.Setenv("CLAUDE_RECALL_SEMANTIC", "0")
	names := []string{"activeContext", "progress", "decisionLog", "conventions", "sessionHistory"}
	for i := range 17 {
		names = append(names, fmt.Sprintf("feedback/feedback-rule-%02d", i), fmt.Sprintf("notes/note-topic-%02d", i))
	}
	aged := time.Now().Add(-48 * time.Hour)
	total, id := 0, 1
	var ids []string
	for fi, name := range names {
		total += benchBankFile(b, name, fi, 7500, false, &id, &ids, aged)
	}
	for i, hid := range ids {
		logAccess(aged.Add(time.Duration(i)*time.Minute), hid, AccessShow)
	}
	return total
}

// benchRecallBank models a lived-in bank whose 15 MB index is read by a hook process.
func benchRecallBank(b *testing.B) int {
	b.Helper()
	total := benchRecallCorpus(b)
	aged := time.Now().Add(-48 * time.Hour)
	id := 1_000_000
	var ids []string
	for i := range 250 {
		total += benchBankFile(b, fmt.Sprintf("notes/bulk-note-%03d", i), 100+i, 2000, true, &id, &ids, aged)
	}
	for i, kb := range []int{200, 250, 300, 450, 700, 900, 1400, 2000} {
		total += benchBankFile(b, fmt.Sprintf("archive/archive-%02d", i), 400+i, kb*1000, true, &id, &ids, aged)
	}
	var sb strings.Builder
	for i := 0; sb.Len() < 1_300_000; i++ {
		fmt.Fprintf(&sb, "%s -- %s -- memory show\n", aged.Add(time.Duration(i)*time.Second).UTC().Format(time.RFC3339),
			ids[i%len(ids)])
	}
	logPath := accessLogPath()
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(sb.String()); err != nil {
		b.Fatal(err)
	}
	return total
}

func benchRecallColdWarm(b *testing.B, run func()) {
	for _, tc := range []struct {
		name   string
		cold   bool
		corpus func(*testing.B) int
	}{{"cold", true, benchRecallCorpus}, {"warm", false, benchRecallCorpus}, {"bank", false, benchRecallBank}} {
		cold := tc.cold
		b.Run(tc.name, func(b *testing.B) {
			bytes := tc.corpus(b)
			idx := filepath.Join(paths.MemoryStateDir(), recallIndexFile)
			run()
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					b.StopTimer()
					if err := os.Remove(idx); err != nil && !os.IsNotExist(err) {
						b.Fatal(err)
					}
					b.StartTimer()
				}
				run()
			}
			b.ReportMetric(float64(bytes), "corpus-bytes")
		})
	}
}

func BenchmarkPromptRecall(b *testing.B) {
	benchRecallColdWarm(b, func() {
		if PromptRecall(context.Background(), "", benchRecallPrompt, io.Discard) == "" {
			b.Fatal("prompt recall returned nothing")
		}
	})
}

func BenchmarkAgentRecall(b *testing.B) {
	var tb strings.Builder
	tb.WriteString(benchRecallPrompt + ". ")
	for i := 0; tb.Len() < 2048; i++ {
		fmt.Fprintf(&tb, "subtask%d must keep the build green. ", i)
	}
	task := tb.String()
	benchRecallColdWarm(b, func() {
		if blk, _ := AgentRecall(context.Background(), "", task); blk == "" {
			b.Fatal("agent recall returned nothing")
		}
	})
}

// redirectStd runs f with os.Stdout and os.Stderr redirected and returns what each wrote.
func redirectStd(t *testing.T, f func()) (stdout, stderr string) {
	t.Helper()
	or, ow, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer or.Close()
	defer ow.Close()
	er, ew, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer er.Close()
	defer ew.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = ow, ew
	func() {
		defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
		f()
	}()
	ow.Close()
	ew.Close()
	ob, _ := io.ReadAll(or)
	eb, _ := io.ReadAll(er)
	return string(ob), string(eb)
}

func TestRecallTimingStages(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n## 2026-10-20 — Zebrafish pipeline timing choice <!-- id:bbbb0001 -->\n\nzebrafish pipeline timing notes rationale\n")
	prompt := "zebrafish pipeline timing notes"
	paths := map[string]func() string{
		"prompt": func() string { return PromptRecall(context.Background(), "", prompt, io.Discard) },
		"agent": func() string {
			b, _ := AgentRecall(context.Background(), "", prompt)
			return b
		},
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_RECALL_TIMING", "")
			want := run()
			t.Setenv("CLAUDE_RECALL_TIMING", "1")
			var got string
			stdout, stderr := redirectStd(t, func() { got = run() }) // no manual flush: the path must flush itself
			if got == "" || got != want {
				t.Fatalf("timed result %q != untimed %q", got, want)
			}
			if strings.Contains(stdout, "recall-timing") {
				t.Fatalf("timing leaked to stdout: %q", stdout)
			}
			if n := strings.Count(stderr, "recall-timing"); n != 1 {
				t.Fatalf("recall-timing lines = %d: %q", n, stderr)
			}
			if !strings.Contains(stderr, " rank=") {
				t.Errorf("no rank stage: %q", stderr)
			}
		})
	}
}

func TestRecallTimingOffIsSilent(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n## 2026-10-20 — Zebrafish pipeline timing choice <!-- id:bbbb0001 -->\n\nzebrafish pipeline timing notes rationale\n")
	t.Setenv("CLAUDE_RECALL_TIMING", "")
	stdout, stderr := redirectStd(t, func() {
		PromptRecall(context.Background(), "", "zebrafish pipeline timing notes", io.Discard)
		AgentRecall(context.Background(), "", "zebrafish pipeline timing notes")
		Search(SearchOptions{Query: "zebrafish pipeline", K: 5})
		FlushRecallTiming()
	})
	if stdout != "" || stderr != "" {
		t.Fatalf("stdout=%q stderr=%q, want both empty", stdout, stderr)
	}
	if len(timingOrder) != 0 || len(timingSpans) != 0 {
		t.Fatalf("a timer ran (clock read): %v %v", timingOrder, timingSpans)
	}
	if n := testing.AllocsPerRun(100, func() { RecallStage("search")() }); n != 0 {
		t.Fatalf("disabled RecallStage allocs = %v, want 0", n)
	}
	if n := testing.AllocsPerRun(100, FlushRecallTiming); n != 0 {
		t.Fatalf("disabled FlushRecallTiming allocs = %v, want 0", n)
	}
}

// Strong unseen lexical hits skip embedQuery; weak or seen hits still invoke embedQuery.
func TestRecallLexicalShortCircuit(t *testing.T) {
	recallEnv(t)
	writeBank(t, "decisionLog.md", "# D\n\n"+
		"## 2026-10-20 — Zebra quota limiter primary <!-- id:aaaa0001 -->\n\nzebra quota limiter fallback primary\n\n"+
		"## 2026-10-19 — Zebra quota limiter secondary <!-- id:aaaa0002 -->\n\nzebra quota limiter fallback secondary\n\n"+
		"## 2026-10-18 — Quokka burrow gamma choice <!-- id:aaaa0003 -->\n\nquokka burrow gamma gamma\n")
	cwd := t.TempDir()
	var calls int
	c := fakeEmbedServer(t, &calls)
	if _, _, err := embedChanged(context.Background(), cwd, c); err != nil {
		t.Fatal(err)
	}
	prev := openEmbedClient
	openEmbedClient = func(context.Context, string, string) (*EmbedClient, error) { return c, nil }
	t.Cleanup(func() { openEmbedClient = prev })
	calls = 0

	// (a) strong unseen lexical hits skip embedQuery (0 calls).
	got := PromptRecall(context.Background(), "s-lex", "zebra quota limiter fallback", io.Discard)
	if !strings.Contains(got, "aaaa0001") || !strings.Contains(got, "aaaa0002") || calls != 0 {
		t.Fatalf("strong unseen hits: calls=%d, got:\n%s", calls, got)
	}
	// (c) already-seen lexical hits still invoke embedQuery.
	_ = PromptRecall(context.Background(), "s-lex", "zebra quota limiter fallback", io.Discard)
	if calls != 1 {
		t.Fatalf("seen lexical hits must fall through to embedQuery: calls=%d, want 1", calls)
	}
	// (b) weak/no lexical hits still invoke embedQuery.
	calls = 0
	semGot := PromptRecall(context.Background(), "s-weak", "hello world foo bar gamma", io.Discard)
	if calls != 1 || !strings.Contains(semGot, "aaaa0003") {
		t.Fatalf("weak lexical hits must invoke embedQuery: calls=%d, got:\n%s", calls, semGot)
	}
}

// readQueryVec normalizes case/whitespace and updates mtime for LRU eviction.
func TestQueryVecNormalizedKeyAndLRU(t *testing.T) {
	recallEnv(t)
	writeQueryVec("m1", "  Zebra   Quota\nLimiter\tFallback  ", []float32{0.5, -0.5})
	path := queryVecFile("m1", "zebra quota limiter fallback")
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	vec, ok := readQueryVec("m1", "zebra quota   limiter fallback")
	if !ok || len(vec) != 2 || vec[0] != 0.5 || vec[1] != -0.5 {
		t.Fatalf("normalized readQueryVec = %v, %v", vec, ok)
	}
	st, err := os.Stat(path)
	if err != nil || !st.ModTime().After(old.Add(time.Hour)) {
		t.Fatalf("readQueryVec did not refresh mtime: mod=%v old=%v err=%v", st.ModTime(), old, err)
	}
}

// The cache key is versioned: a pre-canonical raw-key file never aliases a v2 entry.
func TestQueryVecKeyVersionedAndCanonical(t *testing.T) {
	recallEnv(t)
	q := "  Zebra   Quota\tLimiter "
	if got, want := queryVecFile("m1", q), queryVecFile("m1", "zebra quota limiter"); got != want {
		t.Fatalf("equivalent queries keyed apart: %s vs %s", got, want)
	}
	old := sha256.Sum256([]byte("m1\x00zebra quota limiter"))
	if strings.Contains(queryVecFile("m1", q), hex.EncodeToString(old[:])) {
		t.Fatal("v2 key aliases the old unversioned key")
	}
}

// benchEmbedLatency is the fake endpoint's fixed answer time, near the live hook p50 on an embedding call.
const benchEmbedLatency = 300 * time.Millisecond

const (
	benchEmbedModel = "bench-embed"
	benchEmbedDim   = 64
)

// benchSlowEmbedder answers every text with one unit vector after latency, honoring ctx; no network.
func benchSlowEmbedder(latency time.Duration) *EmbedClient {
	return &EmbedClient{model: benchEmbedModel, embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		select {
		case <-time.After(latency):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = make([]float32, benchEmbedDim)
			out[i][0] = 1
		}
		return out, nil
	}}
}

// benchSemanticCorpus embeds every corpus entry and wires the fake endpoint in at benchEmbedLatency.
func benchSemanticCorpus(b *testing.B) {
	b.Helper()
	benchRecallCorpus(b)
	b.Setenv("CLAUDE_RECALL_SEMANTIC", "")
	b.Setenv("CLAUDE_PROFILE", "fake")
	if _, _, err := embedChanged(context.Background(), b.TempDir(), benchSlowEmbedder(0)); err != nil {
		b.Fatal(err)
	}
	prev := openEmbedClient
	b.Cleanup(func() { openEmbedClient = prev })
	openEmbedClient = func(context.Context, string, string) (*EmbedClient, error) {
		return benchSlowEmbedder(benchEmbedLatency), nil
	}
}

// BenchmarkPromptRecallSemantic forces lexical-insufficient prompts through the semantic leg and the log writes.
func BenchmarkPromptRecallSemantic(b *testing.B) {
	prompt := benchRecallPrompt + " zzunmatchedterm"
	run := func(b *testing.B, miss bool) {
		benchSemanticCorpus(b)
		queryVec := queryVecFile(benchEmbedModel, prompt)
		call := func(i int) {
			if PromptRecall(context.Background(), fmt.Sprintf("bench-sem-%d", i), prompt, io.Discard) == "" {
				b.Fatal("prompt recall returned nothing")
			}
		}
		call(-1) // warms the query-vector cache and the recall index
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			if miss {
				b.StopTimer()
				if err := os.Remove(queryVec); err != nil && !os.IsNotExist(err) {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			call(i)
			i++
		}
	}
	b.Run("miss", func(b *testing.B) { run(b, true) })
	b.Run("hit", func(b *testing.B) { run(b, false) })
}

// BenchmarkRecallWrites times logHits plus markSeen on the hits a prompt injects, one fresh session per iteration.
func BenchmarkRecallWrites(b *testing.B) {
	benchRecallCorpus(b)
	picks, _ := recallPicks(context.Background(), "", benchRecallPrompt, false, false)
	_, hits := recallContextFor(picks, true, false)
	if len(hits) == 0 {
		b.Fatal("recall injected no hits")
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		sid := fmt.Sprintf("bench-write-%d", i)
		logHits(hits, accessRecall, time.Now(), sid)
		markSeen(sid, hits, true)
		i++
	}
}
