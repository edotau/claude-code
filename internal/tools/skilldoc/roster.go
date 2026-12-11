package skilldoc

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// ParseRoster decodes one agents/*.md file's YAML frontmatter and Markdown body into a typed subagents.RosterEntry.
func ParseRoster(filePath string, raw []byte) (subagents.RosterEntry, error) {
	front, body, present := textx.SplitFrontmatter(strings.TrimPrefix(string(raw), "\ufeff"))
	if !present {
		return subagents.RosterEntry{Path: filePath}, fmt.Errorf("roster %s: missing YAML frontmatter", filepath.Base(filePath))
	}
	var entry subagents.RosterEntry
	if err := yaml.Unmarshal([]byte(front), &entry); err != nil {
		return subagents.RosterEntry{Path: filePath}, fmt.Errorf("roster %s: invalid YAML: %w", filepath.Base(filePath), err)
	}
	entry.SystemPrompt = strings.TrimSpace(body)
	entry.Path = filePath
	return entry, nil
}

// StripRelaySection removes any Relay Dispatch H2 section from a roster Markdown body for terminal leaf runs.
func StripRelaySection(body string) string {
	return (subagents.RosterEntry{SystemPrompt: body}).LeafSystemPrompt()
}

// LoadRoster reads every *.md file in agentsDir sorted by name and returns parsed entries plus per-file parse errors.
func LoadRoster(agentsDir string) ([]subagents.RosterEntry, []error) {
	dirEntries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil, []error{fmt.Errorf("read agents dir %s: %w", agentsDir, err)}
	}
	var entries []subagents.RosterEntry
	var errs []error
	for _, de := range dirEntries {
		if de.IsDir() || !strings.EqualFold(filepath.Ext(de.Name()), ".md") {
			continue
		}
		p := filepath.Join(agentsDir, de.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("read %s: %w", de.Name(), err))
			continue
		}
		entry, err := ParseRoster(p, raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b subagents.RosterEntry) int { return strings.Compare(a.Name, b.Name) })
	return entries, errs
}
