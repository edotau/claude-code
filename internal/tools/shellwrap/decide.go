package shellwrap

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// WrapVerdict is what happened to a command.
type WrapVerdict string

const (
	VerdictWrapped  WrapVerdict = "wrapped"  // rtk was put in front
	VerdictRaw      WrapVerdict = "raw"      // ran as typed
	VerdictStripped WrapVerdict = "stripped" // code mode: an rtk prefix was dropped
)

// ReasonCode says why a command ran as it did.
type ReasonCode string

const (
	ReasonRule          ReasonCode = "rule"            // a keep rule decided; Rule names it
	ReasonNoMatch       ReasonCode = "no_match"        // no rule is about this command
	ReasonCodeMode      ReasonCode = "codemode"        // scripts read raw output, so nothing gains rtk
	ReasonNotPipe       ReasonCode = "not_pipe"        // stdout is a terminal or file, not the agent's pipe
	ReasonLineUnseen    ReasonCode = "line_unseen"     // the call is not one of the tool line's segments
	ReasonNotToolShell  ReasonCode = "not_tool_shell"  // the caller is not an agent's tool shell
	ReasonFDRedirect    ReasonCode = "fd_redirect"     // stdout is redirected inside the line
	ReasonPipeline      ReasonCode = "pipeline_output" // the rule's pipe safety forbids this position
	ReasonSubstitution  ReasonCode = "substitution"    // a subshell or substitution reads the output
	ReasonSourceInLine  ReasonCode = "source_in_line"  // source, . or eval runs unseen commands
	ReasonEnvAltered    ReasonCode = "env_altered"     // the line changes PATH or HOME
	ReasonWrapper       ReasonCode = "wrapper"         // sudo, timeout and similar run the command, not the shell
	ReasonUnparsed      ReasonCode = "unparsed"        // the lexer rejected the line
	ReasonEngineMissing ReasonCode = "engine_missing"  // no rtk binary on PATH
	ReasonEngineVerb    ReasonCode = "engine_verb"     // code mode: an rtk verb that is not a shimmed tool
)

// BypassRule is the keep rule an `rtk bypass <cmd>` call hits; the decision log counts it.
const BypassRule RuleID = "any.bypass"

const (
	rtkTool      = "rtk"
	enginePrefix = "rtk "
)

// Call is one line up for a decision.
type Call struct {
	Line     string
	CodeMode bool
}

// Step is the decision for one segment of the line.
type Step struct {
	Tool    Tool
	Args    []string
	Verdict WrapVerdict
	Reason  ReasonCode
	Rule    RuleID
}

// Outcome is the decision for a whole line; Line is the form to run, empty when it runs as typed.
type Outcome struct {
	Verdict WrapVerdict
	Reason  ReasonCode
	Rule    RuleID
	Line    string
	Steps   []Step
}

// Decide runs the rule table over every segment of c.Line; it never refuses, it only picks a form.
func Decide(c Call) Outcome {
	segs, err := shell.SplitSegments(c.Line)
	if err != nil {
		return Outcome{Verdict: VerdictRaw, Reason: ReasonUnparsed}
	}
	if len(segs) == 0 {
		return Outcome{Verdict: VerdictRaw, Reason: ReasonNoMatch}
	}
	facts := make([]segFacts, len(segs))
	for i := range segs {
		facts[i] = factsOf(segs[i])
	}
	if c.CodeMode {
		return strip(c.Line, facts)
	}
	if r := lineReason(segs, facts); r != "" {
		return Outcome{Verdict: VerdictRaw, Reason: r}
	}
	steps := make([]Step, len(segs))
	for i := range segs {
		steps[i] = decideSegment(segs, i, facts[i])
	}
	return combine(c.Line, facts, steps)
}

// decideSegment applies keep rules (any file first, first match wins), then wrap rules (last match wins).
func decideSegment(segs []shell.Segment, i int, f segFacts) Step {
	step := Step{Tool: Tool(f.tool), Args: f.args, Verdict: VerdictRaw, Reason: ReasonNoMatch}
	t, ok := builtinTools[Tool(f.tool)]
	if !ok {
		return step
	}
	if id := firstKeep(f, t); id != "" {
		step.Reason, step.Rule = ReasonRule, id
		return step
	}
	hit := lastWrap(f, t)
	switch {
	case hit == nil:
		return step
	case slices.ContainsFunc(f.wrappers, func(w string) bool { return w != "env" }):
		step.Reason = ReasonWrapper
	case stdoutRedirected(segs[i]):
		step.Reason = ReasonFDRedirect
	case !pipeAllowed(hit.Pipe, segs, i):
		step.Reason = ReasonPipeline
	default:
		step.Verdict, step.Reason = VerdictWrapped, ""
	}
	step.Rule = hit.ID
	return step
}

