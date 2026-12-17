package ctxstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func referenceStore(t testing.TB, db, root string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Options{DBPath: db, Workdir: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func searchReference(t testing.TB, s *Store, req memo.CtxSearchRequest, delta bool) memo.CtxSearchResult {
	t.Helper()
	search := s.Search
	if delta {
		search = s.SearchDelta
	}
	res, err := search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestReferencePersistenceAndIsolation(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "context.db")
	s := referenceStore(t, db, root)
	req := memo.CtxIndexRequest{Path: "exec:test", Kind: "execution", Label: "output", SessionID: "one",
		Content: strings.Repeat("needle context line\n", 80)}
	first, err := s.IndexReference(t.Context(), req)
	if err != nil || !first.Reindexed {
		t.Fatalf("first index: %+v %v", first, err)
	}
	_ = s.Close()
	s = referenceStore(t, db, root)
	second, err := s.IndexReference(t.Context(), req)
	if err != nil || second.Reindexed || second.Path != first.Path {
		t.Fatalf("reopened reference: %+v %v", second, err)
	}
	res := searchReference(t, s, memo.CtxSearchRequest{Paths: []string{first.Path}, Queries: []string{"needle"}}, false)
	if len(res.Hits) != 1 || res.Hits[0].Snippet != req.Content {
		t.Fatalf("full retrieval: %+v", res)
	}
	for _, field := range []string{"content", "label", "session", "root"} {
		changed := req
		switch field {
		case "content":
			changed.Content += "changed"
		case "label":
			changed.Label = "another label"
		case "session":
			changed.SessionID = "two"
		case "root":
			changed.Worktree = t.TempDir()
		}
		got, err := s.IndexReference(t.Context(), changed)
		if err != nil || got.Path == first.Path {
			t.Fatalf("%s isolation: %+v %v", field, got, err)
		}
	}
	plain, err := s.Index(t.Context(), req)
	if err != nil || plain.Path != req.Path {
		t.Fatalf("Index changed path: %+v %v", plain, err)
	}
}

func TestDeltaPersistenceAndFullRecovery(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "context.db")
	s := referenceStore(t, db, root)
	content := strings.Repeat("needle context text\n", 40)
	if _, err := s.Index(t.Context(), memo.CtxIndexRequest{Path: "exec:delta", Content: content}); err != nil {
		t.Fatal(err)
	}
	req := memo.CtxSearchRequest{Queries: []string{"needle"}, Paths: []string{"exec:delta"}, SessionID: "one"}
	first := searchReference(t, s, req, true)
	_ = s.Close()
	s = referenceStore(t, db, root)
	second := searchReference(t, s, req, true)
	full := searchReference(t, s, req, false)
	if len(first.Hits) != 1 || len(second.Hits) != 1 || !strings.HasPrefix(second.Hits[0].Snippet, "[unchanged ") {
		t.Fatalf("delta: first=%+v second=%+v", first, second)
	}
	if full.Hits[0].Snippet != first.Hits[0].Snippet {
		t.Fatal("full retrieval changed after delta")
	}
	for _, field := range []string{"session", "agent", "root", "scope", "snippet"} {
		changed := req
		switch field {
		case "session":
			changed.SessionID = "two"
		case "agent":
			changed.Agent = "another"
		case "root":
			changed.Worktree = t.TempDir()
		case "scope":
			changed.Scope = memo.CtxScopeAll
		case "snippet":
			changed.MaxSnippetBytes = 200
		}
		got := searchReference(t, s, changed, true)
		if len(got.Hits) != 1 || strings.HasPrefix(got.Hits[0].Snippet, "[unchanged ") {
			t.Fatalf("%s used another baseline: %+v", field, got)
		}
	}
}

func TestDirectoryContentInvalidation(t *testing.T) {
	root := t.TempDir()
	s := referenceStore(t, filepath.Join(t.TempDir(), "context.db"), root)
	path := filepath.Join(root, "data.txt")
	writeContextFile(t, path, "needle before\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	req := memo.CtxSearchRequest{Queries: []string{"needle"}, Paths: []string{"."}, SessionID: "one"}
	if res := searchReference(t, s, req, true); res.IndexedFiles != 1 {
		t.Fatalf("first scan: %+v", res)
	}
	writeContextFile(t, path, "needle after!\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	res := searchReference(t, s, req, true)
	if res.IndexedFiles != 1 || len(res.Hits) != 1 || !strings.Contains(res.Hits[0].Snippet, "after!") {
		t.Fatalf("same stamp edit missed: %+v", res)
	}
	writeContextFile(t, filepath.Join(root, "added.txt"), "needle added\n")
	if res := searchReference(t, s, req, true); len(res.Hits) != 2 {
		t.Fatalf("addition missed: %+v", res)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if res := searchReference(t, s, req, false); len(res.Hits) != 1 || res.Hits[0].Path != "added.txt" {
		t.Fatalf("deleted file retained: %+v", res)
	}
	if res := searchReference(t, s, req, false); res.IndexedFiles != 0 {
		t.Fatalf("unchanged scan reindexed: %+v", res)
	}
}

func TestDirectContentInvalidation(t *testing.T) {
	root := t.TempDir()
	s := referenceStore(t, filepath.Join(t.TempDir(), "context.db"), root)
	path := filepath.Join(root, "data.txt")
	writeContextFile(t, path, "needle before\n")
	info, _ := os.Stat(path)
	req := memo.CtxSearchRequest{Queries: []string{"needle"}, Paths: []string{"data.txt"}}
	searchReference(t, s, req, false)
	writeContextFile(t, path, "needle after!\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if res := searchReference(t, s, req, false); len(res.Hits) != 1 || !strings.Contains(res.Hits[0].Snippet, "after!") {
		t.Fatalf("same stamp edit missed: %+v", res)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if res := searchReference(t, s, req, false); len(res.Hits) != 0 {
		t.Fatalf("deleted file retained: %+v", res)
	}
}

func TestDeltaBoundAndConcurrency(t *testing.T) {
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "context.db")
	stores := []*Store{referenceStore(t, db, root), referenceStore(t, db, root)}
	_, err := stores[0].Index(t.Context(), memo.CtxIndexRequest{Path: "exec:delta", Content: strings.Repeat("needle\n", 60)})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker, s := range stores {
		wg.Go(func() {
			for i := range deltaPageCap {
				_, err := s.SearchDelta(t.Context(), memo.CtxSearchRequest{Queries: []string{"needle"},
					SessionID: fmt.Sprintf("%d-%d", worker, i)})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	var count, size int
	if err := stores[0].db.QueryRow(`SELECT COUNT(*), SUM(length(body)) FROM delta_pages`).Scan(&count, &size); err != nil {
		t.Fatal(err)
	}
	if count != deltaPageCap || size > deltaPageCap*maxSearchLimit*68 {
		t.Fatalf("delta cache unbounded: count=%d bytes=%d", count, size)
	}
}

func writeContextFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCompactPreviewBudget(t *testing.T) {
	for _, content := range []string{strings.Repeat("界", 1000), strings.Repeat("line\n", 1000)} {
		for _, cap := range []int{1, 16, 128, 512, 2048} {
			preview, truncated := CompactPreview(content, cap, "exec:reference")
			if !truncated || len(preview) > cap {
				t.Fatalf("cap=%d got=%d truncated=%v", cap, len(preview), truncated)
			}
		}
	}
}

func TestDeltaMigrationAndPurge(t *testing.T) {
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "context.db")
	s := referenceStore(t, db, root)
	_, err := s.Index(t.Context(), memo.CtxIndexRequest{Path: "exec:test", SessionID: "one", Content: strings.Repeat("needle\n", 80)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE delta_pages; UPDATE meta SET value = '1' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = referenceStore(t, db, root)
	req := memo.CtxSearchRequest{Paths: []string{"exec:test"}, Queries: []string{"needle"}, SessionID: "one"}
	searchReference(t, s, req, true)
	res := searchReference(t, s, req, true)
	if len(res.Hits) != 1 || !strings.HasPrefix(res.Hits[0].Snippet, "[unchanged ") {
		t.Fatalf("upgrade lost data: %+v", res)
	}
	stats, err := s.Stats(t.Context(), "one", root)
	if err != nil || stats.Calls != 2 || stats.KeptOutBytes == 0 {
		t.Fatalf("delta statistics: %+v %v", stats, err)
	}
	if _, err := s.Purge(t.Context(), memo.CtxScopeSession, "one", root); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM delta_pages`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("purge retained baseline: %d %v", count, err)
	}
}

func TestBinaryConversionInvalidatesContext(t *testing.T) {
	for _, target := range []string{"data.txt", "."} {
		t.Run(target, func(t *testing.T) {
			root := t.TempDir()
			s := referenceStore(t, filepath.Join(t.TempDir(), "context.db"), root)
			path := filepath.Join(root, "data.txt")
			writeContextFile(t, path, "needle before\n")
			req := memo.CtxSearchRequest{Queries: []string{"needle"}, Paths: []string{target}}
			searchReference(t, s, req, false)
			writeContextFile(t, path, "needle\x00after\n")
			if res := searchReference(t, s, req, false); len(res.Hits) != 0 {
				t.Fatalf("binary conversion returned old text: %+v", res)
			}
		})
	}
}
