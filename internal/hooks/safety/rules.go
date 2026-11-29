package safety

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// GateRule is one entry of gate-rules.json: a typed Bash check that a prose rule points at.
type GateRule struct {
	ID       string       `json:"id"`       // kebab-case, unique
	Match    GateMatch    `json:"match"`    // exactly one matcher kind set
	Decision GateDecision `json:"decision"` // only advise ships: allowed, with Reason as context
	Reason   string       `json:"reason"`   // one line, at most ruleReasonMax runes, naming the allowed route
	Source   string       `json:"source"`   // the repo-relative .md file whose prose the entry enforces
}

// GateMatch is judged on parsed invocations, never on data text such as a commit message or an echo.
type GateMatch struct {
	Git     *GitMatch `json:"git,omitempty"`
	InPlace []string  `json:"in_place,omitempty"` // in-place editors (guards.json writer_script_flags) rewriting a non-temp file
}

// GitMatch matches a git verb by shell.EachGit: a listed flag with no pathspec, or (Dirs) a directory pathspec.
type GitMatch struct {
	Verbs []string `json:"verbs"`
	Flags []string `json:"flags,omitempty"`
	Dirs  bool     `json:"dirs,omitempty"`
}

// GateDecision is what a matching entry does; deny and ask need the owner's yes (R13) and an evaluator first.
type GateDecision string

// GateAdvise allows the call and adds the entry's reason as model-visible context.
const GateAdvise GateDecision = "advise"

const ruleReasonMax = 120

var (
	ruleID     = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`) })
	ruleSource = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+\.md$`) })
)

// gateRules is gate-rules.json decoded and validated once; a malformed embedded list panics: safety-scan fails closed.
var gateRules = sync.OnceValue(func() []GateRule {
	rules, err := decodeGateRules(assets.GateRules())
	if err != nil {
		panic("safety: gate-rules.json: " + err.Error())
	}
	return rules
})

// activeGateRules is the list scan applies; a seam so a test can judge a command with and without it.
var activeGateRules = gateRules

func decodeGateRules(raw []byte) ([]GateRule, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rules []GateRule
	if err := dec.Decode(&rules); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the list")
	}
	if err := validateRules(rules); err != nil {
		return nil, err
	}
	return rules, nil
}

func validateRules(rules []GateRule) error {
	seen := map[string]bool{}
	for i, r := range rules {
		if err := r.validate(); err != nil {
			return fmt.Errorf("rule %d (%q): %w", i, r.ID, err)
		}
		if seen[r.ID] {
			return fmt.Errorf("rule %d: duplicate id %q", i, r.ID)
		}
		seen[r.ID] = true
	}
	return nil
}

func (r GateRule) validate() error {
	switch n := len([]rune(r.Reason)); {
	case !ruleID().MatchString(r.ID):
		return errors.New("id: want kebab-case")
	case r.Decision != GateAdvise:
		return fmt.Errorf("decision %q: only advise is evaluated", r.Decision)
	case n == 0 || n > ruleReasonMax || strings.ContainsAny(r.Reason, "\r\n"):
		return fmt.Errorf("reason: want one line of 1-%d chars", ruleReasonMax)
	case !ruleSource().MatchString(r.Source):
		return errors.New("source: want a repo-relative .md path")
	}
	return r.Match.validate()
}

func (m GateMatch) validate() error {
	if (m.Git == nil) == (len(m.InPlace) == 0) {
		return errors.New("match: set exactly one of git, in_place")
	}
	if g := m.Git; g != nil {
		if len(g.Verbs) == 0 || slices.Contains(g.Verbs, "") {
			return errors.New("match.git.verbs: want one or more verbs")
		}
		if slices.ContainsFunc(g.Flags, func(f string) bool { return !strings.HasPrefix(f, "-") }) {
			return errors.New("match.git.flags: every flag starts with -")
		}
		return nil
	}
	editors := shell.GuardTools("writer_script_flags")
	for _, e := range m.InPlace {
		if _, ok := editors[e]; !ok {
			return fmt.Errorf("match.in_place: %q is not an in-place editor in guards.json", e)
		}
	}
	return nil
}

