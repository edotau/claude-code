package memo

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// LinkKind names the target domain of a typed memory reference.
type LinkKind string

// Typed link kinds bridging memory notes, codegraph nodes, runs and plans.
const (
	LinkPkg  LinkKind = "pkg"
	LinkFile LinkKind = "file"
	LinkSym  LinkKind = "sym"
	LinkNote LinkKind = "note"
	LinkRun  LinkKind = "run"
	LinkPlan LinkKind = "plan"
)

// IsValid reports whether k is one of the six defined link kinds.
func (k LinkKind) IsValid() bool {
	switch k {
	case LinkPkg, LinkFile, LinkSym, LinkNote, LinkRun, LinkPlan:
		return true
	}
	return false
}

// IsCode reports whether k addresses a codegraph node (pkg, file or sym).
func (k LinkKind) IsCode() bool {
	return k == LinkPkg || k == LinkFile || k == LinkSym
}

// LinkRef is a typed reference from a memory note or entry to a code symbol, note, run or plan.
type LinkRef struct {
	Kind      LinkKind     `json:"kind"`
	Target    string       `json:"target"`
	NodeID    graph.NodeID `json:"node_id,omitempty"`
	SourceDoc DocID        `json:"source_doc,omitempty"`
	Line      int          `json:"line,omitempty"`
	Resolved  bool         `json:"resolved,omitempty"`
	Stale     bool         `json:"stale,omitempty"`
	Reason    string       `json:"reason,omitempty"`
}

// GraphNodeID returns l.NodeID when set, or formats a pkg:, file: or sym: graph.NodeID.
func (l LinkRef) GraphNodeID() graph.NodeID {
	if l.NodeID != "" {
		return l.NodeID
	}
	if l.Target == "" {
		return ""
	}
	if l.Kind.IsCode() {
		prefix := string(l.Kind) + ":"
		if strings.HasPrefix(l.Target, prefix) {
			return graph.NodeID(l.Target)
		}
		return graph.NodeID(prefix + l.Target)
	}
	if id := graph.NodeID(l.Target); id.IsValid() {
		return id
	}
	return ""
}

// String formats the link reference as "<kind>:<target>".
func (l LinkRef) String() string {
	if l.Kind == "" {
		return l.Target
	}
	prefix := string(l.Kind) + ":"
	if strings.HasPrefix(l.Target, prefix) {
		return l.Target
	}
	return prefix + l.Target
}

// StaleLink reports a code or note citation whose target could not be resolved.
type StaleLink struct {
	DocID  DocID   `json:"doc_id"`
	Path   string  `json:"path"`
	Line   int     `json:"line,omitempty"`
	Ref    LinkRef `json:"ref"`
	Reason string  `json:"reason,omitempty"`
}
