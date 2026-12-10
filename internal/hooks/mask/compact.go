package mask

import (
	"fmt"
	"maps"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

const (
	defaultCompactMaxLines = 80
	defaultCompactMaxBytes = 6144
	compactHeadLines       = 30
	compactTailLines       = 25
	compactMaxDiagLines    = 25
)

// compactVerboseOutput trims oversized repetitive Bash output when the output_compact reducer is enabled.
func compactVerboseOutput(in event.HookInput, out any, maxLines, maxBytes int) (any, bool) {
	if (in.Event != "" && in.Event != event.PostToolUse) || !in.IsBash() || out == nil {
		return out, false
	}
	if maxLines <= 0 {
		maxLines = defaultCompactMaxLines
	}
	if maxBytes <= 0 {
		maxBytes = defaultCompactMaxBytes
	}
	switch v := out.(type) {
	case string:
		return compactText(v, maxLines, maxBytes)
	case []byte:
		compacted, changed := compactText(string(v), maxLines, maxBytes)
		if !changed {
			return out, false
		}
		return compacted, true
	case map[string]any:
		return compactMap(v, maxLines, maxBytes)
	default:
		return out, false
	}
}

func compactMap(in map[string]any, maxLines, maxBytes int) (map[string]any, bool) {
	var cloned map[string]any
	for _, key := range []string{"stdout", "stderr", "output", "content"} {
		text, ok := in[key].(string)
		if !ok || text == "" {
			continue
		}
		compacted, changed := compactText(text, maxLines, maxBytes)
		if !changed {
			continue
		}
		if cloned == nil {
			cloned = maps.Clone(in)
		}
		cloned[key] = compacted
	}
	if cloned == nil {
		return in, false
	}
	return cloned, true
}

func compactText(text string, maxLines, maxBytes int) (string, bool) {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines && len(text) <= maxBytes {
		return text, false
	}
	filtered, droppedPass := dropPassingNoise(lines)
	if len(filtered) <= maxLines && joinedLen(filtered) <= maxBytes {
		note := fmt.Sprintf("[reducers: compacted %d passing test/progress lines (%d -> %d bytes)]",
			droppedPass, len(text), joinedLen(filtered))
		return strings.Join(append(filtered, note), "\n"), true
	}
	headN := min(compactHeadLines, len(filtered))
	tailStart := max(headN, len(filtered)-compactTailLines)
	diags := collectDiagnosticLines(filtered[headN:tailStart], compactMaxDiagLines)
	omitted := (tailStart - headN) - len(diags) + droppedPass
	out := make([]string, 0, headN+len(diags)+(len(filtered)-tailStart)+2)
	out = append(out, filtered[:headN]...)
	if omitted > 0 {
		out = append(out, fmt.Sprintf("[reducers: compacted %d middle/passing lines (%d bytes total)]", omitted, len(text)))
	}
	out = append(out, diags...)
	out = append(out, filtered[tailStart:]...)
	res := strings.Join(out, "\n")
	if len(res) >= len(text) {
		return text, false
	}
	return res, true
}

func dropPassingNoise(lines []string) ([]string, int) {
	kept := make([]string, 0, len(lines))
	dropped := 0
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "=== RUN ") ||
			strings.HasPrefix(trim, "=== PAUSE ") ||
			strings.HasPrefix(trim, "=== CONT ") ||
			strings.HasPrefix(trim, "--- PASS:") {
			dropped++
			continue
		}
		kept = append(kept, line)
	}
	return kept, dropped
}

func collectDiagnosticLines(middle []string, limit int) []string {
	var out []string
	for _, line := range middle {
		low := strings.ToLower(line)
		if strings.Contains(low, "fail") ||
			strings.Contains(low, "error") ||
			strings.Contains(low, "panic") ||
			strings.Contains(low, "fatal") ||
			strings.Contains(low, "warn") {
			out = append(out, line)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func joinedLen(lines []string) int {
	total := max(0, len(lines)-1)
	for _, l := range lines {
		total += len(l)
	}
	return total
}
