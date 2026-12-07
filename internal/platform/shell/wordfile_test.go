package shell_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/shell"
)

func TestParseWordFileStripsCommentsAndSortsDeterministically(t *testing.T) {
	set := shell.ParseWordFile("rm   # destructive\n\n  curl\n# whole-line comment\nrm\n")

	if want := []string{"curl", "rm"}; !slices.Equal(set.Sorted(), want) {
		t.Fatalf("Sorted = %q; want %q", set.Sorted(), want)
	}
	if !set.Has("curl") || set.Has("# whole-line comment") || set.Has("") {
		t.Fatal("Has reported a comment or blank line as a word")
	}
}
