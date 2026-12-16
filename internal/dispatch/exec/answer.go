package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// DecodeJSONObject extracts the trailing JSON object from answer; the roster's closing UNFIXED line is not part of it.
func DecodeJSONObject(answer string) (json.RawMessage, error) {
	text := strings.TrimSpace(answer)
	if i := strings.LastIndexByte(text, '\n'); i >= 0 && strings.HasPrefix(strings.TrimSpace(text[i+1:]), "UNFIXED:") {
		text = text[:i]
	}
	return textx.DecodeJSONObject(text)
}

// ValidateAnswer checks answer's trailing JSON object against a non-empty schema and decodes a valid hand-back.
func ValidateAnswer(answer string, schema []byte) (json.RawMessage, *subagents.Handback, error) {
	raw, err := DecodeJSONObject(answer)
	if err == nil && len(schema) > 0 {
		err = checkSchema(raw, schema)
	}
	if err != nil && len(schema) > 0 && !errors.As(err, new(schemaFault)) {
		if found := findReport(answer, schema); found != nil {
			raw, err = found, nil
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return raw, parseHandback(raw), nil
}

// findReport returns the last object in answer that fits schema, for models that write on after their report.
func findReport(answer string, schema []byte) json.RawMessage {
	if raw := textx.DecodeCall(answer, "handback"); raw != nil && checkSchema(raw, schema) == nil {
		return raw
	}
	for raw := range textx.JSONObjects(answer) {
		if checkSchema(raw, schema) == nil {
			return raw
		}
	}
	return nil
}

// schemaFault is an output schema that cannot be parsed or resolved, which no answer and no further turn can fit.
type schemaFault struct{ error }

// Unwrap preserves the schema parser or resolver's cause for callers of ValidateAnswer.
func (e schemaFault) Unwrap() error { return e.error }

func checkSchema(raw, schemaBytes []byte) error {
	var s jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &s); err != nil {
		return schemaFault{fmt.Errorf("parse output schema: %w", err)}
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return schemaFault{fmt.Errorf("resolve output schema: %w", err)}
	}
	var inst any
	if err := json.Unmarshal(raw, &inst); err != nil {
		return fmt.Errorf("decode structured JSON: %w", err)
	}
	if err := resolved.Validate(inst); err != nil {
		if problems := textx.SchemaProblems(raw, schemaBytes); len(problems) > 0 {
			return fmt.Errorf("output does not match schema: %s", strings.Join(problems, "; "))
		}
		return fmt.Errorf("output does not match schema: %w", err)
	}
	return nil
}

func parseHandback(raw json.RawMessage) *subagents.Handback {
	var hb subagents.Handback
	if err := json.Unmarshal(raw, &hb); err != nil {
		return nil
	}
	if !hb.Status.IsValid() {
		return nil
	}
	return &hb
}

// settleAnswer validates a successful answer against OutputSchema, allowing one repair retry before failing as schema.
func (r *dispatchRun) settleAnswer(ctx context.Context, out hopOutcome, tries []HopTry) (hopOutcome, []HopTry) {
	schema := len(r.spec.OutputSchema) > 0
	if schema && (out.try.Status == status.DispatchOK || schemaRefused(out.try)) {
		if err := checkSchema([]byte("null"), r.spec.OutputSchema); errors.As(err, new(schemaFault)) {
			return failSchema(out, err), tries
		}
	}
	if schema && schemaRefused(out.try) && ctx.Err() == nil {
		r.schemaInPrompt = true
		out, tries = r.turn(ctx, tries, out.try.Route, nil)
	}
	if out.try.Status != status.DispatchOK {
		return out, tries
	}
	if schema || r.spec.Tools {
		out, tries = r.continueEmpty(ctx, out, tries)
		out, tries = r.continueUnedited(ctx, out, tries)
	}
	if !schema {
		if raw, err := DecodeJSONObject(out.answer); err == nil {
			out.handback = parseHandback(raw)
		}
		return out, tries
	}
	if out.try.Status != status.DispatchOK {
		return out, tries
	}
	accepted, err := r.accept(out)
	if err != nil {
		return r.repairAnswer(ctx, out, tries, err)
	}
	return accepted, tries
}

// accept returns out with its structured report and hand-back when its answer fits OutputSchema.
func (r *dispatchRun) accept(out hopOutcome) (hopOutcome, error) {
	raw, hb, err := ValidateAnswer(out.answer, r.spec.OutputSchema)
	if err != nil {
		return out, err
	}
	out.structured, out.handback = raw, hb
	return out, nil
}

// schemaRefused reports a provider that rejected the output schema itself, before the model did any work.
func schemaRefused(try HopTry) bool {
	if try.Status != status.DispatchFailed {
		return false
	}
	text := strings.ToLower(try.Error)
	return strings.Contains(text, "invalid schema") || strings.Contains(text, "response_format") ||
		strings.Contains(text, "output_schema") || strings.Contains(text, "json_schema")
}

// withSchemaInPrompt moves spec's output schema into its prompt, which may already show the shape.
func withSchemaInPrompt(spec subagents.LaunchSpec) subagents.LaunchSpec {
	if shape := textx.SchemaShape(spec.OutputSchema); len(spec.OutputSchema) > 0 && !strings.Contains(spec.Prompt, shape) {
		spec.Prompt += "\n\nEnd with one JSON object of this shape, filled in with your result:\n" + shape
	}
	spec.OutputSchema = nil
	return spec
}

const (
	maxContinue    = 4
	thoughtTail    = 400
	continuePrompt = "Your last turn ended with no tool call and no answer."
	continueStep   = " Go on from where you stopped: call the next tool you need, or give your final "
	continueLast   = " Do not call another tool. Report now from what you already have, with every open step named: give your final "
	continueReport = "report as one JSON object that matches the required schema."
	continueText   = "answer as text."
)

// continueEmpty goes on in the same session while turns end empty, as when a model only thinks its next tool call.
func (r *dispatchRun) continueEmpty(ctx context.Context, out hopOutcome, tries []HopTry) (hopOutcome, []HopTry) {
	ending := continueReport
	if len(r.spec.OutputSchema) == 0 {
		ending = continueText
	}
	for n := range maxContinue {
		if strings.TrimSpace(out.answer) != "" || out.session == "" || out.try.Status != status.DispatchOK || ctx.Err() != nil {
			break
		}
		step := continueStep
		if n == maxContinue-1 {
			step = continueLast
		}
		prompt, session := continuePrompt+quoteThought(r.thought)+step+ending, out.session
		out, tries = r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) { s.Prompt, s.SessionID = prompt, session })
	}
	return out, tries
}

