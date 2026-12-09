package review

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

func TestValidateReportRequiresConsistentJudgment(t *testing.T) {
	finding := wireFinding{Severity: status.SeverityMedium, File: "source.go", Line: 1, Claim: "lost result"}
	cases := []struct {
		name   string
		report wireReview
		want   status.ReviewVerdict
	}{
		{"clean ship", wireReview{Findings: []wireFinding{}, Verdict: "SHIP"}, status.ReviewShip},
		{"needs fix", wireReview{Findings: []wireFinding{finding}, Verdict: "NEEDS_FIX"}, status.ReviewFixRequired},
		{"ship with findings", wireReview{Findings: []wireFinding{finding}, Verdict: "SHIP"}, ""},
		{"null findings", wireReview{Verdict: "SHIP"}, ""},
		{"empty needs fix", wireReview{Findings: []wireFinding{}, Verdict: "NEEDS_FIX"}, ""},
		{"missing verdict", wireReview{Findings: []wireFinding{}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateReport(tc.report)
			if tc.want == "" {
				if err == nil || got != "" {
					t.Fatalf("inconsistent report accepted: %q, %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("validateReport = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A vendor CLI may print its final message twice; the same verdict twice is one judgment, two verdicts are none.
func TestParseAcceptsARepeatedVerdictOnly(t *testing.T) {
	const ship = `{"findings":[],"verdict":"SHIP"}`
	if _, verdict, err := Parse(ship + "\n" + ship + "\n"); err != nil || verdict != status.ReviewShip {
		t.Fatalf("repeated verdict: %q, %v", verdict, err)
	}
	for _, text := range []string{ship + "\n" + `{"findings":[],"verdict":"BLOCK"}`, ship + " trailing words"} {
		if _, _, err := Parse(text); err == nil {
			t.Errorf("Parse(%q) succeeded, want the trailing content refused", text)
		}
	}
}
