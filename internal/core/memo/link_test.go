package memo_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
)

func TestLinkRefFormattingAndGraphNodeID(t *testing.T) {
	pkgRef := memo.LinkRef{Kind: memo.LinkPkg, Target: "internal/core/memo"}
	if got := pkgRef.GraphNodeID(); got != "pkg:internal/core/memo" {
		t.Fatalf("pkg GraphNodeID = %q", got)
	}
	if got := pkgRef.String(); got != "pkg:internal/core/memo" {
		t.Fatalf("pkg String = %q", got)
	}

	prefixed := memo.LinkRef{Kind: memo.LinkFile, Target: "file:a/b.go"}
	if prefixed.GraphNodeID() != "file:a/b.go" || prefixed.String() != "file:a/b.go" {
		t.Fatalf("already-prefixed LinkRef double-prefixed: id=%q str=%q", prefixed.GraphNodeID(), prefixed.String())
	}

	explicit := memo.LinkRef{Kind: memo.LinkNote, Target: "ignored", NodeID: graph.NodeID("sym:x.Y")}
	if explicit.GraphNodeID() != "sym:x.Y" {
		t.Fatalf("explicit NodeID should win, got %q", explicit.GraphNodeID())
	}

	noteRef := memo.LinkRef{Kind: memo.LinkNote, Target: "notes/a.md"}
	if noteRef.GraphNodeID() != "" || noteRef.String() != "note:notes/a.md" {
		t.Fatalf("non-code LinkRef = (id=%q str=%q)", noteRef.GraphNodeID(), noteRef.String())
	}
}
