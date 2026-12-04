package graph

// NodeKind says what a node is.
type NodeKind string

// Node kinds.
const (
	NodeModule  NodeKind = "module"
	NodePackage NodeKind = "package"
	NodeFile    NodeKind = "file"
	NodeSymbol  NodeKind = "symbol"
)

// Origin says where a package lives.
type Origin string

// Package origins.
const (
	OriginLocal    Origin = "local"
	OriginStd      Origin = "std"
	OriginExternal Origin = "external"
)

// Lang names the extractor that produced a node.
type Lang string

// Languages.
const (
	LangGo         Lang = "go"
	LangTypeScript Lang = "typescript"
	LangPython     Lang = "python"
	LangShell      Lang = "shell"
	LangMarkdown   Lang = "markdown"
)

// SymbolKind classifies a symbol node.
type SymbolKind string

// Symbol kinds.
const (
	SymFunc      SymbolKind = "func"
	SymMethod    SymbolKind = "method"
	SymType      SymbolKind = "type"
	SymInterface SymbolKind = "interface"
	SymConst     SymbolKind = "const"
	SymVar       SymbolKind = "var"
	SymHeading   SymbolKind = "heading"
)

// EdgeKind classifies an edge.
type EdgeKind string

// Edge kinds.
const (
	EdgeDeclares   EdgeKind = "declares"
	EdgeImports    EdgeKind = "imports"
	EdgeCalls      EdgeKind = "calls"
	EdgeImplements EdgeKind = "implements"
	EdgeReferences EdgeKind = "references"
	EdgeCoChange   EdgeKind = "co_change"
)

// Tier is the confidence of an edge.
type Tier string

// Tiers, strongest first.
const (
	TierExact     Tier = "exact"
	TierExtracted Tier = "extracted"
	TierInferred  Tier = "inferred"
	TierAmbiguous Tier = "ambiguous"
)

// Rank orders tiers; unknown tiers rank 0, below every known one.
func (t Tier) Rank() int {
	switch t {
	case TierExact:
		return 4
	case TierExtracted:
		return 3
	case TierInferred:
		return 2
	case TierAmbiguous:
		return 1
	}
	return 0
}

// AtLeast reports t is as strong as min.
func (t Tier) AtLeast(min Tier) bool { return t.Rank() >= min.Rank() }

// Weaker returns the weaker of t and other; a path is only as strong as its weakest edge.
func (t Tier) Weaker(other Tier) Tier {
	if other.Rank() < t.Rank() {
		return other
	}
	return t
}

// Within says whether directories of one layer may import each other.
type Within string

// Within values.
const (
	WithinIsolated Within = "isolated"
	WithinFree     Within = "free"
)

// Reach says which lower ranks a layer may import.
type Reach string

// Reach values.
const (
	ReachAnyLower  Reach = "any-lower"
	ReachNextLower Reach = "next-lower"
)

// External says whether third-party imports are allowed.
type External string

// External values.
const (
	ExternalAny External = "any"
	ExternalStd External = "std"
)

// TestsMode says how test edges are checked.
type TestsMode string

// Tests modes.
const (
	TestsSame   TestsMode = "same"
	TestsExempt TestsMode = "exempt"
)

// ViolationKind classifies a rule violation.
type ViolationKind string

// Violation kinds.
const (
	ViolUpward      ViolationKind = "upward"
	ViolSideways    ViolationKind = "sideways"
	ViolSkip        ViolationKind = "skip"
	ViolExternal    ViolationKind = "external"
	ViolShape       ViolationKind = "shape"
	ViolUnassigned  ViolationKind = "unassigned"
	ViolCycle       ViolationKind = "cycle"
	ViolStaleWaiver ViolationKind = "stale_waiver"
	ViolBlankImport ViolationKind = "blank_import"
	ViolComplexity  ViolationKind = "complexity"
	ViolComment     ViolationKind = "comment"
)

// ViewLevel is the grouping of a roll-up view.
type ViewLevel string

// View levels.
const (
	ViewLayer     ViewLevel = "layer"
	ViewDir       ViewLevel = "dir"
	ViewPackage   ViewLevel = "package"
	ViewTopoLevel ViewLevel = "level"
)

// Basis says how a hit was reached.
type Basis string

// Bases.
const (
	BasisStructural Basis = "structural"
	BasisSemantic   Basis = "semantic"
	BasisHistorical Basis = "historical"
)

// SplitBy picks how waves are cut.
type SplitBy string

// Split modes.
const (
	SplitLayer SplitBy = "layer"
	SplitLevel SplitBy = "level"
	SplitDir   SplitBy = "dir"
)

// Op names the query being asked.
type Op string

// Ops.
const (
	OpStats        Op = "stats"
	OpSymbol       Op = "symbol"
	OpCallers      Op = "callers"
	OpCallees      Op = "callees"
	OpDependents   Op = "dependents"
	OpDependencies Op = "dependencies"
	OpImplementers Op = "implementers"
	OpImpact       Op = "impact"
	OpCycles       Op = "cycles"
	OpCheck        Op = "check"
	OpView         Op = "view"
	OpSplit        Op = "split"
	OpOverlaps     Op = "overlaps"
	OpChunks       Op = "chunks"
)

// SyncMode says whether a query syncs the index first.
type SyncMode string

// Sync modes.
const (
	SyncAuto SyncMode = "auto"
	SyncSkip SyncMode = "skip"
	SyncFull SyncMode = "full"
)
