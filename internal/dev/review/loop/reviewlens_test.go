package loop

import (
	"slices"
	"strings"
	"testing"
)

func TestConceptHeadingsGate(t *testing.T) {
	text := "# Idea\n\n## Problem\np\n\n## Consumer\nc\n\n### constraints\nk\n\n## Out of Scope\no\n\n```\n## Today\n```\n"
	miss := missingHeadings(conceptSections(text))
	if !slices.Equal(miss, []string{"Today", "Success"}) {
		t.Errorf("missing = %v, want Today and Success (a heading inside a code fence does not count)", miss)
	}
}

func TestParseLenses(t *testing.T) {
	all, err := parseLenses("all")
	if err != nil || len(all) != 6 {
		t.Fatalf("all = %d lenses, err %v, want 6", len(all), err)
	}
	picked, err := parseLenses("inventive, contrarian,inventive")
	if err != nil || len(picked) != 2 || picked[0].ID != "contrarian" || picked[1].ID != "inventive" {
		t.Errorf("picked = %+v, err %v, want contrarian then inventive, in table order, once each", picked, err)
	}
	if _, err := parseLenses("nosuch"); err == nil || !strings.Contains(err.Error(), "contrarian") {
		t.Errorf("an unknown lens: err = %v, want a refusal listing the valid ids", err)
	}
}

func TestMergeLensDuplicates(t *testing.T) {
	lensReport := func(lens, sev string, line int, claim string) reviewReport {
		return report("pi/"+lens, finding(sev, "concept.md", line, claim))
	}
	reports := []reviewReport{
		lensReport("cost", "MEDIUM", 24, "the stored contract goes stale when the package changes"),
		lensReport("migration", "HIGH", 26, "a stored contract goes stale after the package changes"),
		lensReport("ergonomics", "HIGH", 80, "the hand-back footer does not show the new field"),
	}
	if n := mergeLensDuplicates(reports); n != 1 {
		t.Fatalf("merged %d, want 1", n)
	}
	var left []string
	for _, r := range reports {
		for _, f := range r.Findings {
			left = append(left, f.Severity+" "+f.Text)
		}
	}
	if len(left) != 2 {
		t.Fatalf("findings left = %q, want the merged one and the unrelated one", left)
	}
	if !slices.ContainsFunc(left, func(s string) bool {
		return strings.HasPrefix(s, "HIGH ") && strings.Contains(s, "goes stale") && strings.Contains(s, "(also: ")
	}) {
		t.Errorf("findings left = %q, want the stale-contract finding kept at HIGH naming the other lens", left)
	}
}

// drift reviews any Markdown file, so it is picked by name only and never by "all" (the six concept lenses).
func TestDriftLensIsOutsideAll(t *testing.T) {
	all, err := parseLenses("all")
	if err != nil || len(all) != 6 {
		t.Fatalf("all = %d lenses (err %v), want the six concept lenses", len(all), err)
	}
	for _, l := range all {
		if l.AnyFile {
			t.Errorf("all holds the any-file lens %s", l.ID)
		}
	}
	picked, err := parseLenses("drift")
	if err != nil || len(picked) != 1 || !picked[0].AnyFile {
		t.Fatalf("drift = %+v (err %v), want one any-file lens", picked, err)
	}
}

// A quorum is distinct other families: a failover onto a peer's or the author's family is kept but does not count.
func TestAwaitQuorumCountsFamilies(t *testing.T) {
	rs := []Reviewer{{Agent: "codex"}, {Agent: "gemini"}, {Agent: "opencode"}}
	run := func(agent, status string, same bool) reviewReport {
		return reviewReport{Run: reviewerRun{Agent: agent, Status: status, SameFamily: same}}
	}
	cases := []struct {
		name    string
		reports []reviewReport
		done    []int // completion order; a reviewer left out never finishes
		want    []string
	}{
		{"two families end the round before the third finishes",
			[]reviewReport{run("codex", "completed", false), run("gemini", "completed", false), {}}, []int{0, 1}, []string{"codex", "gemini"}},
		{"a failover onto a peer's family waits for a second family",
			[]reviewReport{run("codex", "completed", false), run("gemini", "completed", false), run("codex", "completed", false)},
			[]int{0, 2, 1}, []string{"codex", "codex", "gemini"}},
		{"a failover onto the author's family does not count",
			[]reviewReport{run("codex", "completed", false), run("gemini", "completed", false), run("claude", "completed", true)},
			[]int{0, 2, 1}, []string{"codex", "claude", "gemini"}},
		{"a reviewer that did not run is left out of a met quorum",
			[]reviewReport{run("codex", "completed", false), run("gemini", "completed", false), run("opencode", "not run", false)},
			[]int{0, 2, 1}, []string{"codex", "gemini"}},
		{"short of the quorum every report is returned",
			[]reviewReport{run("codex", "completed", false), run("gemini", "not run", false), run("opencode", "not run", false)},
			[]int{0, 1, 2}, []string{"codex", "gemini", "opencode"}},
	}
	for _, c := range cases {
		done := make(chan int, len(c.done))
		for _, i := range c.done {
			done <- i
		}
		var got []string
		for _, r := range awaitQuorum(rs, c.reports, done, 2) {
			got = append(got, r.Run.Agent)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: reports from %v, want %v", c.name, got, c.want)
		}
	}
}
