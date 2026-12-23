//go:build regression

package workflow

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func TestFirstErrorIsStableRegression(t *testing.T) {
	doc := &skilldoc.Doc{Name: "d"}
	doc.Front.Inputs = map[string]skilldoc.InputSpec{"a": {Required: true}, "b": {Required: true}, "c": {Required: true}}
	dag := &OrderDAG{deps: map[ids.OrderKey][]ids.OrderKey{"a": {"x"}, "b": {"y"}, "c": {"z"}}}
	stage := skilldoc.Stage{Key: "s", InputFrom: map[string]string{"a": "a.x", "b": "b.x", "c": "c.x"}}
	cases := []struct {
		name, want string
		call       func() error
	}{
		{"workflow input", "workflow d: missing input a", func() error { _, err := workflowInputs(doc, nil); return err }},
		{"stage input", "stage s: missing input a.x", func() error { _, err := (&execution{}).stageInput(stage); return err }},
		{"order dependency", `order a: unknown dependency "x"`, dag.validateRefs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 100 {
				if err := tc.call(); err == nil || err.Error() != tc.want {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
			}
		})
	}
}
