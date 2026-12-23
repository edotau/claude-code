package textx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
)

// answerTails are the closers a model may leave after its last JSON object: a code fence or a tool-call tag.
var answerTails = []string{"```", "</function>", "</tool_call>", "</tool_calls>"}

// DecodeJSONObject extracts the trailing JSON object from answer, past a closing code fence or tool-call tag.
func DecodeJSONObject(answer string) (json.RawMessage, error) {
	text := trimAnswerTail(answer)
	scan := braceScan{start: -1}
	for i := range len(text) {
		if !scan.step(text[i], i) || strings.TrimSpace(text[i+1:]) != "" {
			continue
		}
		chunk := []byte(text[scan.start : i+1])
		if json.Valid(chunk) {
			return json.RawMessage(chunk), nil
		}
		if fixed := escapeControls(chunk); json.Valid(fixed) {
			return json.RawMessage(fixed), nil
		}
	}
	return nil, errors.New("no trailing JSON object in answer")
}

// maxObjects bounds how many opening braces JSONObjects tries, since each unclosed one scans to the end.
const maxObjects = 512

// JSONObjects yields JSON objects in answer from the last one opened to the first, nested ones included.
func JSONObjects(answer string) iter.Seq[json.RawMessage] {
	return func(yield func(json.RawMessage) bool) {
		at := len(answer)
		for range maxObjects {
			if at = strings.LastIndexByte(answer[:at], '{'); at < 0 {
				return
			}
			if raw := objectAt(answer[at:]); raw != nil && !yield(raw) {
				return
			}
		}
	}
}

func objectAt(text string) json.RawMessage {
	scan := braceScan{start: -1}
	for i := range len(text) {
		if scan.step(text[i], i) {
			return callObject([]byte(text[:i+1]))
		}
	}
	return nil
}

func trimAnswerTail(answer string) string {
	text := strings.TrimSpace(answer)
	for {
		cut := text
		for _, tail := range answerTails {
			cut = strings.TrimSpace(strings.TrimSuffix(cut, tail))
		}
		if cut == text {
			return text
		}
		text = cut
	}
}

// escapeControls repairs JSON strings as models write them: raw tabs and newlines, and stray backslashes.
func escapeControls(raw []byte) []byte {
	out := make([]byte, 0, len(raw)+16)
	quoted, escaped := false, false
	for i, c := range raw {
		switch {
		case quoted && !escaped && c == '\\' && i+1 < len(raw) && strings.IndexByte(`"\/bfnrtu`, raw[i+1]) < 0:
			out = append(out, strayBackslash(raw[:i])...)
			continue
		case quoted && c < 0x20:
			out = fmt.Appendf(out, "\\u%04x", c)
			escaped = false
			continue
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		}
		out = append(out, c)
	}
	return out
}

// strayBackslash escapes a lone backslash, or reads one that opens an indented line as the tab its model meant.
func strayBackslash(before []byte) string {
	if bytes.HasSuffix(before, []byte(`\n`)) || bytes.HasSuffix(before, []byte(`\t`)) {
		return `\t`
	}
	return `\\`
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

// DecodeCall reads the last name(key=value, ...) call in answer as a JSON object, Llama 4's tool-call form.
func DecodeCall(answer, name string) json.RawMessage {
	at := strings.LastIndex(answer, name+"(")
	if at < 0 {
		return nil
	}
	body := answer[at+len(name)+1:]
	out := []byte{'{'}
	depth, key := 0, true
	scan := braceScan{depth: 1}
	for i := 0; i < len(body); i++ {
		c := body[i]
		wasQuoted := scan.quoted
		if scan.quoted || c == '"' {
			scan.step(c, i)
			out = append(out, c)
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth < 0 {
				return callObject(append(out, '}'))
			}
		case ',':
			key = key || depth == 0
		}
		if eq := strings.IndexByte(body[i:], '='); key && depth == 0 && !wasQuoted && isLetter(c) && eq > 0 {
			out = fmt.Appendf(out, "%q:", strings.TrimSpace(body[i:i+eq]))
			i, key = i+eq, false
			continue
		}
		out = append(out, c)
	}
	return nil
}

func callObject(raw []byte) json.RawMessage {
	if fixed := escapeControls(raw); json.Valid(fixed) {
		return fixed
	}
	return nil
}

func isLetter(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// DecodeStrictJSON decodes the one value in raw into dst, rejecting unknown fields and anything after the value.
func DecodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return errors.New("unexpected trailing JSON content")
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing JSON content: %w", err)
	}
	return nil
}
