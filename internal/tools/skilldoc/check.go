package skilldoc

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
)

var (
	checkNames = map[string]bool{"schema": true, "cites": true, "links": true, "shape": true, "test-target": true, "command": true, "owns": true}
	onFailThen = map[string]bool{"": true, "fail": true, "placeholder": true, "repair": true}
)

// stages checks one sibling list; outer is the parent's list for a nested call (nil at the top).
func (v *validator) stages(list []Stage, outer []Stage) {
	keys := map[string]bool{}
	for _, s := range list {
		keys[s.Key] = true
	}
	for i, s := range list {
		v.stage(s, keys, list[:i])
		if len(s.Steps) > 0 {
			if outer != nil {
				v.add(s.Line, "stage-kind", LevelHigh, "step %q: steps nest one level only", s.Key)
				continue
			}
			v.stages(s.Steps, list)
		}
	}
}

func (v *validator) stage(s Stage, keys map[string]bool, before []Stage) {
	if !ids.StageKey(s.Key).IsValid() {
		v.add(s.Line, "stage-key", LevelHigh, "stage key %q must match [a-z][a-z0-9-]*", s.Key)
	}
	v.kindRules(s)
	v.refs(s, keys, before)
	v.files(s)
	v.owns(s)
	if s.OnFail.Then == "placeholder" && s.OnFail.Text == "" || !onFailThen[s.OnFail.Then] {
		v.add(s.Line, "stage-kind", LevelMedium, "step %q on_fail needs a valid then, and text with placeholder", s.Key)
	}
	for _, c := range s.Check {
		if !checkNames[c] {
			v.add(s.Line, "stage-kind", LevelMedium, "step %q has unknown check %q", s.Key, c)
		}
	}
	if !s.Route.Valid() || s.MaxParallel < 0 {
		v.add(s.Line, "stage-kind", LevelMedium, "step %q has an invalid route selector or max_parallel", s.Key)
	}
	if s.PoolRole != "" && !s.PoolRole.Valid() {
		v.add(s.Line, "stage-kind", LevelMedium, "step %q has invalid pool_role %q (want middle or leaf)", s.Key, s.PoolRole)
	}
	v.limits(s)
}

// limits reports a limit with an unknown budget or scope, a non-positive ceiling, or an action other than report.
func (v *validator) limits(s Stage) {
	for _, l := range s.Limits {
		if !l.Budget.Writable() || !l.Scope.Valid() || l.Ceiling <= 0 || !l.Action.Valid() {
			v.add(s.Line, "stage-limit", LevelMedium,
				"step %q limit %q needs a known budget and scope, ceiling > 0 and action report (got %q, %q, %d, %q)",
				s.Key, l.Name, l.Budget, l.Scope, l.Ceiling, l.Action)
		}
	}
}

// prefixed names the step in each check message.
func prefixed(key string, checks []check) []check {
	out := make([]check, len(checks))
	for i, c := range checks {
		out[i] = check{c.bad, fmt.Sprintf("step %q: %s", key, c.msg)}
	}
	return out
}

func oneOf(val string, set ...string) bool {
	return slices.Contains(set, val)
}

// kindRules checks the keys each kind requires or forbids.
func (v *validator) kindRules(s Stage) {
	var checks []check
	switch {
	case s.Include != "":
		checks = includeChecks(s)
	case s.Kind == StageBuiltin:
		checks = builtinChecks(s)
	case s.Kind == StageAgent || s.Kind == StageFanOut:
		checks = agentChecks(s)
	case s.Kind == StageGate:
		checks = gateChecks(s)
	default:
		checks = []check{{true, fmt.Sprintf("kind %q is not builtin, agent, fan_out or gate", s.Kind)}}
	}
	v.report(s.Line, "stage-kind", LevelHigh, prefixed(s.Key, checks))
}

func includeChecks(s Stage) []check {
	return []check{{s.Kind != "" || len(s.Steps) > 0 || s.Performer != "", "include excludes kind, steps and performer"}}
}

func builtinChecks(s Stage) []check {
	return []check{
		{s.Use == "", "builtin needs use"},
		{s.Performer != "" || s.Over != "" || len(s.Steps) > 0, "builtin takes no performer, over or steps"},
	}
}

func gateChecks(s Stage) []check {
	return []check{
		{s.Question == "" || len(s.Options) < 2 || len(s.Holds) == 0, "gate needs question, two or more options and holds"},
		{s.Performer != "" || s.Over != "" || len(s.Steps) > 0 || !s.Output.IsZero(), "gate takes no performer, over, steps or output"},
	}
}