// firstKeep returns the first keep rule that holds; rulegen put the any file's rows ahead of the tool's own.
func firstKeep(f segFacts, t toolTable) RuleID {
	for _, r := range t.keep {
		if ruleMatches(r, f, t.longSingleDash) {
			return r.ID
		}
	}
	return ""
}

// lastWrap follows rtk's table order: the last matching wrap rule decides.
func lastWrap(f segFacts, t toolTable) *Rule {
	var hit *Rule
	for j := range t.wrap {
		if ruleMatches(t.wrap[j], f, t.longSingleDash) {
			hit = &t.wrap[j]
		}
	}
	return hit
}

// combine keeps the whole line as typed when any segment hit a keep rule, else wraps every wrapped segment.
func combine(line string, facts []segFacts, steps []Step) Outcome {
	out := Outcome{Verdict: VerdictRaw, Reason: ReasonNoMatch, Steps: steps}
	var at []int
	for i, s := range steps {
		if s.Reason == ReasonRule {
			return Outcome{Verdict: VerdictRaw, Reason: ReasonRule, Rule: s.Rule, Steps: steps}
		}
		if s.Verdict == VerdictWrapped {
			at = append(at, facts[i].progStart)
		} else if s.Reason != ReasonNoMatch && out.Reason == ReasonNoMatch {
			out.Reason, out.Rule = s.Reason, s.Rule // the first segment a wrap rule wanted explains a raw line
		}
	}
	if len(at) == 0 {
		return out
	}
	out.Verdict, out.Reason, out.Rule = VerdictWrapped, "", ""
	out.Line = insertAt(line, at, enginePrefix)
	return out
}

func insertAt(line string, at []int, text string) string {
	var b strings.Builder
	last := 0
	for _, p := range at {
		b.WriteString(line[last:p])
		b.WriteString(text)
		last = p
	}
	b.WriteString(line[last:])
	return b.String()
}

// strip is code mode: `rtk <shim tool> ...` and `rtk bypass <cmd>` lose the prefix, everything else runs as typed.
func strip(line string, facts []segFacts) Outcome {
	out := Outcome{Verdict: VerdictRaw, Reason: ReasonCodeMode}
	var b strings.Builder
	last := 0
	for _, f := range facts {
		drop, bypass := strippable(f)
		if !drop {
			continue
		}
		next := f.argStarts[0]
		if bypass {
			next, out.Rule = f.argStarts[1], BypassRule
		}
		b.WriteString(line[last:f.progStart])
		last = next
		out.Verdict = VerdictStripped
	}
	if out.Verdict == VerdictStripped {
		b.WriteString(line[last:])
		out.Line = b.String()
	}
	return out
}

// strippable reports an rtk segment whose tool runs without rtk under code mode, and whether it was a bypass.
func strippable(f segFacts) (drop, bypass bool) {
	if f.tool != rtkTool || len(f.args) == 0 || f.progStart < 0 {
		return false, false
	}
	if f.args[0] == "bypass" {
		return len(f.args) > 1, true
	}
	return IsShimTool(f.args[0]), false
}

// CodeModeOn reports whether a CODEMODE value turns code mode on: on, only, 1 or true.
func CodeModeOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "only", "1", "true":
		return true
	}
	return false
}

// EnvCodeModeOn reports whether any harness or vendor code-mode env flag is active (CODEMODE, Claude, or OpenCode).
func EnvCodeModeOn(getenv func(string) string) bool {
	if CodeModeOn(getenv("CODEMODE")) || CodeModeOn(getenv("CLAUDE_CODE_EXPERIMENTAL_CODE_MODE")) {
		return true
	}
	for flag := range strings.SplitSeq(getenv("OPENCODE_FLAGS"), ",") {
		if strings.EqualFold(strings.TrimSpace(flag), "full_codemode") {
			return true
		}
	}
	return false
}
