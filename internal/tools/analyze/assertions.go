package analyze

import "strings"

func TestSource(name string) bool {
	return strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".test.ts") || strings.HasSuffix(name, ".spec.ts")
}

func TestSignals(text string) (checks, skips int) {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "//") {
			continue
		}
		if strings.Contains(line, ".Skip(") || strings.Contains(line, ".Skipf(") || strings.Contains(line, ".skip(") {
			skips++
		}
		for _, prefix := range []string{"func Test", "t.Fatal", "t.Error", "t.Fail", "assert.", "require.", "expect(", "test(", "it("} {
			if strings.HasPrefix(line, prefix) {
				checks++
				break
			}
		}
	}
	return checks, skips
}
