package ask

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/platform/severity"
)

// reviewFinding is one structured finding row; its schema is generated from it.
type reviewFinding struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Severity string `json:"severity" jsonschema:"enum=CRITICAL|HIGH|MEDIUM|LOW"`
	Claim    string `json:"claim"`
}

type reviewRows struct {
	Findings []reviewFinding `json:"findings"`
}

type specReviewRows struct {
	Verdict  string          `json:"verdict" jsonschema:"enum=SPEC_COMPLIANT|SPEC_ISSUES"`
	Evidence string          `json:"evidence,omitempty"`
	Findings []reviewFinding `json:"findings"`
}

var (
	reviewFindingsSchema = wire.SchemaFor[reviewRows]()
	specReviewSchema     = wire.SchemaFor[specReviewRows]()
)

type reviewEnvelope struct {
	wire.Envelope
	Findings json.RawMessage `json:"findings,omitempty"`
	Verdict  string          `json:"verdict,omitempty"`
	reviewVerdict
}

// UnmarshalJSON decodes the embedded Envelope alone, so its promoted method never swallows findings or the verdict.
func (e *reviewEnvelope) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &e.Envelope); err != nil {
		return err
	}
	rest := struct {
		Findings json.RawMessage `json:"findings"`
		Verdict  string          `json:"verdict"`
		*reviewVerdict
	}{reviewVerdict: &e.reviewVerdict}
	if err := json.Unmarshal(b, &rest); err != nil {
		return err
	}
	e.Findings, e.Verdict = rest.Findings, rest.Verdict
	return nil
}

// reviewVerdict is computed from the findings alone (counts are of distinct findings), never from the stated word.
type reviewVerdict struct {
	Computed    string         `json:"computed_verdict,omitempty"` // SHIP | FIX REQUIRED | BLOCK | unjudged
	Counts      map[string]int `json:"counts,omitempty"`
	Mergeable   bool           `json:"mergeable,omitempty"`    // only MEDIUM/LOW: fix on main
	VerdictNote string         `json:"verdict_note,omitempty"` // set when the stated verdict was overruled
}

// reduceFindings: CRITICAL is BLOCK, HIGH FIX REQUIRED, MEDIUM/LOW FIX REQUIRED (mergeable below the bar), none SHIP.
func reduceFindings(fs []quality.Finding, unjudged bool) reviewVerdict {
	return reduceFindingsFor(fs, unjudged, false)
}

func reduceFindingsFor(fs []quality.Finding, unjudged, spec bool) reviewVerdict {
	v := reviewVerdict{Computed: "SHIP", Counts: map[string]int{}}
	for _, name := range severity.Names() {
		v.Counts[name] = 0
	}
	for _, f := range fs {
		v.Counts[severity.Of(f.Severity).String()]++
	}
	if spec {
		v.Computed = quality.ComputeSpecVerdict(fs, unjudged)
		return v
	}
	v.Computed, v.Mergeable = quality.ComputeVerdict(fs, unjudged, severity.DefaultBar)
	return v
}

// fixBar is the --fix bar of a review loop.
type fixBar = severity.Bar

const defaultFixBar = severity.DefaultBar

// serious reports whether the finding must be fixed under bar (zero = the default bar).
func (f roundFinding) serious(bar severity.Bar) bool { return bar.Serious(severity.Of(f.Severity)) }

// reported is the open findings a typed --level asks for; with none typed every open finding is listed.
func reported(open []roundFinding, level fixBar) []roundFinding {
	var unset fixBar
	if level == unset {
		return open
	}
	return slices.DeleteFunc(slices.Clone(open), func(f roundFinding) bool { return !f.serious(level) })
}

// countsLine is the round's finding counts per level, most severe first, as the status line prints them.
func (r reviewRound) countsLine() string {
	n := map[severity.Level]int{}
	for _, f := range r.Findings {
		n[severity.Of(f.Severity)]++
	}
	var parts []string
	for _, l := range severity.Levels() {
		parts = append(parts, fmt.Sprintf("%s %d", l, n[l]))
	}
	if n[severity.Unknown] > 0 {
		parts = append(parts, fmt.Sprintf("%s %d", severity.Unknown, n[severity.Unknown]))
	}
	return strings.Join(parts, " ")
}

// bySeverity is a copy of fs, most severe first, ties in ledger order.
func bySeverity(fs []roundFinding) []roundFinding {
	out := slices.Clone(fs)
	slices.SortStableFunc(out, func(a, b roundFinding) int { return cmp.Compare(severity.Of(b.Severity), severity.Of(a.Severity)) })
	return out
}

