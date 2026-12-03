package loop

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// resTechdebt is the settled outcome main sets with `review resolve <ledger> <id> techdebt`: filed, never fixed.
const resTechdebt = "techdebt"

// resDropped is a techdebt resolution rewritten for a test-gap finding: R39 files no test as techdebt.
const resDropped = "dropped"

// testGapRE matches a claim that asks for a test, never one that only mentions testing ("needs to test for nil").
var testGapRE = regexp.MustCompile(`(?i)\b(no|missing|lacks?|lacking|without|add(?:ing)?|needs?)( an?| any| the)?` +
	`( unit| regression| integration| table| guard| direct)? (tests?|test cases?|test coverage)\b|\b(untested|no test covers|not covered by (a |any )?tests?)\b`)

// isTestGap reports whether a finding's claim asks for a test (no test covers, add a test, missing regression test).
func isTestGap(claim string) bool { return testGapRE.MatchString(claim) }

// dropTestGap rewrites a techdebt resolution of a test-gap claim to dropped.
func dropTestGap(kind, claim string) string {
	if kind == resTechdebt && isTestGap(claim) {
		return resDropped
	}
	return kind
}

// repoRel is f as a slash path relative to root, as the diff names it; an absolute f in root's main checkout maps too.
func repoRel(root, f string) string {
	if filepath.IsAbs(f) {
		_, main := paths.CheckoutOf(root)
		for _, base := range []string{root, main} {
			if r, err := filepath.Rel(base, f); base != "" && err == nil && filepath.IsLocal(r) {
				f = r
				break
			}
		}
	}
	return filepath.ToSlash(filepath.Clean(f))
}

var areaRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// techdebtArea is the memory/techdebt/<area>.md name for a repo-relative path.
func techdebtArea(file string) string {
	seg := strings.Split(filepath.ToSlash(file), "/")
	a := seg[0]
	if len(seg) > 2 && nestedRoots[seg[0]] {
		a = seg[1]
	}
	if a == "agent" {
		a = "agents"
	}
	if len(seg) == 1 || !areaRE.MatchString(a) {
		return "misc"
	}
	return a
}

// techdebtLine is one appended entry: severity, file:line, date, ledger finding id, then the claim.
func techdebtLine(f roundFinding, ledger string, now time.Time) string {
	return fmt.Sprintf("- **%s:%d** (%s, %s, ledger %s %s) %s", f.File, f.Line, now.UTC().Format("2006-01-02"), f.Severity,
		ledger, f.ID, oneLine(f.Claim)) + "\n"
}

// fileTechdebt appends f to the area's techdebt note, creating it with front matter; it returns the file path.
func fileTechdebt(root string, f roundFinding, ledger string, now time.Time) (string, error) {
	area := techdebtArea(repoRel(root, f.File))
	path := paths.MemorySub("techdebt", area+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, err
	}
	entry := techdebtLine(f, ledger, now)
	head := fmt.Sprintf("---\nname: techdebt-%s\ndescription: Review findings main filed instead of fixing in the lane\n"+
		"metadata:\n  node_type: memory\n  type: project\n---\n\n# Techdebt: %s\n\n", area, area)
	// A new note is written whole beside the path and linked in: link fails if a concurrent writer made it first.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return path, err
	}
	_, werr := tmp.WriteString(head + entry)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		err = os.Link(tmp.Name(), path)
	}
	_ = os.Remove(tmp.Name())
	if werr != nil {
		return path, werr
	}
	if err == nil || !os.IsExist(err) {
		return path, err
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return path, err
	}
	_, werr = fh.WriteString(entry) // one O_APPEND write, so concurrent entries never interleave
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	return path, werr
}
