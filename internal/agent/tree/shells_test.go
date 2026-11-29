package tree

import "testing"

func TestAddMainBackgroundLaunchWhitespace(t *testing.T) {
	f := newFolder(&scanEntry{})
	for _, sp := range []string{"", " "} {
		f.addMain([]byte(`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"content":[{"type":"tool_use","id":"tu` +
			sp + `","name":"Bash","input":{"command":"sleep 1","run_in_background":` + sp + `true}}]}}`))
	}
	if n := len(f.e.Shells); n != 2 {
		t.Fatalf("shells = %d, want 2", n)
	}
}