// uneditedPrompt asks a writing session that reported its task without changing a file to make the edit.
const uneditedPrompt = "You reported the task, but no file in your working directory changed. Make the edit the task " +
	"asks for with your file tools now, check it, then give your final "

// continueUnedited gives an author whose answer left the workdir unchanged one more turn in the same session.
func (r *dispatchRun) continueUnedited(ctx context.Context, out hopOutcome, tries []HopTry) (hopOutcome, []HopTry) {
	if !r.spec.ExpectEdit || r.dirtySnap.Root == "" || out.session == "" || out.try.Status != status.DispatchOK || ctx.Err() != nil {
		return out, tries
	}
	if ws, _ := r.dirtySnap.Delta(analyze.SnapshotDirty(ctx, r.dirtySnap.Root)); ws != "unchanged" {
		return out, tries
	}
	ending := continueReport
	if len(r.spec.OutputSchema) == 0 {
		ending = continueText
	}
	prompt, session := uneditedPrompt+ending, out.session
	again, tries := r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) { s.Prompt, s.SessionID = prompt, session })
	if again.try.Status != status.DispatchOK || strings.TrimSpace(again.answer) == "" {
		return out, tries
	}
	return again, tries
}

// quoteThought shows a model the plan it stopped on, since thinking a call does not make it.
func quoteThought(thought string) string {
	thought = strings.Join(strings.Fields(thought), " ")
	if thought == "" {
		return ""
	}
	if cut := len(thought) - thoughtTail; cut > 0 {
		thought = "…" + strings.ToValidUTF8(thought[cut:], "")
	}
	return " You stopped on this thought, which reached no tool: \"" + thought + "\"."
}

