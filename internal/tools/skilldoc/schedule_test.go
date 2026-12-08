package skilldoc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseScheduleScalarAndStructured(t *testing.T) {
	scalarDoc := Parse("verify", []byte(`---
name: verify
description: Use when checking changes after edits.
schedule: "After execute stages complete, to verify changes"
---
# Verify
`))
	if scalarDoc.Front.Schedule.IsZero() || scalarDoc.Front.Schedule.When != "After execute stages complete, to verify changes" {
		t.Fatalf("scalar schedule = %+v", scalarDoc.Front.Schedule)
	}
	if len(scalarDoc.Validate()) != 0 {
		t.Fatalf("scalar validate findings = %+v", scalarDoc.Validate())
	}

	mapDoc := Parse("nightly", []byte(`---
name: nightly
description: Use for nightly code audits.
schedule:
  when: "Run nightly audit"
  after: [execute, test]
  cron: "0 2 * * *"
  events: post-merge, pre-push
  paths: ["internal/**/*.go"]
  priority: 10
---
# Nightly
`))
	sc := mapDoc.Front.Schedule
	if sc.Cron != "0 2 * * *" || len(sc.After) != 2 || len(sc.Events) != 2 || sc.Priority != 10 {
		t.Fatalf("structured schedule = %+v", sc)
	}
	if !strings.Contains(sc.Summary(), "cron=0 2 * * *") || !strings.Contains(sc.Summary(), "after=execute,test") {
		t.Fatalf("summary = %q", sc.Summary())
	}
	if findings := mapDoc.Validate(); len(findings) != 0 {
		t.Fatalf("structured validate findings = %+v", findings)
	}
}

func TestValidateScheduleCronAndEmpty(t *testing.T) {
	badCron := Parse("bad", []byte(`---
name: bad
description: Use when testing bad cron.
schedule:
  cron: "every monday"
---
# Bad
`))
	found := false
	for _, f := range badCron.Validate() {
		if f.Rule == "schedule" && strings.Contains(f.Msg, "5-field cron") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected bad cron finding, got %+v", badCron.Validate())
	}
}

func TestDiscoverScheduledOrdersByPriorityThenName(t *testing.T) {
	root := t.TempDir()
	writeSkill := func(name, body string) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill("plain", "---\nname: plain\ndescription: Use for plain tasks.\n---\n# Plain\n")
	writeSkill("zeta", "---\nname: zeta\ndescription: Use for zeta.\nschedule: \"After edits\"\n---\n# Zeta\n")
	writeSkill("alpha", "---\nname: alpha\ndescription: Use for alpha.\nschedule:\n  when: \"First\"\n  priority: 5\n---\n# Alpha\n")

	got, findings := DiscoverScheduled(root)
	if len(findings) != 0 {
		t.Fatalf("unexpected findings: %+v", findings)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("discovered = %+v, want [alpha, zeta]", got)
	}
}
