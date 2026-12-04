package instruction

import (
	"fmt"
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
	var parts []string
	for _, hit := range hits {
		header := fmt.Sprintf("[%s § %s] (%s)\n", hit.Section.Source, hit.Section.Title, hit.Reason)
		sepBytes := 0
		if len(parts) > 0 {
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
		hit.Rank = len(parts) + 1
		parts = append(parts, header+body)
		result.Hits = append(result.Hits, hit)
		remaining -= sepBytes + len(header) + len(body)
	}
	if len(parts) > 0 {
		result.Block = blockOpen + strings.Join(parts, separator) + blockClose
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
