package instruction

import "time"

type SourcePath string
type SectionID string
type Tier string
type SelectFor string

const (
	TierCore     Tier      = "core"
	TierPath     Tier      = "path"
	TierPathOnly Tier      = "path-only"
	TierRecall   Tier      = "recall"
	ForPrompt    SelectFor = "prompt"
	ForBrief     SelectFor = "brief"
	ForPath      SelectFor = "path"
	ForCommand   SelectFor = "command"
	ForSearch    SelectFor = "search"
)

type Budget struct {
	Bytes int `json:"bytes"`
}

type Section struct {
	ID       SectionID  `json:"id"`
	Source   SourcePath `json:"source"`
	Heading  string     `json:"heading"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	Paths    []string   `json:"paths,omitempty"`
	Scope    string     `json:"scope,omitempty"`
	Tier     Tier       `json:"tier"`
	Priority int        `json:"priority"`
}

// Request is one recall call; Floor drops word-match-only hits below it (0 keeps all), RulesOnly drops those outside rules/.
type Request struct {
	For       SelectFor
	Text      string
	Paths     []string
	Command   string
	Workdir   string
	Budget    *Budget
	Exclude   []SectionID
	Floor     float64
	RulesOnly bool
}

type Hit struct {
	Section Section `json:"section"`
	Score   float64 `json:"score"`
	Reason  string  `json:"reason"`
	Rank    int     `json:"rank"`
	Cut     bool    `json:"cut,omitempty"`
	long    bool
}

// Result is the selected hits and block; Capped lists sections a path match left out under the per-file cap.
type Result struct {
	Hits      []Hit       `json:"hits"`
	Block     string      `json:"block"`
	UsedBytes int         `json:"used_bytes"`
	Budget    Budget      `json:"budget"`
	Capped    []SectionID `json:"capped,omitempty"`
}

type BuildStats struct {
	Files     int
	Sections  int
	Read      int
	Unchanged int
	Removed   int
	Elapsed   time.Duration
}

type Manifest struct {
	Schema    int                     `json:"schema"`
	Enabled   bool                    `json:"enabled"`
	Budgets   map[SelectFor]Budget    `json:"budgets"`
	Sources   []SourceSpec            `json:"sources,omitempty"`
	Overrides map[SourcePath]Override `json:"overrides,omitempty"`
	Triggers  []Trigger               `json:"triggers,omitempty"`
}

type SourceSpec struct {
	Glob     string   `json:"glob"`
	Tier     Tier     `json:"tier,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Priority *int     `json:"priority,omitempty"`
	Exclude  []string `json:"exclude,omitempty"`
}

type Override struct {
	Tier     Tier     `json:"tier,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Priority *int     `json:"priority,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	Skip     bool     `json:"skip,omitempty"`
}

type Trigger struct {
	Commands []string    `json:"commands"`
	Sections []SectionID `json:"sections"`
}
