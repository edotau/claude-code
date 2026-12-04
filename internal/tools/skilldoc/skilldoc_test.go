package skilldoc

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const skillFront = "---\nname: fixture\ndescription: Use for parser checks.\nschema: 1\n---\n"

func TestParseFrontmatter(t *testing.T) {
	for _, paths := range []string{"'internal/**, scripts/**'", "[internal/**, scripts/**]"} {
		t.Run(paths, func(t *testing.T) {
			src := "---\nname: fixture\ndescription: Use for parser checks.\nschema: 1\n" +
				"metadata:\n  scope: harness\n  paths: " + paths + "\n  version: '2'\n" +
				"foreign-key: preserved-by-vendor\n---\n## Instructions\nRead the input.\n"
			doc := Parse("fixture", []byte(src))
			front := doc.Front
			if front.Name != "fixture" || front.Description != "Use for parser checks." || front.Schema != 1 {
				t.Fatalf("frontmatter = %+v", front)
			}
			want := Metadata{Scope: "harness", Paths: StringList{"internal/**", "scripts/**"}, Version: "2"}
			if !reflect.DeepEqual(front.Metadata, want) {
				t.Fatalf("metadata = %+v; want %+v", front.Metadata, want)
			}
			if doc.Kind != KindProse || len(doc.Sections) != 1 || doc.Sections[0].Body != "Read the input." {
				t.Fatalf("body parsed incorrectly: %+v", doc)
			}
			if findings := doc.Validate(); len(findings) != 0 {
				t.Fatalf("valid frontmatter: %+v", findings)
			}
		})
	}
}

func TestTypedStageDependencies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		needs string
		bad   bool
	}{
		{"missing dependency", "absent", true},
		{"self cycle", "second", true},
		{"valid dependency", "first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := skillFront + stageBlock("first", "") + stageBlock("second", "needs: ["+tc.needs+"]\n")
			doc := Parse("fixture", []byte(src))
			if doc.Kind != KindWorkflow || len(doc.Stages) != 2 || len(doc.Problems) != 0 {
				t.Fatalf("typed stages did not parse: %+v", doc)
			}
			second := doc.StageByRef("second")
			if second == nil || !reflect.DeepEqual(second.Needs, []string{tc.needs}) {
				t.Fatalf("needs did not parse: %+v", second)
			}
			findings := doc.Validate()
			if !tc.bad {
				if len(findings) != 0 {
					t.Fatalf("valid DAG: %+v", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Rule != "stage-ref" || findings[0].Level != LevelHigh ||
				findings[0].Line != second.Line || !strings.Contains(findings[0].Msg, tc.needs) {
				t.Fatalf("missing dependency finding: %+v", findings)
			}
		})
	}
}

func TestTypedStageRejectsUnknownFields(t *testing.T) {
	doc := Parse("fixture", []byte(skillFront+stageBlock("first", "needz: [absent]\n")))
	if len(doc.Problems) != 1 || doc.Problems[0].Rule != "stage-block" || doc.Problems[0].Level != LevelHigh {
		t.Fatalf("unknown stage field must not silently erase dependencies: %+v", doc.Problems)
	}
	if len(doc.Stages) != 0 {
		t.Fatal("malformed stage must not become executable")
	}
}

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

func stageBlock(key, extra string) string {
	return "### Step " + key + ": Run\n```yaml\nkey: " + key + "\nkind: builtin\nuse: fixture\n" + extra + "```\n"
}
