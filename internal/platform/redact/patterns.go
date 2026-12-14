package redact

import (
	"bytes"
	"regexp"
	"sort"
	"strings"
	"unsafe"
)

const replacement = "[REDACTED]"

var tokenPrefixes = []string{"cct_", "cck_", "ccp_", "ccd_", "sk-ant-", "dapi", "ghp_", "gho_", "github_pat_"}

const signedPrefix = "cct_"

// maxPEMLabel bounds a PEM label so a streaming writer can hold an unfinished delimiter in constant memory.
const maxPEMLabel = 64

var pemBeginPattern = regexp.MustCompile(`-----BEGIN (?:[^\r\n]{0,64} )?PRIVATE KEY-----`)
var pemEndPattern = regexp.MustCompile(`-----END (?:[^\r\n]{0,64} )?PRIVATE KEY-----`)

// Scrubber is immutable after construction; its zero value still applies all built-in patterns.
type Scrubber struct {
	values []string
}

type matchSpan struct {
	start int
	end   int
}

// NewScrubber masks every non-empty registered value, however short: the caller named it as a secret.
func NewScrubber(values ...string) *Scrubber {
	unique := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			unique[value] = struct{}{}
		}
	}
	s := &Scrubber{values: make([]string, 0, len(unique))}
	for value := range unique {
		s.values = append(s.values, value)
	}
	sort.Slice(s.values, func(i, j int) bool {
		if len(s.values[i]) != len(s.values[j]) {
			return len(s.values[i]) > len(s.values[j])
		}
		return s.values[i] < s.values[j]
	})
	return s
}

// WithValues owns a fresh slice so readers of either scrubber never observe a mutation.
func (s *Scrubber) WithValues(vals []string) *Scrubber {
	values := make([]string, 0, len(vals))
	if s != nil {
		values = append(values, s.values...)
	}
	return NewScrubber(append(values, vals...)...)
}

func (s *Scrubber) String(in string) string {
	return replaceSpans(in, s.spans(in, false))
}

// Scrub masks in and returns the replacement text with its match count in one scan.
func (s *Scrubber) Scrub(in string) (string, int) {
	spans := s.spans(in, false)
	if len(spans) == 0 {
		return in, 0
	}
	return replaceSpans(in, spans), len(spans)
}

func (s *Scrubber) Bytes(in []byte) []byte {
	if len(in) == 0 {
		return bytes.Clone(in)
	}
	view := unsafe.String(unsafe.SliceData(in), len(in))
	spans := s.spans(view, false)
	if len(spans) == 0 {
		return bytes.Clone(in)
	}
	return replaceSpansBytes(in, spans)
}

// Overlapping matches count once, exactly as they do in the rendered output.
func (s *Scrubber) MatchCount(in string) int {
	return len(s.spans(in, false))
}

func (s *Scrubber) spans(in string, includeOpenPEM bool) []matchSpan {
	return s.spansWithTokens(in, includeOpenPEM, tokenMatches(in))
}

func tokenMatches(in string) [][]int {
	if !hasAnyTokenPrefix(in) {
		return nil
	}
	var matches [][]int
	for offset := 0; offset < len(in); {
		i := strings.IndexAny(in[offset:], "csgd")
		if i < 0 {
			break
		}
		start, prefix := offset+i, ""
		for _, candidate := range tokenPrefixes {
			if strings.HasPrefix(in[start:], candidate) {
				prefix = candidate
				break
			}
		}
		if prefix == "" {
			offset = start + 1
			continue
		}
		end := start + len(prefix)
		for end < len(in) && isTokenByte(in[end]) {
			end++
		}
		// A session token is cct_<claims>.<hmac>; the separator and signature are part of the secret.
		if prefix == signedPrefix && end+1 < len(in) && in[end] == '.' && isTokenByte(in[end+1]) {
			end++
			for end < len(in) && isTokenByte(in[end]) {
				end++
			}
		}
		matches = append(matches, []int{start, end})
		offset = end
	}
	return matches
}

func (s *Scrubber) spansWithTokens(in string, includeOpenPEM bool, tokens [][]int) []matchSpan {
	var spans []matchSpan
	if strings.Contains(in, pemBeginMarker) {
		spans = pemSpans(in, includeOpenPEM)
	}
	for _, pair := range tokens {
		if pair[0] < len(in) {
			spans = append(spans, matchSpan{pair[0], min(pair[1], len(in))})
		}
	}
	if s != nil {
		for _, value := range s.values {
			spans = appendLiteralSpans(spans, in, value)
		}
	}
	if len(spans) <= 1 {
		return spans
	}
	return mergeSpans(spans)
}

func hasAnyTokenPrefix(in string) bool {
	for off := 0; off < len(in); {
		i := strings.IndexByte(in[off:], '_')
		if i < 0 {
			break
		}
		pos := off + i
		if pos >= 3 {
			switch in[pos-3 : pos] {
			case "cct", "cck", "ccp", "ccd", "ghp", "gho":
				return true
			case "pat":
				if strings.HasSuffix(in[:pos], "github_pat") {
					return true
				}
			}
		}
		// Checking bytes before each underscore also finds overlapping runs such as "ccct_".
		off = pos + 1
	}
	return strings.Contains(in, "sk-ant-") || strings.Contains(in, "dapi")
}

func appendLiteralSpans(spans []matchSpan, in, value string) []matchSpan {
	for offset := 0; offset < len(in); {
		index := strings.Index(in[offset:], value)
		if index < 0 {
			break
		}
		start := offset + index
		spans = append(spans, matchSpan{start, start + len(value)})
		// Searching one byte later also masks tails of overlapping registered literals.
		offset = start + 1
	}
	return spans
}

func pemSpans(in string, includeOpen bool) []matchSpan {
	var spans []matchSpan
	for offset := 0; offset < len(in); {
		begin := pemBeginPattern.FindStringIndex(in[offset:])
		if begin == nil {
			break
		}
		start, body := offset+begin[0], offset+begin[1]
		end := pemEndPattern.FindStringIndex(in[body:])
		if end == nil {
			if includeOpen {
				spans = append(spans, matchSpan{start, len(in)})
			}
			break
		}
		offset = body + end[1]
		spans = append(spans, matchSpan{start, offset})
	}
	return spans
}

func mergeSpans(spans []matchSpan) []matchSpan {
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start == spans[j].start {
			return spans[i].end > spans[j].end
		}
		return spans[i].start < spans[j].start
	})
	merged := spans[:0]
	for _, span := range spans {
		last := len(merged) - 1
		if last >= 0 && span.start < merged[last].end {
			merged[last].end = max(merged[last].end, span.end)
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

func replacedLength(inLen int, spans []matchSpan) int {
	outLen := inLen
	for _, span := range spans {
		outLen += len(replacement) - (span.end - span.start)
	}
	return max(outLen, 0)
}

func replaceSpans(in string, spans []matchSpan) string {
	if len(spans) == 0 {
		return in
	}
	var out strings.Builder
	out.Grow(replacedLength(len(in), spans))
	end := 0
	for _, span := range spans {
		out.WriteString(in[end:span.start])
		out.WriteString(replacement)
		end = span.end
	}
	out.WriteString(in[end:])
	return out.String()
}

func replaceSpansBytes(in []byte, spans []matchSpan) []byte {
	out := make([]byte, 0, replacedLength(len(in), spans))
	end := 0
	for _, span := range spans {
		out = append(out, in[end:span.start]...)
		out = append(out, replacement...)
		end = span.end
	}
	return append(out, in[end:]...)
}
