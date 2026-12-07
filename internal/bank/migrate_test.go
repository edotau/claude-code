package bank

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func seedLegacyIndexBank(t *testing.T) *Store {
	t.Helper()
	s := newBank(t)
	putNote(t, s, "feedback/feedback-decide-fanout.md", "---\nname: feedback-decide-fanout\n"+
		"description: Decide without asking\nmetadata:\n  type: feedback\n---\n\nSee [[legacy-severity-rule]].\n")
	putNote(t, s, "feedback/feedback-review-loop.md", "---\nname: feedback-review-loop\n"+
		"description: Fix review findings at once\nmetadata:\n  type: feedback\n---\n\nLoop details.\n")
	putNote(t, s, "notes/cli-layout.md", "---\nname: cli-layout\n"+
		"description: Flat CLI layout\nmetadata:\n  type: reference\n---\n\nDetails about CLI.\n")
	legacyIndex := strings.Join([]string{
		"## Pointer entries",
		"    - [legacy-severity-rule](feedback/feedback-review-loop.md#legacy-severity-rule) — auto-fix HIGH findings",
		"<!-- end of entry -->",
		"    - [feedback-decide-fanout](../../../memory/feedback/feedback-decide-fanout.md) — follows [severity](feedback/feedback-review-loop.md#legacy-severity-rule) and touches internal/cli/root.go",
		"<!-- end of entry -->",
		"## claude-code",
		"- [cli-layout](notes/cli-layout.md) — pairs with feedback-review-loop",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(s.Dir(), "index.md"), []byte(legacyIndex), 0o600); err != nil {
		t.Fatal(err)
	}
	reindexBank(t, s, 3, 3, 0, 0) // index.md itself is skipped, not indexed as a doc
	return s
}

func TestMigrateIndicesIsIdempotentAndPreservedAcrossReindex(t *testing.T) {
	s := seedLegacyIndexBank(t)
	first, err := s.MigrateIndices(t.Context(), MigrateOptions{WriteIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.FilesRead != 1 || first.EntriesParsed != 3 || first.AliasesFound == 0 || first.EdgesAdded < 3 || first.ScopesAdded < 2 {
		t.Fatalf("first MigrateIndices = %+v, want parsed=3, aliases>0, edges>=3, scopes>=2", first)
	}
	second, err := s.MigrateIndices(t.Context(), MigrateOptions{WriteIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.EdgesAdded != 0 || second.ScopesAdded != 0 || second.IndexRewritten {
		t.Fatalf("second MigrateIndices = %+v, want 0 added and no rewrite", second)
	}
	putNote(t, s, "notes/cli-layout.md", "---\nname: cli-layout\n"+
		"description: Flat CLI layout updated\nmetadata:\n  type: reference\n---\n\nUpdated body.\n")
	if _, err := s.Reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	idx, err := s.Index(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var links []string
	for _, sec := range idx.Sections {
		for _, row := range sec.Rows {
			if row.Path == "notes/cli-layout.md" {
				links = row.Links
			}
		}
	}
	if !slices.Contains(links, "feedback-review-loop") {
		t.Fatalf("cli-layout links after reindex = %v, want feedback-review-loop preserved", links)
	}
}

func TestMigrateIndicesFeedsGraphRecall(t *testing.T) {
	s := seedLegacyIndexBank(t)
	if _, err := s.MigrateIndices(t.Context(), MigrateOptions{WriteIndex: true}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Recall(t.Context(), memo.RecallRequest{Query: "Flat CLI layout", Repo: "claude-code", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rec.Hits {
		if h.Path == "feedback/feedback-review-loop.md" {
			return
		}
	}
	t.Fatalf("Recall did not pull migrated neighbor feedback-review-loop: %+v", rec.Hits)
}