// owesFixes reports open findings a clean round still has to fix under the --fix bar.
func (d *reviewLoop) owesFixes() bool {
	open := map[string]int{}
	for _, f := range d.openFindings() {
		open[f.Severity]++
	}
	return d.o.Level.Owes(severity.Counts(open))
}

// judged is one report's findings, the verdict they compute and the verdict word the model stated.
type judged struct {
	reviewVerdict
	Findings []quality.Finding
	Stated   string
	Unjudged bool
}

var severityWord = regexp.MustCompile(`(?i)\b(?:CRITICAL|HIGH|MEDIUM|LOW)\b`)

// judgeReport reduces a prose report; findings it cannot parse leave it unjudged, never SHIP.
func judgeReport(answer string) judged { return judgeReportFor(answer, false) }

func judgeReportFor(answer string, spec bool) judged {
	if spec {
		return judgeSpecReport(answer)
	}
	j := judged{Findings: quality.ParseFindings(answer), Stated: quality.StatedVerdict(answer)}
	if t := strings.TrimSpace(answer); len(j.Findings) == 0 && !strings.Contains(t, cleanVerdict) {
		j.Unjudged = j.Stated != "SHIP" || severityWord.MatchString(t)
	}
	j.reviewVerdict = reduceFindings(j.Findings, j.Unjudged)
	return j
}

func judgeSpecReport(answer string) judged {
	j := judged{Findings: quality.ParseFindings(answer), Stated: quality.StatedSpecVerdict(answer)}
	if t := strings.TrimSpace(answer); len(j.Findings) == 0 {
		j.Unjudged = j.Stated != quality.SpecVerdictCompliant || severityWord.MatchString(t)
	}
	j.reviewVerdict = reduceFindingsFor(j.Findings, j.Unjudged, true)
	return j
}

// Note is the one line saying the computed verdict overrides the stated one, or "" when they agree.
func (j judged) Note() string {
	stated := cmp.Or(j.Stated, "none")
	if stated == j.Computed || (j.Stated == "" && !j.Unjudged) {
		return ""
	}
	return "stated " + stated + ", findings compute " + j.Computed
}

// reviewNoteLineFor is the note line closing a text review whose stated verdict the findings overrule.
func reviewNoteLineFor(answer string, spec bool) string {
	if n := judgeReportFor(answer, spec).Note(); n != "" {
		if answer != "" && !strings.HasSuffix(answer, "\n") {
			n = "\n" + n
		}
		return n + "\n"
	}
	return ""
}

// envJudged judges an envelope: its structured findings when it has them, else its prose answer.
func envJudged(env reviewEnvelope) judged { return envJudgedFor(env, false) }

func envJudgedFor(env reviewEnvelope, spec bool) judged {
	if len(env.Findings) == 0 {
		j := judgeReportFor(env.Answer, spec)
		if env.Computed == "unjudged" && len(j.Findings) == 0 { // keep prose findings when structured JSON degraded
			j.Unjudged = true
			j.reviewVerdict = reduceFindingsFor(j.Findings, true, spec)
		}
		return j
	}
	var rows []reviewFinding
	stated := quality.StatedVerdict(env.Answer)
	if spec {
		stated = cmp.Or(env.Verdict, quality.StatedSpecVerdict(env.Answer))
	}
	j := judged{Stated: stated}
	if err := json.Unmarshal(env.Findings, &rows); err != nil {
		j.Unjudged = true
	}
	for _, r := range rows {
		j.Findings = append(j.Findings, quality.Finding{Severity: severity.Of(r.Severity).String(), File: r.File, Line: r.Line, Text: r.Claim})
	}
	j.reviewVerdict = reduceFindingsFor(j.Findings, j.Unjudged, spec)
	return j
}

// withVerdict sets the computed verdict on a successful envelope.
func withVerdict(env reviewEnvelope) reviewEnvelope { return withVerdictFor(env, false) }

func withVerdictFor(env reviewEnvelope, spec bool) reviewEnvelope {
	if env.Error == nil {
		j := envJudgedFor(env, spec)
		env.reviewVerdict = j.reviewVerdict
		env.VerdictNote = j.Note()
		if spec && (j.Computed == quality.SpecVerdictCompliant || j.Computed == quality.SpecVerdictIssues) {
			env.Verdict = j.Computed
		}
	}
	return env
}

func reviewFormatArgs(name string, args []string, structured bool) []string {
	return reviewFormatArgsFor(name, args, structured, false)
}

