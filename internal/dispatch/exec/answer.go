package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// DecodeJSONObject extracts the trailing JSON object from answer, stripping a closing code fence if present.
func DecodeJSONObject(answer string) (json.RawMessage, error) {
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(answer), "```"))
	scan := braceScan{start: -1}
	for i := range len(text) {
		if !scan.step(text[i], i) {
			continue
		}
		chunk := []byte(text[scan.start : i+1])
		if json.Valid(chunk) && strings.TrimSpace(text[i+1:]) == "" {
			return json.RawMessage(chunk), nil
		}
	}
	return nil, errors.New("no trailing JSON object in answer")
}

type braceScan struct {
	start, depth    int
	quoted, escaped bool
}

func (s *braceScan) step(c byte, at int) bool {
	if s.quoted {
		if s.escaped {
			s.escaped = false
			return false
		}
		switch c {
		case '\\':
			s.escaped = true
		case '"':
			s.quoted = false
		}
		return false
	}
	switch c {
	case '"':
		s.quoted = s.depth > 0
	case '{':
		if s.depth == 0 {
			s.start = at
		}
		s.depth++
	case '}':
		if s.depth > 0 {
			s.depth--
			return s.depth == 0
		}
	}
	return false
}

// ValidateAnswer extracts answer's trailing JSON object, validates it against schema when non-empty, and decodes
// Handback when the object carries a valid hand-back status.
func ValidateAnswer(answer string, schema []byte) (json.RawMessage, *subagents.Handback, error) {
	raw, err := DecodeJSONObject(answer)
	if err != nil {
		return nil, nil, err
	}
	if len(schema) > 0 {
		if err := checkSchema(raw, schema); err != nil {
			return nil, nil, err
		}
	}
	return raw, parseHandback(raw), nil
}

func checkSchema(raw, schemaBytes []byte) error {
	var s jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &s); err != nil {
		return fmt.Errorf("parse output schema: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return fmt.Errorf("resolve output schema: %w", err)
	}
	var inst any
	if err := json.Unmarshal(raw, &inst); err != nil {
		return fmt.Errorf("decode structured JSON: %w", err)
	}
	if err := resolved.Validate(inst); err != nil {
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
	if out.try.Status != status.DispatchOK {
		return out, tries
	}
	if len(r.spec.OutputSchema) == 0 {
		if raw, err := DecodeJSONObject(out.answer); err == nil {
			out.handback = parseHandback(raw)
		}
		return out, tries
	}
	raw, hb, err := ValidateAnswer(out.answer, r.spec.OutputSchema)
	if err == nil {
		out.structured, out.handback = raw, hb
		return out, tries
	}
	return r.repairAnswer(ctx, out, tries, err)
}

func (r *dispatchRun) repairAnswer(ctx context.Context, out hopOutcome, tries []HopTry, firstErr error) (hopOutcome, []HopTry) {
	if ctx.Err() != nil {
		return failSchema(out, firstErr), tries
	}
	prevPrompt := r.spec.Prompt
	r.spec.Prompt = prevPrompt + "\n\nRepair the JSON output only so it matches the required schema. Validation error: " + firstErr.Error()
	repaired := r.hop(ctx, len(tries)+1, out.try.Route)
	r.spec.Prompt = prevPrompt
	repaired.try.Usage = repaired.usage
	tries = append(tries, repaired.try)
	if repaired.try.Status != status.DispatchOK {
		return repaired, tries
	}
	raw, hb, err := ValidateAnswer(repaired.answer, r.spec.OutputSchema)
	if err != nil {
		return failSchema(repaired, err), tries
	}
	repaired.structured, repaired.handback = raw, hb
	return repaired, tries
}

func failSchema(out hopOutcome, err error) hopOutcome {
	out.try.Status = status.DispatchFailed
	out.try.ErrorKind = status.ErrSchema
	out.try.Error = err.Error()
	out.partial = out.answer
	out.answer = ""
	return out
}
