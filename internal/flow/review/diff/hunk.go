// Package diff assembles review patches and graph context without parsing Go source itself.
package diff

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Hunk keeps the complete @@ header and prefixed body lines, without their terminating newlines.
type Hunk struct {
	OldStart int      `json:"old_start"`
	OldLines int      `json:"old_lines"`
	NewStart int      `json:"new_start"`
	NewLines int      `json:"new_lines"`
	Header   string   `json:"header"`
	Lines    []string `json:"lines"`
}

// FileDiff paths are repository-relative; an absent side is empty, never /dev/null.
type FileDiff struct {
	OldPath string `json:"old_path"`
	NewPath string `json:"new_path"`
	Status  string `json:"status"` // A, M, D or R; mode-only and type changes are M.
	Binary  bool   `json:"binary"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Hunks   []Hunk `json:"hunks"`
	Raw     string `json:"raw"`
}

var unifiedHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(?:.*)$`)

// ParsePatch splits a git diff into per-file records; binary, rename and mode-only sections parse without hunks.
func ParsePatch(raw string) ([]FileDiff, error) {
	var diffs []FileDiff
	for raw != "" {
		if !strings.HasPrefix(raw, "diff --git ") {
			return nil, fmt.Errorf("expected git diff header, got %q", strings.SplitN(raw, "\n", 2)[0])
		}
		end := strings.Index(raw, "\ndiff --git ")
		if end < 0 {
			end = len(raw)
		} else {
			end++
		}
		diff, err := parseFileDiff(raw[:end])
		if err != nil {
			return nil, err
		}
		diffs = append(diffs, diff)
		raw = raw[end:]
	}
	return diffs, nil
}

func parseFileDiff(raw string) (FileDiff, error) {
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	old, next, err := headerPaths(strings.TrimPrefix(lines[0], "diff --git "))
	diff := FileDiff{OldPath: old, NewPath: next, Status: "M", Raw: raw}
	if err != nil {
		return diff, err
	}
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "@@ ") {
			hunk, err := parseHunkHeader(line)
			if err != nil {
				return diff, err
			}
			diff.Hunks = append(diff.Hunks, hunk)
		} else if len(diff.Hunks) > 0 {
			i := len(diff.Hunks) - 1
			diff.Hunks[i].Lines = append(diff.Hunks[i].Lines, line)
		} else if err := parseMetadata(&diff, line); err != nil {
			return diff, err
		}
	}
	for _, hunk := range diff.Hunks {
		added, deleted, err := validateHunk(hunk)
		if err != nil {
			return diff, fmt.Errorf("parse %q: %w", diff.NewPath, err)
		}
		diff.Added += added
		diff.Removed += deleted
	}
	return diff, nil
}

func parseHunkHeader(line string) (Hunk, error) {
	match := unifiedHeader.FindStringSubmatch(line)
	if match == nil {
		return Hunk{}, fmt.Errorf("invalid unified hunk header %q", line)
	}
	values := [4]int{0, 1, 0, 1}
	for i, text := range match[1:5] {
		if text == "" {
			continue
		}
		n, err := strconv.Atoi(text)
		if err != nil {
			return Hunk{}, fmt.Errorf("invalid hunk coordinate %q: %w", text, err)
		}
		values[i] = n
	}
	return Hunk{OldStart: values[0], OldLines: values[1], NewStart: values[2], NewLines: values[3], Header: line}, nil
}

func validateHunk(h Hunk) (int, int, error) {
	added, deleted, context := 0, 0, 0
	for i, line := range h.Lines {
		if line == "\\ No newline at end of file" && i > 0 {
			continue
		}
		if line == "" {
			return 0, 0, fmt.Errorf("unprefixed empty line in %q", h.Header)
		}
		switch line[0] {
		case '+':
			added++
		case '-':
			deleted++
		case ' ':
			context++
		default:
			return 0, 0, fmt.Errorf("invalid hunk body line %q", line)
		}
	}
	if deleted+context != h.OldLines || added+context != h.NewLines {
		return 0, 0, fmt.Errorf("hunk line counts disagree with %q", h.Header)
	}
	return added, deleted, nil
}

func parseMetadata(diff *FileDiff, line string) error {
	var target *string
	var prefix string
	switch {
	case strings.HasPrefix(line, "new file mode "):
		diff.Status, diff.OldPath = "A", ""
	case strings.HasPrefix(line, "deleted file mode "):
		diff.Status, diff.NewPath = "D", ""
	case strings.HasPrefix(line, "rename from "):
		diff.Status, target, prefix = "R", &diff.OldPath, "rename from "
	case strings.HasPrefix(line, "rename to "):
		diff.Status, target, prefix = "R", &diff.NewPath, "rename to "
	case strings.HasPrefix(line, "--- "):
		target, prefix = &diff.OldPath, "--- "
	case strings.HasPrefix(line, "+++ "):
		target, prefix = &diff.NewPath, "+++ "
	case line == "GIT binary patch", strings.HasPrefix(line, "Binary files "):
		diff.Binary = true
	}
	if target == nil {
		return nil
	}
	value, err := gitPath(strings.TrimSuffix(strings.TrimPrefix(line, prefix), "\t"))
	if err != nil {
		return err
	}
	*target = metadataPath(value, prefix)
	return nil
}

func metadataPath(value, prefix string) string {
	switch prefix {
	case "--- ":
		value = strings.TrimPrefix(value, "a/")
	case "+++ ":
		value = strings.TrimPrefix(value, "b/")
	default:
		return value
	}
	if value == "/dev/null" {
		return ""
	}
	return value
}

func gitPath(raw string) (string, error) {
	if strings.HasPrefix(raw, `"`) {
		value, err := strconv.Unquote(raw)
		if err != nil {
			return "", fmt.Errorf("decode git path %q: %w", raw, err)
		}
		return value, nil
	}
	return raw, nil
}

// Unquoted git paths may contain spaces; ordinary edits repeat the path and renames supply explicit metadata.
func headerPaths(header string) (string, string, error) {
	if strings.HasPrefix(header, `"`) {
		return quotedHeaderPaths(header)
	}
	fallback := -1
	for i := 0; i < len(header); i++ {
		if !strings.HasPrefix(header[i:], " b/") && !strings.HasPrefix(header[i:], ` "b/`) {
			continue
		}
		if fallback < 0 {
			fallback = i
		}
		old, next, err := pathPair(header[:i], header[i+1:])
		if err == nil && old == next {
			return old, next, nil
		}
	}
	if fallback >= 0 {
		return pathPair(header[:fallback], header[fallback+1:])
	}
	return "", "", fmt.Errorf("invalid diff path header %q", header)
}

func quotedHeaderPaths(header string) (string, string, error) {
	end := quotedPathEnd(header)
	if end < 0 || end+1 >= len(header) || header[end+1] != ' ' {
		return "", "", fmt.Errorf("invalid quoted diff header %q", header)
	}
	return pathPair(header[:end+1], header[end+2:])
}

func quotedPathEnd(text string) int {
	for i := 1; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

func pathPair(old, next string) (string, string, error) {
	old, err := gitPath(old)
	if err != nil {
		return "", "", err
	}
	next, err = gitPath(next)
	if err != nil {
		return "", "", err
	}
	if !strings.HasPrefix(old, "a/") || !strings.HasPrefix(next, "b/") {
		return "", "", errors.New("diff paths lack a/ and b/ prefixes")
	}
	return strings.TrimPrefix(old, "a/"), strings.TrimPrefix(next, "b/"), nil
}