// repairAnswer has the writing session resend a rejected report, then one fresh session reshape or finish it.
func (r *dispatchRun) repairAnswer(ctx context.Context, out hopOutcome, tries []HopTry, firstErr error) (hopOutcome, []HopTry) {
	if ctx.Err() != nil || errors.As(firstErr, new(schemaFault)) {
		return failSchema(out, firstErr), tries
	}
	if out.session != "" && strings.TrimSpace(out.answer) != "" {
		prompt, session := redirectPrompt(firstErr, r.spec.OutputSchema), out.session
		var again hopOutcome
		again, tries = r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) { s.Prompt, s.SessionID = prompt, session })
		if again.try.Status == status.DispatchCanceled {
			return again, tries
		}
		if again.try.Status == status.DispatchOK {
			if accepted, err := r.accept(again); err == nil {
				return accepted, tries
			}
		}
		if ctx.Err() != nil {
			return failSchema(out, firstErr), tries
		}
	}
	prompt := repairPrompt(r.spec.Prompt, out.answer, firstErr, r.spec.OutputSchema)
	repaired, tries := r.turn(ctx, tries, out.try.Route, func(s *subagents.LaunchSpec) { s.Prompt, s.SessionID = prompt, "" })
	if repaired.try.Status != status.DispatchOK {
		return repaired, tries
	}
	accepted, err := r.accept(repaired)
	if err != nil {
		return failSchema(repaired, err), tries
	}
	return accepted, tries
}

// redirectPrompt tells the session that wrote a rejected report each field to fix and the shape to fill.
func redirectPrompt(err error, schema []byte) string {
	return "Your report was not accepted yet: " + err.Error() + ".\nYour work stands; do not redo it. If a step is still open, " +
		"finish it. Then send the report again as one JSON object of this shape, with your real findings, numbers and " +
		"file:line citations:\n" + textx.SchemaShape(schema)
}

// maxRepairAnswer bounds the earlier answer a repair turn quotes, so a long transcript cannot crowd out the schema.
const maxRepairAnswer = 16 << 10

// repairPrompt asks a fresh turn to reshape the earlier answer, or to finish the task when that answer has no report.
func repairPrompt(task, answer string, err error, schema []byte) string {
	if lacksReport(answer, schema) {
		return task + "\n\nAn earlier turn on this task ended without its report. Anything it changed is still in place: " +
			"check that, finish what is missing, and end with one JSON object that matches this schema, filled in with " +
			"your result:\n" + textx.SchemaShape(schema)
	}
	if len(answer) > maxRepairAnswer {
		answer = answer[len(answer)-maxRepairAnswer:]
	}
	return "Your previous answer to a task is quoted below. Its final JSON object does not match the required " +
		"schema. Do not redo the task or change any file: return the same report as one JSON object that matches " +
		"the schema, moving anything the schema has no field for into summary or unfixed. The summary holds the " +
		"report's own findings, numbers and file:line citations, never a note about this reformatting.\nValidation error: " +
		err.Error() + "\nRequired schema: " + string(schema) + "\nPrevious answer:\n" + answer
}

// lacksReport reports an empty answer, or one with other JSON and no required key of schema; prose can be reshaped.
func lacksReport(answer string, schema []byte) bool {
	var s struct {
		Required []string `json:"required"`
	}
	if strings.TrimSpace(answer) == "" {
		return true
	}
	if !strings.Contains(answer, "{") || json.Unmarshal(schema, &s) != nil || len(s.Required) == 0 {
		return false
	}
	return !slices.ContainsFunc(s.Required, func(key string) bool { return strings.Contains(answer, `"`+key+`"`) })
}

// lastLines joins the last n lines of text into one.
func lastLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	return strings.Join(strings.Fields(strings.Join(lines[max(0, len(lines)-n):], " ")), " ")
}

func failSchema(out hopOutcome, err error) hopOutcome {
	out.try.Status = status.DispatchFailed
	out.try.ErrorKind = status.ErrSchema
	out.try.Error = err.Error()
	if said := strings.TrimSpace(out.answer); said != "" {
		out.try.Error += "; it ended with: " + textx.Truncate(lastLines(said, 3), 240)
	}
	out.partial = out.answer
	out.answer = ""
	return out
}
