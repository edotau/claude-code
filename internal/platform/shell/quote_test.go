package shell_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/shell"
)

func TestQuoteJoinRoundTripsThroughSplitWords(t *testing.T) {
	argv := []string{"", "plain", "has space", "it's", "$HOME", "a;b|c&d", "tab\there", "new\nline", `back\slash`, "*.go"}

	got, err := shell.SplitWords(shell.Join(argv))
	if err != nil {
		t.Fatalf("SplitWords(Join(argv)): %v", err)
	}
	if !slices.Equal(got, argv) {
		t.Fatalf("round trip = %q; want %q", got, argv)
	}
	// Safe tokens stay bare so generated command lines remain readable.
	if got := shell.Quote("internal/platform/shell-test.go"); got != "internal/platform/shell-test.go" {
		t.Fatalf("Quote(safe) = %q; want it unquoted", got)
	}
	if shell.Join(nil) != "" {
		t.Fatal("Join(nil) must be empty")
	}
}
