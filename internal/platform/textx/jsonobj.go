package textx

import (
	"encoding/json"
	"errors"
	"strings"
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
