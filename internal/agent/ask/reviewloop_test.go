package ask

import (
	"context"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

func TestParseFixLines(t *testing.T) {
	got := parseFixLines("pi/contrarian-1-2 fix\ncodex-1-1 contest a.go:5\nsome prose the fixer added\ncodex-1-3 escalate\n")
	want := []fixOutcome{{ID: "pi/contrarian-1-2", Action: "fix"}, {ID: "codex-1-1", Action: "contest", Cite: "a.go:5"},
		{ID: "codex-1-3", Action: "escalate"}}
	if len(got) != len(want) {
		t.Fatalf("parseFixLines = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("outcome %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// loopWith is a loop whose latest round holds one finding per severity given, resolved as stated.
func loopWith(resolution string, severities ...string) *reviewLoop {
	r := reviewRound{N: 1}
	for _, s := range severities {
		r.Findings = append(r.Findings, roundFinding{Severity: s, Resolution: resolution})
	}
	return &reviewLoop{st: reviewFile{Rounds: []reviewRound{r}}}
}

func TestOwesFixes(t *testing.T) {
	for _, c := range []struct {
		name string
		d    *reviewLoop
		want bool
	}{
		{"one open MEDIUM", loopWith("", "MEDIUM"), true},
		{"four open LOW", loopWith("", "LOW", "LOW", "LOW", "LOW"), false},
		{"five open LOW", loopWith("", "LOW", "LOW", "LOW", "LOW", "LOW"), false}, // LOW is optional (D10)
		{"a MEDIUM already resolved", loopWith("fix", "MEDIUM"), false},
		{"no round yet", &reviewLoop{}, false},
	} {
		if got := c.d.owesFixes(); got != c.want {
			t.Errorf("%s: owesFixes = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNearestSpan(t *testing.T) {
	f := roundFinding{File: "a.go", Line: 38}
	hunks := []hunk{{start: 5, added: 2}, {start: 40, added: 1}, {start: 90, added: 0, removed: 3}}
	if got := nearestSpan("a.go", f, hunks); got != (fixSpan{File: "a.go", Start: 40, End: 40}) {
		t.Errorf("nearestSpan = %+v, want the hunk at line 40", got)
	}
	if got := nearestSpan("a.go", f, nil); got != (fixSpan{File: "a.go", Start: 38, End: 38}) {
		t.Errorf("nearestSpan with no hunk = %+v, want the finding's own line", got)
	}
}

func TestSimplifyWrote(t *testing.T) {
	for _, c := range []struct {
		before, after string
		files         int
		want          bool
	}{{"a", "a", 3, false}, {"a", "b", 0, true}, {"", "", 0, false}, {"", "", 2, true}, {"a", "", 0, false}, {"", "b", 1, true}} {
		if got := simplifyWrote(c.before, c.after, c.files); got != c.want {
			t.Errorf("simplifyWrote(%q, %q, %d) = %v, want %v", c.before, c.after, c.files, got, c.want)
		}
	}
}

// An open MEDIUM+ after round 3 stops the loop as a redesign; with only a LOW open the round is clean and stops clean.
func TestRedesignStopNeedsOpenMediumPlus(t *testing.T) {
	for _, c := range []struct{ sev, want string }{{"MEDIUM", "redesign"}, {"LOW", "clean"}} {
		st := newReviewFile("head", "head", nil)
		for i, file := range []string{"a/x.go", "b/y.go", "c/z.go"} { // far apart: neither churn nor high-repeat applies
			st.addRound([]reviewReport{report("codex", finding(c.sev, file, 10*(i+1), "distinct defect number "+file))})
			if reason, done := st.stop(); i < 2 && done != (c.want == "clean") {
				t.Fatalf("round %d stopped as %q before round 3", i+1, reason)
			}
		}
		if reason, done := st.stop(); !done || reason != c.want {
			t.Errorf("%s open after round 3: stop = %q %v, want %q", c.sev, reason, done, c.want)
		}
	}
}

func TestPickReviewersFamilies(t *testing.T) {
	author := "databricks-claude-sonnet-5-5" // a full id, as fixerModel returns: its alias is sonnet
	two := []Reviewer{{Agent: "codex", Model: "gpt-5"}, {Agent: "gemini", Model: "gemini-2.5-pro"}}
	got := pickReviewers(author, two, 2)
	if len(got) != 2 || got[0].Agent != "codex" || got[1].Agent != "gemini" || got[0].SameFamily || got[1].SameFamily {
		t.Errorf("two families: %+v, want codex then gemini, both other-family", got)
	}
	if one := pickReviewers(author, two, 1); len(one) != 1 {
		t.Errorf("n=1 picked %+v", one) // negative control: n bounds the count
	}
	got = pickReviewers(author, nil, 2) // no other family: the author's own, at two other tiers
	want := []Reviewer{{Agent: "claude", Model: "opus", SameFamily: true}, {Agent: "claude", Model: "haiku", SameFamily: true}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("one family: %+v, want %+v (never the author's sonnet)", got, want)
	}
}

func TestReviewerCount(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []string
		want  int
	}{
		{"four Go packages", []string{"a/x.go", "b/x.go", "c/x.go", "d/x.go"}, 3},
		{"three Go packages", []string{"a/x.go", "b/x.go", "c/x.go"}, 2},
		{"four files in one package", []string{"a/1.go", "a/2.go", "a/3.go", "a/4.go"}, 2},
		{"four non-Go dirs", []string{"a/x.md", "b/x.md", "c/x.md", "d/x.md"}, 2},
		{"safety hook", []string{"internal/hooks/safety/x.go"}, 3},
		{"settings", []string{"internal/platform/settings/x.go"}, 3},
	} {
		dir := hosttest.Repo(t)
		base := strings.TrimSpace(hosttest.In(t, dir, "rev-parse", "HEAD"))
		for _, f := range c.files {
			hosttest.WriteRel(t, dir, f, "package x\n")
		}
		d := &reviewLoop{root: dir, cwd: dir, base: base}
		if got := reviewerCount(context.Background(), d); got != c.want {
			t.Errorf("%s: reviewerCount = %d, want %d", c.name, got, c.want)
		}
	}
}
