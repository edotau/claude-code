package assets

import (
	"strings"
	"testing"
)

// Only a pi brief tells the model to finish with the typed handback call.
func TestBriefBodyPiHandback(t *testing.T) {
	in := BriefFrame{Agent: "pi", Verify: "v", Report: "r", Task: "T", OwnedLine: `["x.go"]`, ReportsDir: "/R", Rtk: true}
	got, err := BriefBody(in)
	if err != nil || !strings.Contains(got, "calling the `handback` tool once, last") {
		t.Fatalf("pi brief lacks the handback instruction (err=%v)", err)
	}
	in.Agent = "codex"
	if got, _ := BriefBody(in); strings.Contains(got, "handback") {
		t.Fatal("another agent's brief names handback")
	}
}
