package graph

// DirNote is a README line for a sub-directory of a layer.
type DirNote struct {
	Dir   string `toml:"dir" json:"dir"`
	About string `toml:"about" json:"about"`
}

// Layer is one ranked layer of layers.toml; RankOverride pins the "rank" key so layers can share a rank.
type Layer struct {
	Name         LayerName    `toml:"name" json:"name"`
	Rank         int          `toml:"-" json:"rank"`
	RankOverride *int         `toml:"rank" json:"-"`
	Dirs         []string     `toml:"dirs" json:"dirs"`
	About        string       `toml:"about" json:"about"`
	Within       Within       `toml:"within" json:"within,omitempty"`
	Reach        Reach        `toml:"reach" json:"reach,omitempty"`
	External     External     `toml:"external" json:"external,omitempty"`
	Declares     []SymbolKind `toml:"declares" json:"declares,omitempty"`
	Sub          []DirNote    `toml:"sub" json:"sub,omitempty"`
}

// Waiver lets one import pattern through; a row without Reason is a decode error.
type Waiver struct {
	From   string `toml:"from" json:"from"`
	To     string `toml:"to" json:"to"`
	Reason string `toml:"reason" json:"reason"`
	Until  string `toml:"until" json:"until,omitempty"`
}

// Surface is a consumer the import graph cannot see: changed paths matching When mean its Verify files need a check.
type Surface struct {
	Name   string   `toml:"name" json:"name"`
	When   []string `toml:"when" json:"when"`
	Verify []string `toml:"verify" json:"verify"`
	Run    []string `toml:"run" json:"run,omitempty"`
	Why    string   `toml:"why" json:"why"`
}

// Rules is the decoded layers.toml.
type Rules struct {
	Schema   int       `toml:"schema" json:"schema"`
	Module   string    `toml:"module" json:"module,omitempty"`
	Tests    TestsMode `toml:"tests" json:"tests,omitempty"`
	Ignore   []string  `toml:"ignore" json:"ignore,omitempty"`
	Layers   []Layer   `toml:"layer" json:"layers"`
	Allow    []Waiver  `toml:"allow" json:"allow,omitempty"`
	Surfaces []Surface `toml:"surface" json:"surfaces,omitempty"`
	Hash     string    `toml:"-" json:"hash,omitempty"`
}

// Violation is one rule breach, rolled up per package pair.
type Violation struct {
	Kind      ViolationKind `json:"kind"`
	From      NodeID        `json:"from"`
	To        NodeID        `json:"to"`
	FromLayer LayerName     `json:"from_layer,omitempty"`
	ToLayer   LayerName     `json:"to_layer,omitempty"`
	File      string        `json:"file,omitempty"`
	Line      int           `json:"line,omitempty"`
	Sites     int           `json:"sites"`
	Waived    bool          `json:"waived,omitempty"`
	Reason    string        `json:"reason,omitempty"`
}

// TargetCount counts violating sites into one target, for the "47 into one package" answer.
type TargetCount struct {
	To    NodeID `json:"to"`
	Sites int    `json:"sites"`
}

// NoRulesError means the repository at Root has no layer rule file, so no layer check can run.
type NoRulesError struct{ Root, File string }

func (e *NoRulesError) Error() string {
	return "no rule file: add " + e.File + " at " + e.Root + " or pass rules"
}

// CheckReport is the layer check result; Clean is true only when Complete and nothing unwaived remains.
type CheckReport struct {
	Violations []Violation           `json:"violations"`
	ByKind     map[ViolationKind]int `json:"by_kind,omitempty"`
	ByTarget   []TargetCount         `json:"by_target,omitempty"`
	Waived     int                   `json:"waived"`
	Quality    []QualityFinding      `json:"quality,omitempty"`
	Complete   bool                  `json:"complete"`
	Clean      bool                  `json:"clean"`
}
