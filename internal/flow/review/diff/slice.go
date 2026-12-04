package diff

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// Slice preserves git's file order and raw patch bytes; an empty range means unstaged changes.
func Slice(ctx context.Context, repoRoot, revRange string) ([]FileDiff, error) {
	raw, err := readPatch(ctx, repoRoot, revRange)
	if err != nil {
		return nil, err
	}
	return parsePatch(raw)
}

func readPatch(ctx context.Context, repoRoot, revRange string) (string, error) {
	if strings.HasPrefix(revRange, "-") || strings.ContainsRune(revRange, '\x00') {
		return "", fmt.Errorf("invalid revision range %q", revRange)
	}
	args := []string{"-C", repoRoot, "-c", "diff.external=", "-c", "diff.suppressBlankEmpty=false", "diff",
		"--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", "--unified=3",
		"--no-color", "--no-relative", "--submodule=short"}
	if revRange != "" {
		args = append(args, revRange)
	}
	args = append(args, "--")
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: args})
	if err != nil {
		return "", fmt.Errorf("read diff in %q: %w; %s", repoRoot, err, strings.TrimSpace(string(result.Stderr)))
	}
	return string(result.Stdout), nil
}

// ShardByBudget preserves order, budgets Raw bytes and treats nonpositive budgets as unbounded.
func ShardByBudget(diffs []FileDiff, maxBytes int) [][]FileDiff {
	if len(diffs) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		return [][]FileDiff{slices.Clone(diffs)}
	}
	var shards [][]FileDiff
	var current []FileDiff
	used := 0
	for _, diff := range diffs {
		for _, part := range splitFile(diff, maxBytes) {
			size := len(fileRaw(part))
			if len(current) > 0 && size > maxBytes-used {
				shards = append(shards, current)
				current, used = nil, 0
			}
			current = append(current, part)
			used += size
		}
	}
	if len(current) > 0 {
		shards = append(shards, current)
	}
	return shards
}

// Metadata, binary records and single source lines are indivisible and may exceed the budget alone.
func splitFile(diff FileDiff, budget int) []FileDiff {
	if len(fileRaw(diff)) <= budget || len(diff.Hunks) == 0 || diff.Binary {
		return []FileDiff{diff}
	}
	meta := fileMetadata(diff)
	var parts []FileDiff
	var hunks []Hunk
	used := len(meta)
	for _, hunk := range diff.Hunks {
		for _, piece := range splitHunk(hunk, budget-len(meta)) {
			size := len(hunkRaw(piece))
			if len(hunks) > 0 && size > budget-used {
				parts = append(parts, fileFragment(diff, meta, hunks))
				hunks, used = nil, len(meta)
			}
			hunks = append(hunks, piece)
			used += size
		}
	}
	if len(hunks) > 0 {
		parts = append(parts, fileFragment(diff, meta, hunks))
	}
	return parts
}

func fileRaw(diff FileDiff) string {
	if diff.Raw != "" {
		return diff.Raw
	}
	var raw strings.Builder
	raw.WriteString(fileMetadata(diff))
	for _, hunk := range diff.Hunks {
		raw.WriteString(hunkRaw(hunk))
	}
	return raw.String()
}

func fileMetadata(diff FileDiff) string {
	if diff.Raw != "" {
		if i := strings.Index(diff.Raw, "\n@@ "); i >= 0 {
			return diff.Raw[:i+1]
		}
		return diff.Raw
	}
	old, next := diff.OldPath, diff.NewPath
	if old == "" {
		old = next
	}
	if next == "" {
		next = old
	}
	header := fmt.Sprintf("diff --git %s %s\n", strconv.Quote("a/"+old), strconv.Quote("b/"+next))
	old, next = strconv.Quote("a/"+old), strconv.Quote("b/"+next)
	switch diff.Status {
	case "A":
		old = "/dev/null"
	case "D":
		next = "/dev/null"
	}
	return header + "--- " + old + "\n+++ " + next + "\n"
}

func fileFragment(diff FileDiff, meta string, hunks []Hunk) FileDiff {
	diff.Hunks, diff.Added, diff.Deleted = hunks, 0, 0
	var raw strings.Builder
	raw.WriteString(meta)
	for _, hunk := range hunks {
		raw.WriteString(hunkRaw(hunk))
		for _, line := range hunk.Lines {
			if strings.HasPrefix(line, "+") {
				diff.Added++
			} else if strings.HasPrefix(line, "-") {
				diff.Deleted++
			}
		}
	}
	diff.Raw = raw.String()
	return diff
}

func hunkRaw(h Hunk) string {
	var raw strings.Builder
	raw.WriteString(h.Header)
	raw.WriteByte('\n')
	for _, line := range h.Lines {
		raw.WriteString(line)
		raw.WriteByte('\n')
	}
	return raw.String()
}

func splitHunk(h Hunk, budget int) []Hunk {
	if len(hunkRaw(h)) <= budget || len(h.Lines) == 0 {
		return []Hunk{h}
	}
	old, next := h.OldStart, h.NewStart
	if h.OldLines == 0 {
		old++
	}
	if h.NewLines == 0 {
		next++
	}
	var pieces []Hunk
	var lines []string
	used := 0
	// Reserve four machine-width integers so rewritten headers cannot push an otherwise fitting fragment over budget.
	headerBytes := len(hunkSuffix(h.Header)) + 4*20 + len("@@ -, +, @@\n")
	for i := 0; i < len(h.Lines); i++ {
		unit := []string{h.Lines[i]}
		size := len(h.Lines[i]) + 1
		if i+1 < len(h.Lines) && strings.HasPrefix(h.Lines[i+1], "\\") {
			i++
			unit = append(unit, h.Lines[i])
			size += len(h.Lines[i]) + 1
		}
		if len(lines) > 0 && size > budget-headerBytes-used {
			piece := hunkFragment(h, lines, old, next)
			pieces = append(pieces, piece)
			old, next = old+piece.OldLines, next+piece.NewLines
			lines, used = nil, 0
		}
		lines = append(lines, unit...)
		used += size
	}
	return append(pieces, hunkFragment(h, lines, old, next))
}

func hunkFragment(original Hunk, lines []string, old, next int) Hunk {
	h := Hunk{OldStart: old, NewStart: next, Lines: lines}
	for _, line := range lines {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "-") {
			h.OldLines++
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") {
			h.NewLines++
		}
	}
	if h.OldLines == 0 {
		h.OldStart--
	}
	if h.NewLines == 0 {
		h.NewStart--
	}
	h.Header = fmt.Sprintf("@@ -%d,%d +%d,%d @@%s", h.OldStart, h.OldLines,
		h.NewStart, h.NewLines, hunkSuffix(original.Header))
	return h
}

func hunkSuffix(header string) string {
	_, suffix, _ := strings.Cut(header, " @@")
	return suffix
}