// advised is the allow res with every matching entry's reason added to its Context.
func advised(in *core.Input, cmd string, res core.Result) core.Result {
	rules := activeGateRules() // outside ruleMatches' recover: a malformed embedded list must fail closed
	if cmd == "" || in.ToolName != "" && !strings.EqualFold(in.CanonicalTool(), "Bash") {
		return res
	}
	notes := []string{res.Context}
	for _, r := range rules {
		if ruleMatches(r.Match, cmd, in.CWD) {
			notes = append(notes, r.Reason+" ("+r.Source+")")
		}
	}
	res.Context = core.JoinNonEmpty("\n", notes...)
	return res
}

// ruleMatches reports m matching one of cmd's invocations; a parser panic is no match, as advice never blocks.
func ruleMatches(m GateMatch, cmd, cwd string) (hit bool) {
	defer func() {
		if recover() != nil {
			hit = false
		}
	}()
	if m.Git != nil {
		return m.Git.matches(cmd, cwd)
	}
	return inPlaceEdit(m.InPlace, cmd, cwd)
}

func (g *GitMatch) matches(cmd, cwd string) bool {
	if !strings.Contains(cmd, "git") || !slices.ContainsFunc(g.Verbs, func(v string) bool { return strings.Contains(cmd, v) }) {
		return false
	}
	return shell.EachGit(cmd, cwd, func(target, verb string, args []string) bool {
		return slices.Contains(g.Verbs, verb) && g.argsMatch(target, args)
	})
}

// argsMatch is the verb alone with no Flags or Dirs set, else a listed flag with no pathspec or a directory pathspec.
func (g *GitMatch) argsMatch(dir string, args []string) bool {
	if len(g.Flags) == 0 && !g.Dirs {
		return true
	}
	flags, specs := splitPathspecs(args)
	named := len(specs) > 0 || slices.ContainsFunc(flags, func(f string) bool { return strings.HasPrefix(f, "--pathspec-from-file") })
	if !named && slices.ContainsFunc(flags, func(f string) bool { return slices.Contains(g.Flags, f) }) {
		return true
	}
	return g.Dirs && slices.ContainsFunc(specs, func(s string) bool { return namesDir(dir, s) })
}

// splitPathspecs sorts a git verb's words into flags and pathspecs; `--` ends the flags.
func splitPathspecs(args []string) (flags, specs []string) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--":
			return flags, append(specs, args[i+1:]...)
		case a == "--pathspec-from-file" && i+1 < len(args):
			flags, i = append(flags, a), i+1
		case strings.HasPrefix(a, "-") && a != "-":
			flags = append(flags, a)
		default:
			specs = append(specs, a)
		}
	}
	return flags, specs
}

// namesDir reports a pathspec naming a directory under dir: `.`, `..`, `:/`, a trailing slash, or an existing one.
func namesDir(dir, spec string) bool {
	if spec == "." || spec == ".." || spec == ":/" || strings.HasSuffix(spec, "/") {
		return true
	}
	if strings.ContainsAny(spec, "*?[:") { // a glob or pathspec magic names files by pattern
		return false
	}
	if !filepath.IsAbs(spec) {
		if dir == "" {
			return false
		}
		spec = filepath.Join(dir, spec)
	}
	fi, err := os.Stat(spec)
	return err == nil && fi.IsDir()
}

// inPlaceEdit reports one of editors rewriting, in place, a file outside the temp folders.
func inPlaceEdit(editors []string, cmd, cwd string) bool {
	if !slices.ContainsFunc(editors, func(e string) bool { return strings.Contains(cmd, e) }) {
		return false
	}
	targets := core.SegmentTargets(cmd, cwd, func(rest []string) []string {
		if rest = shell.DropRtk(rest); len(rest) == 0 || !slices.Contains(editors, filepath.Base(rest[0])) {
			return nil
		}
		return core.InPlaceFiles(rest)
	})
	return slices.ContainsFunc(targets, func(p string) bool { return !tempRemovable(p) })
}
