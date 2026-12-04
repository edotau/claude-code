package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

const maxPromptDetail = 5

// Prompts reports skill document shape findings for every skills/<name>/SKILL.md under skillsDir.
func Prompts(skillsDir string) Check {
	return NewCheck("prompts", "prompts", func(ctx context.Context) []Finding {
		entries, err := os.ReadDir(skillsDir)
		if err != nil {
			return []Finding{finding(StatusSkip, "skills directory not readable: "+skillsDir, err.Error(), "")}
		}
		var out []Finding
		docs := 0
		for _, e := range entries {
			if ctx.Err() != nil {
				break
			}
			dir := filepath.Join(skillsDir, e.Name())
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
				continue
			}
			docs++
			out = append(out, skillFinding(dir)...)
		}
		return append([]Finding{finding(StatusOK, fmt.Sprintf("%d skill documents checked", docs), "", "")}, out...)
	})
}

func skillFinding(dir string) []Finding {
	doc, err := skilldoc.ParseDir(dir)
	if err != nil {
		return []Finding{finding(StatusFail, "skill unreadable: "+dir, err.Error(), "")}
	}
	problems := doc.Validate()
	if len(problems) == 0 {
		return nil
	}
	st, lines := StatusWarn, make([]string, 0, maxPromptDetail)
	for _, p := range problems {
		if p.Level == skilldoc.LevelHigh {
			st = StatusFail
		}
		if len(lines) < maxPromptDetail {
			lines = append(lines, fmt.Sprintf("%s:%d %s %s", p.Rule, p.Line, p.Level, p.Msg))
		}
	}
	return []Finding{finding(st, fmt.Sprintf("%s: %d problems", doc.Name, len(problems)), strings.Join(lines, "\n"), "")}
}
