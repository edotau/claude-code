package diff

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// Collect parses the committed base..head diff in git's file order, keeping each file's raw patch bytes.
func Collect(ctx context.Context, repo, base, head string) ([]FileDiff, error) {
	raw, err := readPatch(ctx, repo, base, head)
	if err != nil {
		return nil, err
	}
	return ParsePatch(raw)
}

// readPatch disables external diff drivers and textconv so the bytes match what git patch-id and reviewers see.
func readPatch(ctx context.Context, repo, base, head string) (string, error) {
	for _, rev := range []string{base, head} {
		if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\x00 \t\n") {
			return "", fmt.Errorf("invalid revision %q", rev)
		}
	}
	args := []string{"-C", repo, "-c", "diff.external=", "diff", "--no-ext-diff", "--no-textconv",
		"--src-prefix=a/", "--dst-prefix=b/", "--no-color", "-U3", "--no-relative", base + ".." + head, "--"}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: args})
	if err != nil {
		return "", fmt.Errorf("read diff in %q: %w; %s", repo, err, strings.TrimSpace(string(result.Stderr)))
	}
	return string(result.Stdout), nil
}

// DefaultShardBytes is the prompt budget Shard uses when the caller passes a nonpositive maxBytes.
const DefaultShardBytes = 64 << 10

// DiffShard is one reviewer-sized slice; Bytes counts patch bytes only, and Dirs lists its directories in order.
type DiffShard struct {
	Dirs  []string   `json:"dirs"`
	Files []FileDiff `json:"files"`
	Bytes int        `json:"bytes"`
}

type dirGroup struct {
	dir   string
	files []FileDiff
	size  int
}

// Shard keeps each directory whole when it fits; oversized ones split between hunks or lines, never mid-line.
func Shard(diffs []FileDiff, maxBytes int) []DiffShard {
	if maxBytes <= 0 {
		maxBytes = DefaultShardBytes
	}
	var shards []DiffShard
	var current DiffShard
	for _, group := range groupByDir(diffs) {
		if current.Bytes > 0 && group.size > maxBytes-current.Bytes {
			shards, current = append(shards, current), DiffShard{}
		}
		if group.size <= maxBytes-current.Bytes {
			current.add(group.dir, group.files...)
			continue
		}
		parts := packBudget(group.files, maxBytes)
		for i, part := range parts {
			current.add(group.dir, part...)
			if i < len(parts)-1 {
				shards, current = append(shards, current), DiffShard{}
			}
		}
	}
	if len(current.Files) > 0 {
		shards = append(shards, current)
	}
	return shards
}

func (s *DiffShard) add(dir string, files ...FileDiff) {
	if len(s.Dirs) == 0 || s.Dirs[len(s.Dirs)-1] != dir {
		s.Dirs = append(s.Dirs, dir)
	}
	for _, file := range files {
		s.Files = append(s.Files, file)
		s.Bytes += len(fileRaw(file))
	}
}

// groupByDir sorts directories for stable shards while keeping git's file order inside each directory.
func groupByDir(diffs []FileDiff) []dirGroup {
	byDir := make(map[string]*dirGroup)
	var dirs []string
	for _, diff := range diffs {
		name := diff.NewPath
		if name == "" {
			name = diff.OldPath
		}
		dir := path.Dir(name)
		group, ok := byDir[dir]
		if !ok {
			group = &dirGroup{dir: dir}
			byDir[dir] = group
			dirs = append(dirs, dir)
		}
		group.files = append(group.files, diff)
		group.size += len(fileRaw(diff))
	}
	slices.Sort(dirs)
	groups := make([]dirGroup, 0, len(dirs))
	for _, dir := range dirs {
		groups = append(groups, *byDir[dir])
	}
	return groups
}

// packBudget preserves order, budgets Raw bytes and treats nonpositive budgets as unbounded.
func packBudget(diffs []FileDiff, maxBytes int) [][]FileDiff {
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
	diff.Hunks, diff.Added, diff.Removed = hunks, 0, 0
	var raw strings.Builder
	raw.WriteString(meta)
	for _, hunk := range hunks {
		raw.WriteString(hunkRaw(hunk))
		for _, line := range hunk.Lines {
			if strings.HasPrefix(line, "+") {
				diff.Added++
			} else if strings.HasPrefix(line, "-") {
				diff.Removed++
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
