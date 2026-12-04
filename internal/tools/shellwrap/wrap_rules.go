// Package shellwrap decides whether a shell command runs behind the rtk output compactor or as typed.
package shellwrap

import (
	"slices"
	"strings"
)

//go:generate go run ./rulegen -in ruledata -out wrap_table_gen.go

// Tool is a command head such as git or golangci-lint; "any" names rules that apply to every tool.
type Tool string

// RuleID is "<Tool>.<slug>"; its prefix names the rule file that holds it.
type RuleID string

// Action is what a matching rule does with a command segment.
type Action string

const (
	ActionWrap Action = "wrap" // run behind rtk
	ActionKeep Action = "keep" // run as typed; checked before every wrap rule
)

// PipeSafety says at which pipeline positions a wrapped command keeps its meaning.
type PipeSafety string

const (
	PipeNone     PipeSafety = "none"     // never inside a pipeline
	PipeProducer PipeSafety = "producer" // only as the first command of a pipeline
	PipeBoth     PipeSafety = "both"     // at any position
)

// Rule is one compiled row of a rule file; the YAML description stays in the file because nothing reads it at run time.
type Rule struct {
	ID     RuleID     `yaml:"id"`
	Action Action     `yaml:"action"`
	Reason string     `yaml:"reason"`
	Pipe   PipeSafety `yaml:"pipe"`
	Match  Match      `yaml:"match"`
}

// Match selects the segments a rule is about; every non-empty field must hold.
type Match struct {
	Command      []Tool   `yaml:"command"`
	Subcommand   []string `yaml:"subcommand"`
	RequireFlags []string `yaml:"require_flags"`
	AnyFlags     []string `yaml:"any_flags"`
	ExcludeFlags []string `yaml:"exclude_flags"`
	Unclassified bool     `yaml:"unclassified"`
}

// toolTable is one tool's rules in evaluation order, built by rulegen from the any file and the tool's own file.
type toolTable struct {
	keep, wrap []Rule
	// longSingleDash marks tools whose single-dash words are whole options (go -json, find -print0), never clusters.
	longSingleDash bool
}

// IsShimTool reports whether name has a wrap rule, so the PATH shim stands in front of it.
func IsShimTool(name string) bool {
	t, ok := builtinTools[Tool(name)]
	return ok && len(t.wrap) > 0
}

// ShimTools lists every tool that has a wrap rule, sorted.
func ShimTools() []Tool {
	return append([]Tool(nil), shimTools...)
}

// ruleMatches reports whether r holds for one unwrapped segment.
func ruleMatches(r Rule, s segFacts, longDash bool) bool {
	m := r.Match
	if m.Unclassified && !s.unclassified {
		return false
	}
	if len(m.Subcommand) > 0 && (s.unclassified || !slices.Contains(m.Subcommand, s.sub)) {
		return false
	}
	for _, f := range m.RequireFlags {
		if !hasFlag(s.args, f, longDash) {
			return false
		}
	}
	if len(m.AnyFlags) > 0 && !anyFlag(s.args, m.AnyFlags, longDash) {
		return false
	}
	return !anyFlag(s.args, m.ExcludeFlags, longDash)
}

func anyFlag(args, flags []string, longDash bool) bool {
	for _, f := range flags {
		if hasFlag(args, f, longDash) {
			return true
		}
	}
	return false
}

// hasFlag matches a flag by name before "=", and a one-letter flag inside a short cluster (-rn holds -n).
func hasFlag(args []string, flag string, longDash bool) bool {
	letter := !longDash && isShortCluster(flag) && len(flag) == 2
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, _, _ := strings.Cut(a, "=")
		if name == flag || letter && isShortCluster(name) && strings.IndexByte(name[1:], flag[1]) >= 0 {
			return true
		}
	}
	return false
}

func isShortCluster(w string) bool {
	return len(w) > 1 && w[0] == '-' && w[1] != '-'
}
