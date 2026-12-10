package plan_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/workflow"
)

func taskBlock(yaml string) string { return "```yaml\n" + yaml + "\n```\n" }

func parsePlan(t *testing.T, markdown string) plan.PlanDoc {
	t.Helper()
	doc, err := plan.Parse("2026-01-02-frontier.md", []byte(markdown))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestParseMarkdownTasks(t *testing.T) {
	src := "---\nid: release\ntitle: Release plan\n---\n# Tasks\n- [x] base Build base\n" +
		taskBlock("owns: [internal/base/**]\nstatus: open") +
		"- [ ] D1 Choose interface\n- [x] D2 Approved\n- [x] ~~D3 Dropped~~\n" +
		taskBlock("tasks:\n  - id: client\n    title: Build client\n    after: [base]\n    gates: [D1]")
	doc := parsePlan(t, strings.ReplaceAll(src, "\n", "\r\n"))
	if doc.ID != "release" || doc.Title != "Release plan" || len(doc.Tasks) != 2 {
		t.Fatalf("parsed document = %+v", doc)
	}
	base, client := doc.Tasks[0], doc.Tasks[1]
	if base.ID != "base" || base.Line != 6 || base.Status != status.WorkPassed ||
		!reflect.DeepEqual(base.Owns, []string{"internal/base/**"}) {
		t.Fatalf("checkbox and attached YAML = %+v", base)
	}
	if client.ID != "client" || client.Status != status.WorkPending || client.Line <= base.Line {
		t.Fatalf("standalone task = %+v", client)
	}
	if got := client.Order(); !reflect.DeepEqual(got.After, []ids.OrderKey{"base"}) ||
		!reflect.DeepEqual(got.Gates, []ids.GateKey{"D1"}) {
		t.Fatalf("scheduler order = %+v", got)
	}
	wantGates := map[ids.GateKey]status.GateStatus{
		"D1": status.GateOpen, "D2": status.GateAnswered, "D3": status.GateDropped,
	}
	if !reflect.DeepEqual(doc.Gates, wantGates) {
		t.Fatalf("decisions = %v, want %v", doc.Gates, wantGates)
	}
}

func TestPlanDAGWavesAndCycles(t *testing.T) {
	for _, cyclic := range []bool{false, true} {
		t.Run(map[bool]string{false: "waves", true: "cycle"}[cyclic], func(t *testing.T) {
			after := "[]"
			if cyclic {
				after = "[leaf]"
			}
			doc := parsePlan(t, taskBlock("tasks:\n  - {id: root, title: Root, after: "+after+"}\n"+
				"  - {id: leaf, title: Leaf, blocked_by: [root]}\n  - {id: peer, title: Peer, after: [root]}"))
			var orders []subagents.Order
			for _, task := range doc.Tasks {
				orders = append(orders, task.Order())
			}
			dag, err := workflow.NewOrderDAG(orders)
			if cyclic {
				if err == nil || !strings.Contains(err.Error(), "cycle") {
					t.Fatalf("NewDAG cycle error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			waves, err := dag.Waves()
			want := [][]ids.OrderKey{{"root"}, {"leaf", "peer"}}
			if err != nil || !reflect.DeepEqual(waves, want) {
				t.Fatalf("Waves = %v, %v; want %v", waves, err, want)
			}
		})
	}
}

func TestParseRejectsMalformedTasks(t *testing.T) {
	cases := map[string]string{
		"unknown field":      taskBlock("id: root\ntitle: Root\ntypo: true"),
		"duplicate ID":       taskBlock("tasks: [{id: root, title: A}, {id: root, title: B}]"),
		"missing title":      taskBlock("id: root"),
		"unknown dependency": taskBlock("id: root\ntitle: Root\nafter: [missing]"),
		"self dependency":    taskBlock("id: root\ntitle: Root\nblocked_by: [root]"),
		"invalid status":     taskBlock("id: root\ntitle: Root\nstatus: imaginary"),
		"broken YAML":        taskBlock("id: ["),
		"extra document":     taskBlock("id: root\ntitle: Root\n---\nid: other\ntitle: Other"),
		"unclosed fence":     "```yaml\nid: root\ntitle: Root\n",
		"checkbox mismatch":  "- [ ] root Root\n" + taskBlock("id: other\ntitle: Other"),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := plan.Parse("plan.md", []byte(src)); err == nil {
				t.Fatal("Parse accepted malformed task")
			}
		})
	}
}

func TestLintValidAndMalformedPlans(t *testing.T) {
	cases := []struct{ name, yaml, rule string }{
		{"valid", "tasks: [{id: base, title: Base}, {id: client, title: Client, after: [base], gates: [D1]}]", ""},
		{"duplicate", "tasks: [{id: base, title: Base}, {id: base, title: Again}]", "plan-task-duplicate"},
		{"dependency", "id: client\ntitle: Client\nafter: [missing]", "plan-after"},
		{"decision", "id: client\ntitle: Client\ngates: [D9]", "plan-gates"},
		{"YAML", "tasks: [", "plan-yaml"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			name := "2026-01-02-frontier.md"
			files := map[string]string{
				"README.md": "# Plans\n\n- [Frontier](" + name + ")\n",
				name:        "# Frontier\n\n- [ ] D1 Choose interface\n\n" + taskBlock(tc.yaml),
			}
			for file, body := range files {
				if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			findings, err := analyze.CheckPlans(root, root)
			if err != nil {
				t.Fatal(err)
			}
			if tc.rule == "" {
				if len(findings) != 0 {
					t.Fatalf("valid plan lint = %+v", findings)
				}
				return
			}
			for _, finding := range findings {
				if finding.Rule == tc.rule && finding.File == name && finding.Line > 0 {
					return
				}
			}
			t.Fatalf("lint missing %q at source location: %+v", tc.rule, findings)
		})
	}
}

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
