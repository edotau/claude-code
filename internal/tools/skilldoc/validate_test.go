package skilldoc

import (
	"fmt"
	"strings"
	"testing"
)

func TestLineLimitExcludesTypedStageBlocks(t *testing.T) {
	for _, lines := range []int{maxLines, maxLines + 1} {
		t.Run(fmt.Sprint(lines), func(t *testing.T) {
			src := skillFront + strings.Repeat("prose\n", lines-strings.Count(skillFront, "\n")-1)
			doc := Parse("fixture", []byte(src))
			if doc.Lines != lines {
				t.Fatalf("Lines = %d; want %d", doc.Lines, lines)
			}
			findings := doc.Validate()
			if lines == maxLines {
				if len(findings) != 0 {
					t.Fatalf("at limit: %+v", findings)
				}
			} else if len(findings) != 1 || findings[0].Rule != "max-lines" || findings[0].Level != LevelLow {
				t.Fatalf("over limit: %+v", findings)
			}
		})
	}
	short := Parse("fixture", []byte(skillFront+stageBlock("first", "")))
	long := Parse("fixture", []byte(skillFront+stageBlock("first", strings.Repeat("# typed block comment\n", maxLines+1))))
	if short.Lines != long.Lines || len(long.Validate()) != 0 {
		t.Fatalf("stage YAML counted as prose: short=%d long=%d findings=%+v", short.Lines, long.Lines, long.Validate())
	}
}
