package train

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

// testFuncLine matches an added or removed top-level test function in a zero-context diff.
var testFuncLine = regexp.MustCompile(`^([+-])func ((?:Test|Benchmark|Fuzz|Example)\w*)\(`)

// addedTests names the test functions base..tip adds in _test.go files; a moved or renamed-file one does not count.
func addedTests(ctx context.Context, g *gitx.Runner, base, tip string) []string {
	out, err := g.Read(ctx, "diff", "--no-color", "--no-ext-diff", "-U0", base, tip, "--", "*_test.go")
	if err != nil {
		return nil // an unreadable diff never holds a lane
	}
	net := map[string]int{}
	for line := range strings.Lines(string(out)) {
		if m := testFuncLine.FindStringSubmatch(line); m != nil {
			if m[1] == "+" {
				net[m[2]]++
			} else {
				net[m[2]]--
			}
		}
	}
	var names []string
	for name, n := range net {
		if n > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// checkNewTests refuses a lane that adds test functions the owner has not approved (R41).
func (t *Train) checkNewTests(ctx context.Context, it QueueItem) (bool, string) {
	if t.cfg.NoVerify || t.cfg.AllowNewTests {
		return false, ""
	}
	names := addedTests(ctx, t.git, it.BaseOID, it.TipOID)
	if len(names) == 0 {
		return false, ""
	}
	return true, "adds tests the owner has not approved (R41): " + strings.Join(names, ", ") +
		"; with the owner's yes, land with --allow-new-tests"
}
