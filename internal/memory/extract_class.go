package memory

import (
	"path"
	"slices"
	"strings"
	"time"
)

type extractClass string

// Per-class rule d (owner-confirmed after the dry run): a class names what would leave the store and why.
const (
	classEmpty        extractClass = "empty_file"
	classDuplicate    extractClass = "exact_duplicate"
	classWorktreeGone extractClass = "worktree_note_branch_gone"
	classReportInGit  extractClass = "report_result_in_git"
	classLeafReport   extractClass = "leaf_run_report_over_14_days"
	classReportWeekly extractClass = "report_over_14_days"
	classPurgeOther   extractClass = "purge_other"
	classHandoffWeek  extractClass = "handoff_over_7_days"
)

type extractClassTotal struct {
	Class  extractClass `json:"class"`
	Effect string       `json:"effect"` // "purge" removes the file; "rewrite" folds it into one note per week
	Why    string       `json:"why"`
	// Proposed marks an effect the dry run only reports; nothing was removed or rewritten.
	Proposed bool `json:"proposed"`
	extractTotal
	Paths []string `json:"paths"`
}

var extractClassInfo = map[extractClass][2]string{
	classEmpty:        {"purge", "zero-length file"},
	classDuplicate:    {"purge", "byte-identical to a kept file"},
	classWorktreeGone: {"purge", "its branch no longer exists"},
	classReportInGit:  {"purge", "its result commit is on the trunk"},
	classLeafReport:   {"purge", "leaf-run output; its rows are rewrite today, the rule proposes a purge; the result is in commits"},
	classReportWeekly: {"rewrite", "report older than 14 days that is not leaf-run output; one note per topic per week"},
	classPurgeOther:   {"purge", "purge for a reason with no named class"},
	classHandoffWeek:  {"rewrite", "handoff; at most one note per week"},
}

var extractLeafPrefixes = []string{"implementation-", "wave-", "auto-dispatch-"}

func extractLeafReport(rel string) bool {
	if strings.Contains(rel, "-bench-results/") || strings.Contains(rel, ".evidence/") {
		return true
	}
	base := path.Base(rel)
	return slices.ContainsFunc(extractLeafPrefixes, func(p string) bool { return strings.HasPrefix(base, p) })
}

// extractClassOf maps a classified row to its per-class rule; kept rows and young files have none.
func extractClassOf(r extractRow) extractClass {
	if r.Action == extractKeep {
		return ""
	}
	if r.Action == extractPurge {
		if c, ok := extractReasonClass[r.Reason]; ok {
			return c
		}
		return classPurgeOther
	}
	day := 24 * time.Hour
	switch {
	case r.Action != extractRewrite:
		return ""
	case r.Folder == "reports" && r.Age >= 14*day:
		if extractLeafReport(r.Path) {
			return classLeafReport
		}
		return classReportWeekly
	case r.Folder == "handoffs" && r.Age >= 7*day:
		return classHandoffWeek
	}
	return ""
}

var extractReasonClass = map[extractReason]extractClass{extractEmpty: classEmpty, extractDuplicate: classDuplicate,
	extractMissingBranch: classWorktreeGone, extractResultInGit: classReportInGit}

// extractClassify fills Row.Class and Result.Classes; only the --by-class dry run calls it.
func extractClassify(result *ExtractResult) {
	for i := range result.Rows {
		result.Rows[i].Class = extractClassOf(result.Rows[i])
	}
	result.Classes = extractClassTotals(result.Rows)
}

func extractClassTotals(rows []extractRow) []extractClassTotal {
	var out []extractClassTotal
	for _, r := range rows {
		if r.Class == "" {
			continue
		}
		i := slices.IndexFunc(out, func(t extractClassTotal) bool { return t.Class == r.Class })
		if i < 0 {
			info := extractClassInfo[r.Class]
			out = append(out, extractClassTotal{Class: r.Class, Effect: info[0], Why: info[1], Proposed: true})
			i = len(out) - 1
		}
		out[i].Files++
		out[i].Bytes += r.Size
		out[i].Paths = append(out[i].Paths, r.Path)
	}
	slices.SortFunc(out, func(a, b extractClassTotal) int { return strings.Compare(string(a.Class), string(b.Class)) })
	return out
}
