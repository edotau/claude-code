package instruction

import (
	"strings"
	"unicode/utf8"
)

const (
	blockOpen  = "<system-guidance>\n"
	blockClose = "\n</system-guidance>"
	separator  = "\n\n---\n\n"
)

// The envelope, citations and separators share the same byte budget as the bodies.
func pack(hits []Hit, budget Budget) Result {
	result := Result{Budget: budget}
	remaining := budget.Bytes - len(blockOpen) - len(blockClose)
	result.Hits = make([]Hit, 0, len(hits))
	var block strings.Builder
	for _, hit := range hits {
		header := "[" + string(hit.Section.Source) + " § " + hit.Section.Title + "] (" + hit.Reason + ")\n"
		sepBytes := 0
		if len(result.Hits) > 0 {
			sepBytes = len(separator)
		}
		room := remaining - sepBytes - len(header)
		if room <= 0 {
			continue
		}
		body := bytePrefix(hit.Section.Body, room)
		if body == "" {
			continue
		}
		hit.Cut = len(body) < len(hit.Section.Body)
		hit.Section.Body = body
		hit.Rank = len(result.Hits) + 1
		if len(result.Hits) == 0 {
			block.WriteString(blockOpen)
		} else {
			block.WriteString(separator)
		}
		block.WriteString(header)
		block.WriteString(body)
		result.Hits = append(result.Hits, hit)
		remaining -= sepBytes + len(header) + len(body)
	}
	if len(result.Hits) > 0 {
		block.WriteString(blockClose)
		result.Block = block.String()
		result.UsedBytes = len(result.Block)
	}
	return result
}

func bytePrefix(s string, size int) string {
	if len(s) <= size {
		return s
	}
	for size > 0 && !utf8.RuneStart(s[size]) {
		size--
	}
	return s[:size]
}
