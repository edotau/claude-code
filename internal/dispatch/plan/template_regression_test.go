//go:build regression

package plan_test

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dispatch/plan"
)

func verifyTask(id, head, verify string) string {
	return "- " + head + " " + id + " — Task\n\n```yaml\nowns: [a.go]\nverify: " + verify + "\n```\n\n"
}

func verifyPlan(status, verify string) []byte {
	head := map[string]string{"pending": "[ ]", "running": "[ ]", "done": "[x]"}[status]
	src := verifyTask("1.1", head, verify)
	if status == "done" {
		src += verifyTask("1.2", "[ ]", "go build ./...")
	}
	return []byte(src)
}

func untrackedVerify(t *testing.T, src []byte, tracked map[string]struct{}) []string {
	t.Helper()
	rep := plan.CheckTracked(plan.Shape{}, "2026-12-14-x.md", src, tracked)
	var got []string
	for _, f := range rep.Findings {
		if strings.Contains(f.Message, "verify runs") {
			got = append(got, f.Message)
		}
	}
	return got
}

func TestCheckUntrackedVerifyPathRegression(t *testing.T) {
	tracked := map[string]struct{}{"scripts/check.sh": {}, "go.mod": {}}
	cases := []struct {
		name, status, verify string
		tracked              map[string]struct{}
		want                 []string
	}{
		{"untracked bin", "pending", "bin/mdsmith check docs/x.md", tracked, []string{"bin/mdsmith"}},
		{"untracked dot bin", "pending", "./bin/mdsmith check docs/x.md", tracked, []string{"./bin/mdsmith"}},
		{"fallback bin", "pending", "bin/mdsmith check x.md", nil, []string{"bin/mdsmith"}},
		{"fallback dot bin", "running", "./bin/mdsmith check x.md", nil, []string{"./bin/mdsmith"}},
		{"and chain", "pending", "go build ./... && bin/mdsmith check x.md", tracked, []string{"bin/mdsmith"}},
		{"or chain", "pending", "go vet ./... || ./bin/mdsmith check x.md", tracked, []string{"./bin/mdsmith"}},
		{"semicolon", "pending", "go vet ./...; bin/mdsmith check x.md", tracked, []string{"bin/mdsmith"}},
		{"pipe", "pending", "go list ./... | bin/mdsmith check x.md", tracked, []string{"bin/mdsmith"}},
		{"env prefix", "pending", "LANG=C bin/mdsmith check x.md", tracked, []string{"bin/mdsmith"}},
		{"tracked script", "pending", "./scripts/check.sh && go build ./...", tracked, nil},
		{"untracked script", "pending", "scripts/gone.sh", tracked, []string{"scripts/gone.sh"}},
		{"mdsmith on PATH", "pending", "mdsmith check docs/x.md", tracked, nil},
		{"go test", "pending", "go test ./internal/dispatch/plan", tracked, nil},
		{"fallback go test", "pending", "go test ./internal/dispatch/plan", nil, nil},
		{"done task skipped while a task is open", "done", "bin/mdsmith check x.md", tracked, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := untrackedVerify(t, verifyPlan(tc.status, tc.verify), tc.tracked)
			if len(got) != len(tc.want) {
				t.Fatalf("findings = %v, want %v", got, tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], "verify runs "+w+",") || !strings.Contains(got[i], "call it by name on PATH") {
					t.Errorf("finding %q lacks %q", got[i], w)
				}
			}
		})
	}
}

func TestCheckUntrackedVerifyCompletedPlanRegression(t *testing.T) {
	src := []byte(verifyTask("3.1", "[x]", "bin/mdsmith check docs/reference/workflow.md docs/reference/agents.md"))
	if got := untrackedVerify(t, src, map[string]struct{}{}); len(got) != 1 {
		t.Fatalf("completed plan findings = %v, want one", got)
	}
	canceled := []byte(verifyTask("1.1", "[x]", "go build ./...") + verifyTask("1.2", "[ ]", "bin/mdsmith check x.md"))
	canceled = []byte(strings.Replace(string(canceled), "- [ ] 1.2 — Task", "- [ ] ~~1.2 — Task~~", 1))
	if got := untrackedVerify(t, canceled, nil); len(got) != 0 {
		t.Fatalf("canceled task findings = %v, want none", got)
	}
}