func reviewFormatArgsFor(name string, args []string, structured, spec bool) []string {
	flags := []string{"--format", "json"}
	if structured && agent.SchemaFor(name).Eng().Caps().OutputSchema == agent.Native {
		schema := reviewFindingsSchema
		if spec {
			schema = specReviewSchema
		}
		flags = append(flags, "--output-schema", schema)
	}
	return slices.Insert(slices.Clone(args), len(args)-1, flags...)
}

// reviewAskCmd is the one seam through which a review runs its ask (tests swap it); cancelling ctx stops the ask.
var reviewAskCmd = runCtx

func runReviewAsk(name string, args []string, o ReviewOptions) int {
	spec := o.Spec != ""
	if o.Format != "json" {
		if o.Adversarial || o.Background {
			return reviewAskCmd(context.Background(), args, os.Stdout)
		}
		answer, rc := captureAnswer(func(out io.Writer) int { return reviewAskCmd(context.Background(), args, out) })
		if _, err := io.WriteString(os.Stdout, answer+reviewNoteLineFor(answer, spec)); err != nil {
			return helpReviewError(err)
		}
		return rc
	}
	args = reviewFormatArgsFor(name, args, true, spec)
	if o.Background {
		return reviewAskCmd(context.Background(), args, os.Stdout)
	}
	answer, rc := captureAnswer(func(out io.Writer) int { return reviewAskCmd(context.Background(), args, out) })
	env, rc, err := parseReviewEnvelopeFor([]byte(answer), rc, reviewNote(rc), spec)
	if err != nil {
		if rc != 0 { // a failed ask may print no envelope; keep its own exit code
			return rc
		}
		return helpReviewError(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(withVerdictFor(env, spec)); err != nil {
		return helpReviewError(err)
	}
	return rc
}

func parseReviewEnvelope(data []byte, rc int, note io.Writer) (reviewEnvelope, int, error) {
	return parseReviewEnvelopeFor(data, rc, note, false)
}

func parseReviewEnvelopeFor(data []byte, rc int, note io.Writer, spec bool) (reviewEnvelope, int, error) {
	var env reviewEnvelope
	if err := json.Unmarshal(data, &env.Envelope); err != nil {
		return env, rc, fmt.Errorf("review envelope: %w", err)
	}
	schemaError := env.Error != nil && env.Error.Kind == "schema"
	if !schemaError && agent.SchemaFor(cmp.Or(env.Runner, env.Agent)).Eng().Caps().OutputSchema != agent.Native && len(env.Structured) == 0 {
		return env, rc, nil
	}
	if env.Error != nil && !schemaError {
		return env, rc, nil
	}
	var err error
	env, err = reviewFindingsFor(env, note, spec)
	if schemaError {
		env.Status, env.Error, rc = "ok", nil, 0
	}
	return env, rc, err
}

func reviewFindings(env reviewEnvelope, note io.Writer) (reviewEnvelope, error) {
	return reviewFindingsFor(env, note, false)
}

func reviewFindingsFor(env reviewEnvelope, note io.Writer, spec bool) (reviewEnvelope, error) {
	raw := env.Structured
	if len(raw) == 0 {
		raw = json.RawMessage(env.Answer)
	}
	fs, verdict, err := decodeReviewRows(string(raw), spec)
	if err != nil {
		if _, err := fmt.Fprintln(note, "review: invalid findings; keeping prose answer"); err != nil {
			return env, err
		}
		env.Structured, env.Computed = nil, "unjudged" // schema-invalid findings never pass as SHIP
		return env, nil
	}
	findings, err := json.Marshal(fs)
	if err != nil {
		return env, err
	}
	env.Findings, env.Verdict, env.Structured = findings, verdict, nil // the findings ride once
	return env, nil
}

func decodeReviewRows(raw string, spec bool) ([]reviewFinding, string, error) {
	if spec {
		rows, _, err := wire.Decode[specReviewRows](raw)
		return rows.Findings, rows.Verdict, err
	}
	rows, _, err := wire.Decode[reviewRows](raw)
	return rows.Findings, "", err
}

func reviewPartAnswer(ctx context.Context, name string, args []string, o ReviewOptions) (string, wire.Usage, int) {
	spec := o.Spec != ""
	var out bytes.Buffer
	rc := reviewAskCmd(ctx, reviewFormatArgsFor(name, args, o.Format == "json", spec), &out)
	var env wire.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		if rc != 0 { // a failed ask may write nothing to stdout; keep its own exit code and message
			return "", wire.Usage{}, rc
		}
		return "", wire.Usage{}, helpReviewError(err)
	}
	usage := wire.Usage{}
	if env.Usage != nil {
		usage = *env.Usage
	}
	if o.Format == "json" {
		parsed, code, err := parseReviewEnvelopeFor(out.Bytes(), rc, reviewNote(rc), spec)
		if err != nil {
			return "", usage, helpReviewError(err)
		}
		out.Reset()
		if err := json.NewEncoder(&out).Encode(withVerdictFor(parsed, spec)); err != nil {
			return "", usage, helpReviewError(err)
		}
		return out.String(), usage, code
	}
	answer := env.Answer
	if answer != "" && !strings.HasSuffix(answer, "\n") {
		answer += "\n"
	}
	out.Reset()
	out.WriteString(answer)
	if err := printDenials(&out, wire.Result{Denials: env.Denials}); err != nil {
		return "", usage, helpReviewError(err)
	}
	return out.String(), usage, rc
}

func specVerdictOf(computed string, spec bool) string {
	if spec && (computed == quality.SpecVerdictCompliant || computed == quality.SpecVerdictIssues) {
		return computed
	}
	return ""
}

func collectMergedParts(answers []string, spec bool) (merged reviewEnvelope, rows []json.RawMessage, usage wire.Usage, denials *wire.Denials, prose []string, js []judged, err error) {
	rows = []json.RawMessage{}
	prose = make([]string, 0, len(answers))
	js = make([]judged, 0, len(answers))
	for _, answer := range answers {
		var env reviewEnvelope
		if err = json.Unmarshal([]byte(answer), &env); err != nil {
			return merged, nil, usage, nil, nil, nil, err
		}
		if env.Usage != nil {
			usage = sumReviewUsage(usage, *env.Usage)
		}
		if len(env.Findings) > 0 {
			var findings []json.RawMessage
			if err = json.Unmarshal(env.Findings, &findings); err != nil {
				return merged, nil, usage, nil, nil, nil, err
			}
			rows = append(rows, findings...)
		}
		denials = sumReviewDenials(denials, env.Denials)
		prose = append(prose, partProse(env))
		js = append(js, envJudgedFor(env, spec))
		merged = env
	}
	return merged, rows, usage, denials, prose, js, nil
}

func printReviewMerged(o ReviewOptions, parts []part, answers []string) error {
	spec := o.Spec != ""
	if o.Format != "json" {
		return printMerged(o.Adversarial, parts, answers)
	}
	merged, rows, usage, denials, prose, js, err := collectMergedParts(answers, spec)
	if err != nil {
		return err
	}
	if len(rows) > 0 || len(merged.Findings) > 0 {
		if merged.Findings, err = json.Marshal(rows); err != nil {
			return err
		}
	}
	merged.Structured, merged.Denials = nil, denials
	merged.Answer = mergeReportsJudged(o.Adversarial, parts, prose, js)
	m := mergeJudgedFor(js, len(answers) < len(parts), spec)
	merged.reviewVerdict, merged.VerdictNote = m.reviewVerdict, m.Note()
	if v := specVerdictOf(m.Computed, spec); v != "" {
		merged.Verdict = v
	}
	merged.Usage = &usage
	return json.NewEncoder(os.Stdout).Encode(merged)
}

// partProse is a part's answer; a structured part is rendered as finding lines so the merge reads them too.
func partProse(env reviewEnvelope) string {
	if len(env.Findings) == 0 {
		return env.Answer
	}
	var b strings.Builder
	for _, f := range envJudged(env).Findings {
		fmt.Fprintf(&b, "[%s] %s:%d — %s\n", f.Severity, f.File, f.Line, f.Text)
	}
	return cmp.Or(b.String(), env.Answer) // an empty findings array keeps the model's own answer
}

// sumReviewDenials adds b's count to a and keeps the first three labels overall.
func sumReviewDenials(a, b *wire.Denials) *wire.Denials {
	if b == nil {
		return a
	}
	if a == nil {
		a = &wire.Denials{Commands: []string{}}
	}
	a.Count += b.Count
	a.Commands = append(a.Commands, b.Commands...)[:min(3, len(a.Commands)+len(b.Commands))]
	return a
}

func helpReviewError(err error) int {
	fmt.Fprintln(os.Stderr, "review:", err)
	return 1
}

// ask already prints schema failures; a successful dispatch needs its own degradation note.
func reviewNote(rc int) io.Writer {
	if rc != 0 {
		return io.Discard
	}
	return os.Stderr
}
