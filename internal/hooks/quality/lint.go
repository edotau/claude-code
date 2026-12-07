package quality

import "github.com/edotau/claude-code/internal/tools/analyze"

const maxLines = 10

// formatFindings converts shared analyzer findings into at most maxLines hook notes.
func (h *handler) formatFindings(session string, findings []analyze.Finding) []string {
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
