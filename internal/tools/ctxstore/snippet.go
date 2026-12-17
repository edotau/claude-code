package ctxstore

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const defaultSnippetBytes = 2048

// GenerateSnippet returns body intact when <= maxBytes, else expands a line-aligned window around the densest match.
func GenerateSnippet(body string, queries []string, contextLabel string, startLine, maxBytes int) string {
	if body == "" {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = defaultSnippetBytes
	}
	if len(body) <= maxBytes {
		return body
	}
	lines := strings.Split(body, "\n")
	bestIdx := densestMatchLine(lines, queries)
	lo, hi := expandWindow(lines, bestIdx, max(256, maxBytes-192))
	var parts []string
	fromLine := max(1, startLine) + lo
	toLine := max(1, startLine) + hi
	ctxTag := ""
	if strings.TrimSpace(contextLabel) != "" {
		ctxTag = " [" + contextLabel + "]"
	}
	if lo > 0 {
		parts = append(parts, fmt.Sprintf("... [%d lines above omitted; L%d-L%d%s]", lo, fromLine, toLine, ctxTag))
	}
	window := strings.Join(lines[lo:hi+1], "\n")
	if len(window) > maxBytes {
		window = cutAround(window, lowerQueryTerms(queries), maxBytes)
	}
	parts = append(parts, window)
	if hi < len(lines)-1 {
		parts = append(parts, fmt.Sprintf("... [%d lines below omitted]", len(lines)-1-hi))
	}
	return strings.Join(parts, "\n")
}

// cutAround keeps limit bytes of one over-long line, starting a quarter of the way before its first matching term.
func cutAround(line string, terms []string, limit int) string {
	at, low := 0, strings.ToLower(line)
	for _, t := range terms {
		if i := strings.Index(low, t); i >= 0 {
			at = i
			break
		}
	}
	start := max(0, min(at-limit/4, len(line)-limit))
	return "..." + strings.ToValidUTF8(line[start:min(len(line), start+limit)], "") + "..."
}

func densestMatchLine(lines, queries []string) int {
	terms := lowerQueryTerms(queries)
	if len(terms) == 0 {
		return 0
	}
	bestIdx, bestHits := 0, 0
	for i, line := range lines {
		low := strings.ToLower(line)
		hits := 0
		for _, t := range terms {
			if strings.Contains(low, t) {
				hits++
			}
		}
		if hits > bestHits {
			bestHits, bestIdx = hits, i
		}
	}
	return bestIdx
}

func lowerQueryTerms(queries []string) []string {
	var out []string
	for _, q := range queries {
		q = strings.ToLower(strings.TrimSpace(q))
		if q == "" {
			continue
		}
		out = append(out, q)
		for tok := range strings.FieldsSeq(q) {
			if len(tok) >= 3 && tok != q {
				out = append(out, tok)
			}
		}
	}
	return out
}

func expandWindow(lines []string, center, budget int) (lo, hi int) {
	lo, hi = center, center
	used := len(lines[center]) + 1
	upOK, downOK := true, true
	for (upOK || downOK) && used < budget {
		if upOK && lo > 0 && used+len(lines[lo-1])+1 <= budget {
			lo--
			used += len(lines[lo]) + 1
		} else {
			upOK = false
		}
		if downOK && hi < len(lines)-1 && used+len(lines[hi+1])+1 <= budget {
			hi++
			used += len(lines[hi]) + 1
		} else {
			downOK = false
		}
	}
	return lo, hi
}

// CompactPreview keeps head, diagnostics, and tail within maxBytes and appends a ctx_search pointer.
func CompactPreview(full string, maxBytes int, indexedPath string) (preview string, truncated bool) {
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	if len(full) <= maxBytes {
		return full, false
	}
	footer := formatSpillFooter(len(full), 0, indexedPath)
	if len(footer) >= maxBytes {
		if indexedPath != "" {
			footer = indexedPath + " (ctx_search)"
		}
		return cutUTF8(footer, maxBytes), true
	}
	bodyBudget := maxBytes - len(footer)
	lines := strings.Split(full, "\n")
	if len(lines) <= 4 || bodyBudget < 128 {
		footer = formatSpillFooter(len(full), bodyBudget, indexedPath)
		return cutUTF8(full, min(bodyBudget, maxBytes-len(footer))) + footer, true
	}
	headBudget := bodyBudget * 35 / 100
	diagBudget := bodyBudget * 25 / 100
	tailBudget := bodyBudget - headBudget - diagBudget
	head, headEnd := takeHeadLines(lines, headBudget)
	tail, tailStart := takeTailLines(lines, headEnd, tailBudget)
	diags := takeDiagLines(lines[headEnd:tailStart], diagBudget)
	if len(diags) == 0 {
		tail, tailStart = takeTailLines(lines, headEnd, tailBudget+diagBudget)
	}
	omitted := max(0, (tailStart-headEnd)-len(diags))
	assembled := assemblePreview(head, diags, tail, omitted)
	if len(assembled) > bodyBudget {
		assembled = cutUTF8(assembled, bodyBudget)
	}
	footer = formatSpillFooter(len(full), len(assembled), indexedPath)
	return cutUTF8(assembled, maxBytes-len(footer)) + footer, true
}

func takeHeadLines(lines []string, budget int) ([]string, int) {
	used := 0
	for i, l := range lines {
		if used+len(l)+1 > budget && i > 0 {
			return lines[:i], i
		}
		used += len(l) + 1
	}
	return lines, len(lines)
}

func takeTailLines(lines []string, minIdx, budget int) ([]string, int) {
	used := 0
	start := len(lines)
	for i := len(lines) - 1; i >= minIdx; i-- {
		if used+len(lines[i])+1 > budget && start < len(lines) {
			break
		}
		used += len(lines[i]) + 1
		start = i
	}
	return lines[start:], start
}

func takeDiagLines(middle []string, budget int) []string {
	var out []string
	used := 0
	for _, line := range middle {
		if !isDiagnosticLine(line) {
			continue
		}
		if used+len(line)+1 > budget {
			break
		}
		out = append(out, line)
		used += len(line) + 1
	}
	return out
}

func isDiagnosticLine(line string) bool {
	low := strings.ToLower(line)
	for _, kw := range []string{"error", "fail", "panic", "fatal", "exception", "traceback", "caused by:"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func assemblePreview(head, diags, tail []string, omitted int) string {
	out := make([]string, 0, len(head)+len(diags)+len(tail)+2)
	out = append(out, head...)
	if omitted > 0 {
		out = append(out, fmt.Sprintf("... [%d middle lines omitted]", omitted))
	}
	out = append(out, diags...)
	out = append(out, tail...)
	return strings.Join(out, "\n")
}

func formatSpillFooter(rawBytes, keptBytes int, indexedPath string) string {
	saved := max(0, rawBytes-keptBytes)
	if strings.TrimSpace(indexedPath) == "" {
		return fmt.Sprintf("\n\n... [%s truncated to protect context window]", FormatBytes(int64(saved)))
	}
	return fmt.Sprintf(
		"\n\n... [%s kept out of context; full output indexed at %s — query with ctx_search(queries: [...], paths: [%q])]",
		FormatBytes(int64(saved)), indexedPath, indexedPath,
	)
}

func cutUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// FormatBytes renders a byte count in compact human units (B, KB, MB).
func FormatBytes(b int64) string {
	switch {
	case b < 1024:
		return fmt.Sprintf("%d B", b)
	case b < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024.0)
	default:
		return fmt.Sprintf("%.2f MB", float64(b)/(1024.0*1024.0))
	}
}
