package quality

import (
	"context"

	"github.com/edotau/claude-code/internal/tools/analyze"
)

const maxLines = 10

// lint reports at most maxLines findings for one edited file using the shared multi-language repo linter.
func (h *handler) lint(ctx context.Context, session, file string) []string {
	findings := analyze.LintFiles(ctx, []string{file})
	var lines []string
	for _, f := range findings {
		if f.Rule == "mdsmith-unavailable" {
			lines = append(lines, noteLines(h.missing(session, "mdsmith"))...)
			continue
		}
		lines = append(lines, analyze.FormatFindingLine(f))
		if len(lines) >= maxLines {
			break
		}
	}
	return lines
}

func noteLines(note string) []string {
	if note == "" {
		return nil
	}
	return []string{note}
}
