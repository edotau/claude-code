package shared

import (
	"bytes"
	"encoding/json"
)

// ScanTopLevel walks top-level fields of a JSON object without allocating maps or decoding nested arrays/objects.
func ScanTopLevel(body []byte, visit func(keyRaw, valRaw []byte, valStart, valEnd int) bool) bool {
	i := skipJSONWS(body, 0)
	if i >= len(body) || body[i] != '{' {
		return false
	}
	i = skipJSONWS(body, i+1)
	if i < len(body) && body[i] == '}' {
		return skipJSONWS(body, i+1) == len(body)
	}
	for {
		if i >= len(body) || body[i] != '"' {
			return false
		}
		kEnd := scanJSONStringEnd(body, i)
		if kEnd < 0 {
			return false
		}
		keyRaw := body[i:kEnd]
		i = skipJSONWS(body, kEnd)
		if i >= len(body) || body[i] != ':' {
			return false
		}
		vStart := skipJSONWS(body, i+1)
		if vStart >= len(body) {
			return false
		}
		vEnd := skipJSONValue(body, vStart)
		if vEnd < 0 {
			return false
		}
		if !visit(keyRaw, body[vStart:vEnd], vStart, vEnd) {
			return true
		}
		i = skipJSONWS(body, vEnd)
		if i >= len(body) {
			return false
		}
		if body[i] == '}' {
			return skipJSONWS(body, i+1) == len(body)
		}
		if body[i] != ',' {
			return false
		}
		i = skipJSONWS(body, i+1)
	}
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONStringEnd(b []byte, i int) int {
	j := i + 1
	for j < len(b) {
		rel := bytes.IndexByte(b[j:], '"')
		if rel < 0 {
			return -1
		}
		q := j + rel
		bs := 0
		for k := q - 1; k > i && b[k] == '\\'; k-- {
			bs++
		}
		if bs%2 == 0 {
			return q + 1
		}
		j = q + 1
	}
	return -1
}

func skipJSONValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return scanJSONStringEnd(b, i)
	case '{', '[':
		return skipJSONComposite(b, i)
	default:
		j := i
		for j < len(b) {
			switch b[j] {
			case ' ', '\t', '\n', '\r', ',', '}', ']':
				return j
			}
			j++
		}
		return j
	}
}

func skipJSONComposite(b []byte, i int) int {
	var stack [64]byte
	depth := 1
	stack[0] = b[i]
	var extra []byte
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '"':
			end := scanJSONStringEnd(b, j)
			if end < 0 {
				return -1
			}
			j = end - 1
		case '{', '[':
			if depth < len(stack) {
				stack[depth] = b[j]
			} else {
				extra = append(extra, b[j])
			}
			depth++
		case '}', ']':
			open := byte('{')
			if b[j] == ']' {
				open = '['
			}
			depth--
			var top byte
			if depth < len(stack) {
				top = stack[depth]
			} else {
				top = extra[len(extra)-1]
				extra = extra[:len(extra)-1]
			}
			if top != open {
				return -1
			}
			if depth == 0 {
				return j + 1
			}
		}
	}
	return -1
}

// KeyEquals compares a quoted JSON key token against want without heap allocation on unescaped keys.
func KeyEquals(keyRaw []byte, want string) bool {
	if len(keyRaw) < 2 || keyRaw[0] != '"' || keyRaw[len(keyRaw)-1] != '"' {
		return false
	}
	inner := keyRaw[1 : len(keyRaw)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return string(inner) == want
	}
	var decoded string
	return json.Unmarshal(keyRaw, &decoded) == nil && decoded == want
}

// UnquoteJSONString decodes a quoted JSON string token, avoiding json.Unmarshal when no backslash is present.
func UnquoteJSONString(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return string(inner), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// TopLevelRaw returns the first top-level raw JSON value matching key without allocating a map.
func TopLevelRaw(body []byte, key string) ([]byte, bool) {
	var found []byte
	var hit bool
	_ = ScanTopLevel(body, func(k, v []byte, _, _ int) bool {
		if KeyEquals(k, key) {
			found, hit = v, true
			return false
		}
		return true
	})
	return found, hit
}

// HasAnyTopLevel reports whether body is a top-level JSON object containing at least one of keys.
func HasAnyTopLevel(body []byte, keys ...string) bool {
	hit := false
	ok := ScanTopLevel(body, func(k, _ []byte, _, _ int) bool {
		for _, want := range keys {
			if KeyEquals(k, want) {
				hit = true
				return false
			}
		}
		return true
	})
	if !ok {
		return true // malformed or non-object: let caller's existing unmarshal path decide
	}
	return hit
}

// PeekModelStream extracts top-level "model" and "stream" fields without decoding nested request arrays.
func PeekModelStream(body []byte) (string, bool) {
	var model string
	var stream, sawModel, sawStream bool
	_ = ScanTopLevel(body, func(k, v []byte, _, _ int) bool {
		switch {
		case !sawModel && KeyEquals(k, "model"):
			if s, ok := UnquoteJSONString(v); ok {
				model, sawModel = s, true
			}
		case !sawStream && KeyEquals(k, "stream"):
			if bytes.Equal(v, []byte("true")) {
				stream, sawStream = true, true
			} else if bytes.Equal(v, []byte("false")) {
				stream, sawStream = false, true
			}
		}
		return !(sawModel && sawStream)
	})
	if sawModel || sawStream {
		return model, stream
	}
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &peek)
	return peek.Model, peek.Stream
}

// WithTopLevelModel splices a new top-level "model" string in place when it differs, avoiding full-body re-marshaling.
func WithTopLevelModel(body []byte, model string) []byte {
	if model == "" {
		return body
	}
	var count, vStart, vEnd int
	var valRaw []byte
	ok := ScanTopLevel(body, func(k, v []byte, start, end int) bool {
		if KeyEquals(k, "model") {
			count++
			valRaw, vStart, vEnd = v, start, end
		}
		return true
	})
	if ok && count == 1 {
		if asked, isStr := UnquoteJSONString(valRaw); isStr {
			if asked == model {
				return body
			}
			enc, err := json.Marshal(model)
			if err != nil {
				return body
			}
			out := make([]byte, 0, len(body)-(vEnd-vStart)+len(enc))
			out = append(out, body[:vStart]...)
			out = append(out, enc...)
			out = append(out, body[vEnd:]...)
			return out
		}
	}
	return withModelFallback(body, model)
}

func withModelFallback(body []byte, model string) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	var asked string
	if json.Unmarshal(doc["model"], &asked) == nil && asked == model {
		return body
	}
	enc, err := json.Marshal(model)
	if err != nil {
		return body
	}
	doc["model"] = enc
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}
