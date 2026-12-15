package workflow

import (
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// CompileProgram finalizes a Go-authored workflow Doc by compiling every stage's when expression and validating it.
func CompileProgram(doc *skilldoc.Doc) (*skilldoc.Doc, error) {
	if doc == nil {
		return nil, fmt.Errorf("workflow: nil program document")
	}
	doc.Kind = skilldoc.KindWorkflow
	if doc.Front.Name == "" {
		doc.Front.Name = doc.Name
	}
	if doc.Front.Schema == 0 {
		doc.Front.Schema = 1
	}
	if err := compileStageWhens(doc.Stages); err != nil {
		return nil, err
	}
	if findings := doc.Validate(); len(findings) > 0 {
		messages := make([]string, len(findings))
		for i, finding := range findings {
			messages[i] = finding.Msg
		}
		return nil, fmt.Errorf("workflow program %q invalid: %s", doc.Name, strings.Join(messages, "; "))
	}
	return doc, nil
}

// MustCompileProgram compiles a built-in Go workflow program and panics only on a programmer error in its definition.
func MustCompileProgram(doc *skilldoc.Doc) *skilldoc.Doc {
	compiled, err := CompileProgram(doc)
	if err != nil {
		panic(err)
	}
	return compiled
}

func compileStageWhens(stages []skilldoc.Stage) error {
	for i := range stages {
		if strings.TrimSpace(stages[i].When) != "" {
			w, err := skilldoc.ParseWhen(stages[i].When)
			if err != nil {
				return fmt.Errorf("workflow stage %q when: %w", stages[i].Key, err)
			}
			stages[i].Cond = &w
		}
		if err := compileStageWhens(stages[i].Steps); err != nil {
			return err
		}
	}
	return nil
}

// SchemaFields builds an inline skilldoc.SchemaRef from a field-to-type map.
func SchemaFields(fields map[string]string) skilldoc.SchemaRef {
	return skilldoc.SchemaRef{Fields: fields}
}

// IntPtr returns a pointer to n for optional scenario assertions such as MinItems.
func IntPtr(n int) *int {
	return &n
}

// CorePrograms returns the built-in Go workflow programs defined directly in package workflow.
func CorePrograms() []*skilldoc.Doc {
	return []*skilldoc.Doc{
		BenchmarkProgram(),
		DocSweepProgram(),
		ValidateProgram(),
	}
}

// FindProgram resolves name against extra Go programs first, then CorePrograms.
func FindProgram(name string, extra ...*skilldoc.Doc) (*skilldoc.Doc, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, false
	}
	for _, doc := range extra {
		if doc != nil && doc.Name == trimmed {
			return doc, true
		}
	}
	for _, doc := range CorePrograms() {
		if doc != nil && doc.Name == trimmed {
			return doc, true
		}
	}
	return nil, false
}
