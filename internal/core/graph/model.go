package graph

import (
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

// Node is one module, package, file or symbol; the kind decides which fields are set.
type Node struct {
	ID         NodeID     `json:"id"`
	Kind       NodeKind   `json:"kind"`
	Name       string     `json:"name"`
	Lang       Lang       `json:"lang,omitempty"`
	Origin     Origin     `json:"origin,omitempty"`
	ImportPath string     `json:"import_path,omitempty"`
	Layer      LayerName  `json:"layer,omitempty"`
	Typed      bool       `json:"typed,omitempty"`
	Pkg        NodeID     `json:"pkg,omitempty"`
	File       string     `json:"file,omitempty"`
	Path       string     `json:"path,omitempty"`
	Lines      int        `json:"lines,omitempty"`
	Generated  bool       `json:"generated,omitempty"`
	FQN        string     `json:"fqn,omitempty"`
	SymKind    SymbolKind `json:"sym_kind,omitempty"`
	Recv       string     `json:"recv,omitempty"`
	Exported   bool       `json:"exported,omitempty"`
	Line       int        `json:"line,omitempty"`
	EndLine    int        `json:"end_line,omitempty"`
	Sig        string     `json:"sig,omitempty"`
	IsTest     bool       `json:"is_test,omitempty"`
	Weight     int        `json:"weight,omitempty"`
}

// Edge is a directed relation between two nodes.
type Edge struct {
	From   NodeID   `json:"from"`
	To     NodeID   `json:"to"`
	Kind   EdgeKind `json:"kind"`
	Tier   Tier     `json:"tier"`
	File   string   `json:"file,omitempty"`
	Line   int      `json:"line,omitempty"`
	Count  int      `json:"count"`
	Via    string   `json:"via,omitempty"`
	IsTest bool     `json:"is_test,omitempty"`
}

// PkgEdge is the package-to-package roll-up of imports.
type PkgEdge struct {
	From   NodeID `json:"from"`
	To     NodeID `json:"to"`
	Files  int    `json:"files"`
	Sites  int    `json:"sites"`
	IsTest bool   `json:"is_test,omitempty"`
}

// Snapshot says what an answer covers; every result carries one.
type Snapshot struct {
	Root          string       `json:"root"`
	Module        string       `json:"module"`
	Head          string       `json:"head,omitempty"`
	Dirty         bool         `json:"dirty,omitempty"`
	SyncedAt      time.Time    `json:"synced_at"`
	Files         int          `json:"files"`
	Packages      int          `json:"packages"`
	Symbols       int          `json:"symbols"`
	Edges         int          `json:"edges"`
	TypedPackages int          `json:"typed_packages"`
	FallbackFiles int          `json:"fallback_files"`
	StalePackages int          `json:"stale_packages"`
	Context       string       `json:"context,omitempty"`
	DroppedCalls  int          `json:"dropped_calls"`
	Truncated     bool         `json:"truncated,omitempty"`
	RulesHash     string       `json:"rules_hash,omitempty"`
	Langs         map[Lang]int `json:"langs,omitempty"`
}

// Group is one bucket of a view.
type Group struct {
	Name     string `json:"name"`
	Rank     int    `json:"rank"`
	Packages int    `json:"packages"`
	Files    int    `json:"files"`
	Lines    int    `json:"lines"`
	// TestLines is the part of Lines that sits in _test.go files.
	TestLines int  `json:"test_lines,omitempty"`
	Built     bool `json:"built"`
}

// GroupEdge is a roll-up edge between two groups; Violation is empty when allowed.
type GroupEdge struct {
	From      string        `json:"from"`
	To        string        `json:"to"`
	Packages  int           `json:"packages"`
	Sites     int           `json:"sites"`
	Violation ViolationKind `json:"violation,omitempty"`
}

// View is the grouped roll-up of the package graph.
type View struct {
	Level  ViewLevel   `json:"level"`
	Groups []Group     `json:"groups"`
	Edges  []GroupEdge `json:"edges"`
}

// Counts sizes a split's scope.
type Counts struct {
	Files       int `json:"files"`
	Directories int `json:"directories"`
	Packages    int `json:"packages"`
}

// Part is one unit of work in a split; a package is never divided between parts.
type Part struct {
	ID        PartID    `json:"id"`
	Wave      int       `json:"wave"`
	Layer     LayerName `json:"layer,omitempty"`
	Root      string    `json:"root"`
	Packages  []NodeID  `json:"packages"`
	Owns      []string  `json:"owns"`
	Files     int       `json:"files"`
	Lines     int       `json:"lines"`
	DependsOn []PartID  `json:"depends_on,omitempty"`
	Callers   []NodeID  `json:"callers,omitempty"`
	Tests     []string  `json:"tests,omitempty"`
}

// Split is the wave and part plan for a scope.
type Split struct {
	ID             SplitID  `json:"id"`
	By             SplitBy  `json:"by"`
	Counts         Counts   `json:"counts"`
	Parts          []Part   `json:"parts"`
	Waves          int      `json:"waves"`
	IntraWaveEdges int      `json:"intra_wave_edges"`
	Hubs           []NodeID `json:"hubs,omitempty"`
	Notes          []string `json:"notes,omitempty"`
}

// TaskOwns is one task's claimed paths or globs.
type TaskOwns struct {
	ID   string   `json:"id"`
	Owns []string `json:"owns"`
}

// Overlap is an indirect dependency between two tasks.
type Overlap struct {
	FromTask string   `json:"from_task"`
	ToTask   string   `json:"to_task"`
	Reason   EdgeKind `json:"reason"`
	Tier     Tier     `json:"tier"`
	Evidence []string `json:"evidence,omitempty"`
}

// Span is an inclusive line range in one file.
type Span struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// FileMeta describes one file inside a chunk.
type FileMeta struct {
	Path    string   `json:"path"`
	Lang    Lang     `json:"lang"`
	Hash    string   `json:"hash"`
	Imports []string `json:"imports,omitempty"`
	Symbols []NodeID `json:"symbols,omitempty"`
}

// Chunk is a reading unit of a part.
type Chunk struct {
	ID       ChunkID    `json:"id"`
	Part     PartID     `json:"part"`
	Order    int        `json:"order"`
	Lines    int        `json:"lines"`
	Oversize bool       `json:"oversize,omitempty"`
	Spans    []Span     `json:"spans"`
	Files    []FileMeta `json:"files"`
}

// QualityFinding is one static quality rule hit.
type QualityFinding struct {
	File     string          `json:"file"`
	Line     int             `json:"line"`
	EndLine  int             `json:"end_line,omitempty"`
	Rule     string          `json:"rule"`
	Severity status.Severity `json:"severity"`
	Message  string          `json:"message"`
}

// SliceCaller is one incoming call site reaching a sliced symbol, with its enclosing caller span.
type SliceCaller struct {
	Symbol   NodeID `json:"symbol"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	DeclSpan Span   `json:"decl_span"`
	Tier     Tier   `json:"tier"`
	Snippet  string `json:"snippet,omitempty"`
}

// CodeSlice is one declaration-aligned source excerpt returned by OpSlice.
type CodeSlice struct {
	Target    string        `json:"target"`
	Path      string        `json:"path"`
	Lang      Lang          `json:"lang,omitempty"`
	Symbol    NodeID        `json:"symbol,omitempty"`
	Name      string        `json:"name,omitempty"`
	SymKind   SymbolKind    `json:"sym_kind,omitempty"`
	Parent    string        `json:"parent,omitempty"`
	DeclSpan  Span          `json:"decl_span"`
	SliceSpan Span          `json:"slice_span"`
	Truncated bool          `json:"truncated,omitempty"`
	Body      string        `json:"body"`
	Callers   []SliceCaller `json:"callers,omitempty"`
}
