package doctor

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/textx"
	"go.yaml.in/yaml/v4"
)

// Documents checks each prompt Markdown file is UTF-8 with parseable frontmatter; it opens no graph or index.
func Documents(configDir string) Check {
	return NewCheck("documents", "prompts", func(ctx context.Context) []Finding {
		var out []Finding
		for _, name := range []string{"agents", "commands", "rules", "skills"} {
			out = append(out, documentDirectory(ctx, configDir, name)...)
		}
		return out
	})
}

func documentDirectory(ctx context.Context, root, name string) []Finding {
	if _, err := os.Stat(filepath.Join(root, name)); os.IsNotExist(err) {
		return []Finding{finding(StatusSkip, name+": directory is absent", "", "")}
	}
	var out []Finding
	count := 0
	err := filepath.WalkDir(filepath.Join(root, name), func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			out = append(out, finding(StatusWarn, name+": path unreadable", "", ""))
			return nil
		}
		// SKILL.md is left to the prompts check, so one broken skill is reported once.
		if !isPromptDocument(path, entry) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			out = append(out, finding(StatusSkip, rel+": not a regular document", "", ""))
			return nil
		}
		count++
		out = append(out, documentFile(root, rel)...)
		return nil
	})
	if err != nil {
		out = append(out, finding(StatusWarn, name+": document walk incomplete", "", ""))
	}
	st := StatusOK
	if len(out) > 0 {
		st = StatusWarn
	}
	return append([]Finding{finding(st, fmt.Sprintf("%s: %d Markdown documents checked", name, count), "", "")}, out...)
}

func isPromptDocument(path string, entry fs.DirEntry) bool {
	return !entry.IsDir() && strings.EqualFold(filepath.Ext(path), ".md") && entry.Name() != "SKILL.md"
}

func documentFile(root, rel string) []Finding {
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		return []Finding{finding(StatusWarn, rel+": document unreadable", "", "")}
	}
	if !validFrontmatter(raw) {
		return []Finding{finding(StatusFail, rel+": invalid UTF-8 or YAML frontmatter", "", "")}
	}
	return nil
}

func validFrontmatter(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	front, _, present := textx.SplitFrontmatter(text)
	first, _, _ := strings.Cut(text, "\n")
	if strings.TrimRight(first, " \t\r") == "---" && !present {
		return false
	}
	if !present {
		return true
	}
	var value map[string]any
	return yaml.Unmarshal([]byte(front), &value) == nil
}
