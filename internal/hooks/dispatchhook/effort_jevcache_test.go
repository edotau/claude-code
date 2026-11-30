package dispatchhook

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunJevFillStoresTierAndAgentAndClearsMarker(t *testing.T) {
	effortHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"answers":{"tier":{"choice":"deep","probabilities":{"deep":1}},` +
			`"agent":{"choice":"codex","probabilities":{"codex":1}}}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HARNESS_"+"JEV_URL", srv.URL)
	const brief = "implement jevcache direct fill coverage"
	fill := jevKey(jevKindFill, brief)
	if !claimJevFill(fill, brief) {
		t.Fatal("first claim failed")
	}
	runJevFill(fill)
	if e, ok := readJevEntry(jevKey(jevKindTier, brief), time.Now()); !ok || e.Alias != "opus" || e.Signal != "jev:deep" {
		t.Fatalf("tier entry = %+v, %v", e, ok)
	}
	if e, ok := readJevEntry(jevKey(jevKindAgent, brief), time.Now()); !ok || e.Pick != "codex" {
		t.Fatalf("agent entry = %+v, %v", e, ok)
	}
	if _, err := os.Stat(jevBriefPath(fill)); !os.IsNotExist(err) {
		t.Fatalf("marker not removed: %v", err)
	}
}

func TestClaimJevFillStaleTakeoverHasOneWinner(t *testing.T) {
	effortHome(t)
	const key = "stalekey"
	if !claimJevFill(key, "old") {
		t.Fatal("first claim failed")
	}
	if claimJevFill(key, "fresh rival") {
		t.Fatal("a live marker was replaced")
	}
	old := time.Now().Add(-2 * jevFillStale)
	if err := os.Chtimes(jevBriefPath(key), old, old); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if claimJevFill(key, "new") {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d claimants took over one stale marker", wins.Load())
	}
	if b, _ := os.ReadFile(jevBriefPath(key)); string(b) != "new" {
		t.Fatalf("marker content = %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(jevCacheDir(), key+".claim*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
