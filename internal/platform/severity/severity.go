// Package severity is the one bug-severity vocabulary for reviews, lint, workflows and briefs.
package severity

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Level is a bug severity; a higher value is more severe and the zero value is unknown.
type Level int

const (
	Unknown Level = iota
	Low
	Medium
	High
	Critical
)

var names = [...]string{Unknown: "UNKNOWN", Low: "LOW", Medium: "MEDIUM", High: "HIGH", Critical: "CRITICAL"}

// Summary is the standard priority-order meaning of CRITICAL..LOW (rules/standards/quality.md → Completion).
const Summary = "CRITICAL data loss, security hole, crash or corruption on a normal path; " +
	"HIGH wrong behaviour on a normal path, broken error handling, API misuse; " +
	"MEDIUM wrong only on an edge case, a missing guard test for risky logic, a quality-cap breach; " +
	"LOW style, naming, comments, nits"

// aliases maps every accepted lower-case spelling to its level; output is always the upper-case name.
var aliases = map[string]Level{
	"low": Low, "nit": Low, "info": Low,
	"medium": Medium, "p2": Medium, "warn": Medium, "warning": Medium,
	"high": High, "p1": High, "important": High,
	"critical": Critical, "p0": Critical,
}

// Levels lists the known levels from most to least severe, for schema enums and ordering.
func Levels() []Level { return []Level{Critical, High, Medium, Low} }

// Names lists the upper-case level names from most to least severe.
func Names() []string {
	out := make([]string, 0, 4)
	for _, l := range Levels() {
		out = append(out, l.String())
	}
	return out
}

func (l Level) String() string {
	if l < Unknown || l > Critical {
		return names[Unknown]
	}
	return names[l]
}

// Parse reads a level or alias, case-insensitively; pre_existing and other tags are not levels.
func Parse(s string) (Level, bool) {
	l, ok := aliases[strings.ToLower(strings.TrimSpace(s))]
	return l, ok
}

// Bar is the least severe level a fixer must still fix.
type Bar Level

// DefaultBar is the land bar: MEDIUM+ fixed or contested, LOW optional (owner, 2026-11-29).
const DefaultBar = Bar(Medium)

// ParseBar reads CRITICAL, HIGH+, MEDIUM+ or all; empty means DefaultBar.
func ParseBar(s string) (Bar, error) {
	t := strings.TrimSpace(s)
	switch strings.ToLower(t) {
	case "":
		return DefaultBar, nil
	case "all", "low+":
		return Bar(Low), nil
	case "critical", "critical+":
		return Bar(Critical), nil
	}
	base, _ := strings.CutSuffix(t, "+") // HIGH and HIGH+ both mean HIGH and worse
	if l, known := Parse(base); known {
		return Bar(l), nil
	}
	return DefaultBar, fmt.Errorf("unknown fix bar %q (want CRITICAL, HIGH+, MEDIUM+ or all)", s)
}

func (b Bar) String() string {
	switch Level(b) {
	case Critical:
		return "CRITICAL"
	case Low:
		return "all"
	case Unknown:
		return DefaultBar.String()
	}
	return Level(b).String() + "+"
}

// Serious reports whether a finding at level l must be fixed under bar b (zero b = DefaultBar); unknown never is.
func (b Bar) Serious(l Level) bool {
	if b == 0 {
		b = DefaultBar
	}
	return l != Unknown && l >= Level(b)
}

// MarshalText writes the bar as its ParseBar spelling.
func (b Bar) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// UnmarshalJSON reads a ParseBar spelling.
func (b *Bar) UnmarshalJSON(data []byte) error {
	var t string
	if json.Unmarshal(data, &t) != nil { // a non-string reads as the default bar, like a bad spelling
		*b = 0
		return nil
	}
	v, err := ParseBar(t)
	if err != nil { // a bad spelling reads as the default bar so one entry never blocks loading the ledger
		v = 0
	}
	*b = v
	return nil
}

// Owes reports whether counts hold any open finding the bar requires fixed.
func (b Bar) Owes(counts map[Level]int) bool {
	for l, n := range counts {
		if n > 0 && b.Serious(l) {
			return true
		}
	}
	return false
}

// Of is the level a name or alias spells; Unknown when it is not one.
func Of(s string) Level {
	l, _ := Parse(s)
	return l
}

// Counts keys per-name finding counts by level, folding aliases onto one level.
func Counts(byName map[string]int) map[Level]int {
	out := make(map[Level]int, len(byName))
	for name, n := range byName {
		out[Of(name)] += n
	}
	return out
}