func agentChecks(s Stage) []check {
	fan := s.Kind == StageFanOut
	return []check{
		{!oneOf(string(s.Performer), "root", "worker", "scout"), "needs performer root, worker or scout"},
		{fan && s.Over == "", "fan_out needs over"},
		{!fan && (s.Over != "" || s.MaxParallel != 0), "agent takes no over or max_parallel"},
		{len(s.Steps) > 0 && (!fan || s.Performer != PerformerWorker), "only a fan_out with performer worker holds steps"},
		{!oneOf(s.Context, "", "session", "fresh"), "context must be session or fresh"},
		{!oneOf(s.Order, "", "declared", "post_order"), "order must be declared or post_order"},
	}
}

// refs resolves needs, holds, repair stage, over, input_from and when against the sibling keys.
func (v *validator) refs(s Stage, keys map[string]bool, before []Stage) {
	miss := func(what, ref string) {
		v.add(s.Line, "stage-ref", LevelHigh, "step %q %s names unknown stage %q", s.Key, what, ref)
	}
	for _, n := range s.Needs {
		if !keys[n] || n == s.Key {
			miss("needs", n)
		}
	}
	for _, h := range s.Holds {
		if !keys[h] {
			miss("holds", h)
		}
	}
	if s.OnFail.Then == "repair" && !keys[s.OnFail.Stage] {
		miss("on_fail.stage", s.OnFail.Stage)
	}
	v.dataRefs(s, keys, miss)
	if s.Cond != nil {
		v.whenRefs(s, before)
	}
}

// dataRefs checks the dotted refs of over and input_from.
func (v *validator) dataRefs(s Stage, keys map[string]bool, miss func(what, ref string)) {
	if s.Over != "" && !refHead(s.Over, keys) {
		miss("over", s.Over)
	}
	for _, from := range s.InputFrom {
		if !strings.HasPrefix(from, "file(") && !refHead(from, keys) {
			miss("input_from", from)
		}
	}
}

// refHead reports whether the first segment of a dotted ref is inputs or a sibling key.
func refHead(ref string, keys map[string]bool) bool {
	head, _, _ := strings.Cut(ref, ".")
	return head == "inputs" || keys[head]
}

// whenRefs requires each ref to start at inputs, a needed stage or an earlier gate.
func (v *validator) whenRefs(s Stage, before []Stage) {
	allowed := map[string]bool{}
	for _, n := range s.Needs {
		allowed[n] = true
	}
	for _, b := range before {
		if b.Kind == StageGate {
			allowed[b.Key] = true
		}
	}
	for _, t := range s.Cond.Terms {
		head := t.Ref[0]
		if head == "inputs" {
			if len(t.Ref) < 2 || v.d.Front.Inputs[t.Ref[1]].Type == "" {
				v.add(s.Line, "stage-ref", LevelHigh, "step %q when: %q is not a declared input", s.Key, strings.Join(t.Ref, "."))
			}
		} else if !allowed[head] {
			v.add(s.Line, "stage-ref", LevelHigh, "step %q when: %q is neither in needs nor an earlier gate", s.Key, head)
		}
	}
}

// files checks that schema and template paths exist.
func (v *validator) files(s Stage) {
	refs := []string{s.Input.Path, s.Output.Path, s.Template}
	for _, m := range s.Material {
		refs = append(refs, m.Schema.Path)
	}
	for _, r := range refs {
		if r != "" && !v.exists(r) {
			v.add(s.Line, "schema-ref", LevelMedium, "step %q names %q, which does not exist", s.Key, r)
		}
	}
}

var placeholder = regexp.MustCompile(`\$\{[^}]*\}`)

// owns keeps every owned glob inside the repository and under frontmatter writes.
func (v *validator) owns(s Stage) {
	for _, o := range s.Owns {
		flat := placeholder.ReplaceAllString(o, "X")
		if c := path.Clean(flat); strings.HasPrefix(c, "/") || c == ".." || strings.HasPrefix(c, "../") {
			v.add(s.Line, "writes", LevelHigh, "step %q owns %q, which escapes the repository", s.Key, o)
			continue
		}
		if !v.underWrites(flat) {
			v.add(s.Line, "writes", LevelMedium, "step %q owns %q, outside frontmatter writes", s.Key, o)
		}
	}
}

func (v *validator) underWrites(flat string) bool {
	for _, w := range v.d.Front.Writes {
		if globRegexp(placeholder.ReplaceAllString(w, "X")).MatchString(flat) {
			return true
		}
	}
	return false
}

// globRegexp turns a glob with ** and * into an anchored regexp.
func globRegexp(g string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(g); i++ {
		switch {
		case strings.HasPrefix(g[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(g[i:], "**"):
			b.WriteString(".*")
			i++
		case g[i] == '*':
			b.WriteString("[^/]*")
		default:
			b.WriteString(regexp.QuoteMeta(g[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}
