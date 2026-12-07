package plan_test

import (
	"reflect"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/flow/plan"
)

func TestReadyFrontier(t *testing.T) {
	// Authored prerequisites use after/blocked_by; decisions use gates.
	src := taskBlock(`tasks:
  - {id: base, title: Base, status: done}
  - {id: client, title: Client, after: [base], gates: [D1]}
  - {id: ship, title: Ship, blocked_by: [client]}
  - {id: zeta, title: Independent Z}
  - {id: alpha, title: Independent A}
  - {id: held, title: Held, hold: owner}
  - {id: manual, title: Manual, manual: true}
  - {id: inline, title: Inline, inline: true}
  - {id: running, title: Running, status: in_progress}`)
	cases := []struct {
		name   string
		base   status.WorkStatus
		client status.WorkStatus
		gate   status.GateStatus
		want   []ids.OrderKey
	}{
		{"open decision", status.WorkPassed, status.WorkPending, status.GateOpen, []ids.OrderKey{"zeta", "alpha"}},
		{"absent decision", status.WorkPassed, status.WorkPending, "", []ids.OrderKey{"zeta", "alpha"}},
		{"answered", status.WorkPassed, status.WorkPending, status.GateAnswered, []ids.OrderKey{"client", "zeta", "alpha"}},
		{"dropped", status.WorkPassed, status.WorkPending, status.GateDropped, []ids.OrderKey{"client", "zeta", "alpha"}},
		{"canceled prerequisite", status.WorkCanceled, status.WorkPending, status.GateAnswered, []ids.OrderKey{"zeta", "alpha"}},
		{"pending prerequisite", status.WorkPending, status.WorkPending, status.GateAnswered, []ids.OrderKey{"base", "zeta", "alpha"}},
		{"next wave", status.WorkPassed, status.WorkPassed, status.GateAnswered, []ids.OrderKey{"ship", "zeta", "alpha"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := parsePlan(t, src)
			doc.Tasks[0].Status, doc.Tasks[1].Status = tc.base, tc.client
			if tc.gate != "" {
				doc.Gates["D1"] = tc.gate
			}
			var got []ids.OrderKey
			for _, task := range plan.Ready(doc) {
				got = append(got, task.ID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Ready = %v, want %v", got, tc.want)
			}
		})
	}
}
