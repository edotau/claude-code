package tui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	// DefaultGroup is used when an Item omits an explicit group heading.
	DefaultGroup = "COMMANDS"
	// MaxMenuWidth is the hard upper bound on rendered menu line width.
	MaxMenuWidth  = DefaultWidth
	rowIndent     = "  "
	colGap        = "  "
	defaultPrompt = "Select command"
)

// Selection errors returned by Choose.
var (
	ErrEmptyItems    = errors.New("tui: empty item list")
	ErrNoInput       = errors.New("tui: no selection input")
	ErrInvalidChoice = errors.New("tui: invalid selection")
)

// Item describes one selectable or printable CLI command entry.
type Item struct {
	Group   string `json:"group,omitempty"`
	Command string `json:"command"`
	Summary string `json:"summary"`
}

// GroupSection holds all items belonging to a single menu group in display order.
type GroupSection struct {
	Name  string `json:"name"`
	Items []Item `json:"items"`
}

// DefaultItems is the owner-facing catalog in display order: groups by importance, never sorted A to Z.
func DefaultItems() []Item {
	return []Item{
		{Group: "PROVIDERS", Command: "anthropic", Summary: "start Claude Code on Anthropic or an Anthropic profile"},
		{Group: "PROVIDERS", Command: "databricks", Summary: "Databricks profiles, check and login"},
		{Group: "PROVIDERS", Command: "gateway", Summary: "resolve model routes and loopback proxy"},
		{Group: "AGENTS", Command: "claude", Summary: "start Claude Code on its own login or a provider profile"},
		{Group: "AGENTS", Command: "codex", Summary: "start the Codex CLI on its own login or a provider profile"},
		{Group: "AGENTS", Command: "copilot", Summary: "start the Copilot CLI on its own login or a provider profile"},
		{Group: "AGENTS", Command: "desktop", Summary: "open Claude Code, Antigravity or Codex in Desktop, IDE or VS Code"},
		{Group: "AGENTS", Command: "gemini", Summary: "start agy (Gemini) on its own login or a provider profile"},
		{Group: "AGENTS", Command: "opencode", Summary: "start OpenCode on its own login or a provider profile"},
		{Group: "AUTH", Command: "network", Summary: "web search, page fetch and browser open/status"},
		{Group: "AUTH", Command: "remote", Summary: "list, probe and run commands over tailnet ssh"},
		{Group: "AUTH", Command: "tailscale", Summary: "tailnet status, machines, exit node and routes"},
		{Group: "AUTH", Command: "vault", Summary: "sealed secrets, env pins and overlays"},
		{Group: "DIAGNOSTICS", Command: "clean", Summary: "sweep stale temp, socket, pid and cache state"},
		{Group: "DIAGNOSTICS", Command: "doctor", Summary: "read-only health checks (paths, vault, mask)"},
		{Group: "DIAGNOSTICS", Command: "usage", Summary: "token/cost ledger reports and transcript sync"},
		{Group: "SETTINGS", Command: "configure", Summary: "settings fmt/backup/restore, theme, editors"},
		{Group: "SETTINGS", Command: "install", Summary: "build binaries, seed settings and create links"},
		{Group: "SETTINGS", Command: "storage", Summary: "mount the encrypted Drive vault read-only"},
	}
}

// ByGroup partitions items into ordered sections preserving first-seen group order.
func ByGroup(items []Item) []GroupSection {
	if len(items) == 0 {
		return nil
	}
	indexByGroup := make(map[string]int, len(items))
	var sections []GroupSection
	for _, item := range items {
		group := normalizeGroup(item.Group)
		item.Group = group
		idx, exists := indexByGroup[group]
		if !exists {
			idx = len(sections)
			indexByGroup[group] = idx
			sections = append(sections, GroupSection{Name: group})
		}
		sections[idx].Items = append(sections[idx].Items, item)
	}
	return sections
}

// Find looks up an item by command name (exact match first, then case-insensitive).
func Find(items []Item, command string) (Item, bool) {
	target := strings.TrimSpace(command)
	if target == "" {
		return Item{}, false
	}
	for _, item := range items {
		if item.Command == target {
			return item, true
		}
	}
	for _, item := range items {
		if strings.EqualFold(item.Command, target) {
			return item, true
		}
	}
	return Item{}, false
}

// RenderMenu formats items as a grouped menu within width columns (capped at 80) using ansi.Theme.
func RenderMenu(items []Item, width int, color bool) string {
	return RenderMenuWithTheme(items, width, ansi.Theme{Enabled: color, Palette: ansi.DefaultPalette()})
}

// RenderMenuWithTheme formats items as a grouped menu using the supplied ansi.Theme.
func RenderMenuWithTheme(items []Item, width int, theme ansi.Theme) string {
	sections := ByGroup(items)
	if len(sections) == 0 {
		return ""
	}
	limit := clampWidth(width, MaxMenuWidth, MaxMenuWidth)
	cmdWidth := commandWidth(items, limit, len(rowIndent))
	last, row := float64(max(len(items)-1, 1)), 0 // each command takes its row's colour down the gradient
	var b strings.Builder
	for i, sec := range sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(theme.Heading(textx.Truncate(cleanLine(sec.Name), limit)))
		b.WriteByte('\n')
		for _, item := range sec.Items {
			writeItemRow(&b, rowIndent, len(rowIndent), item, cmdWidth, limit, theme.Pin(float64(row)/last))
			row++
		}
	}
	return b.String()
}

// Choose renders a numbered menu to out and reads a selection from in (TTY or line-reader).
func Choose(in io.Reader, out io.Writer, prompt string, items []Item) (Item, error) {
	if len(items) == 0 {
		return Item{}, ErrEmptyItems
	}
	if in == nil {
		return Item{}, ErrNoInput
	}
	if out == nil {
		out = io.Discard
	}
	theme := ansi.ThemeFor(out)
	if _, err := io.WriteString(out, RenderNumbered(items, MaxMenuWidth, theme)); err != nil {
		return Item{}, err
	}
	if _, err := io.WriteString(out, formatPrompt(prompt, len(items), theme)); err != nil {
		return Item{}, err
	}
	line, err := readLine(in)
	if err != nil {
		return Item{}, err
	}
	return resolveChoice(line, items)
}

// RenderNumbered renders items as a 1-indexed list within width columns using theme.
func RenderNumbered(items []Item, width int, theme ansi.Theme) string {
	if len(items) == 0 {
		return ""
	}
	limit := clampWidth(width, MaxMenuWidth, MaxMenuWidth)
	numWidth := len(strconv.Itoa(len(items)))
	prefixLen := len(rowIndent) + numWidth + 3 // "  [N] "
	cmdWidth := commandWidth(items, limit, prefixLen)
	var b strings.Builder
	lastGroup := ""
	for i, item := range items {
		group := normalizeGroup(item.Group)
		if group != lastGroup {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(theme.Heading(textx.Truncate(cleanLine(group), limit)))
			b.WriteByte('\n')
			lastGroup = group
		}
		rowTheme := theme.Pin(float64(i) / float64(max(len(items)-1, 1)))
		prefix := rowIndent + rowTheme.Dim(fmt.Sprintf("[%*d]", numWidth, i+1)) + " "
		writeItemRow(&b, prefix, prefixLen, item, cmdWidth, limit, rowTheme)
	}
	return b.String()
}

func commandWidth(items []Item, limit, prefixLen int) int {
	width := 4
	for _, item := range items {
		if n := utf8.RuneCountInString(cleanLine(item.Command)); n > width {
			width = n
		}
	}
	return min(width, max(4, (limit-prefixLen-len(colGap))/2))
}

func writeItemRow(b *strings.Builder, prefix string, prefixLen int, item Item, cmdWidth, limit int, theme ansi.Theme) {
	cmd := textx.Truncate(cleanLine(item.Command), cmdWidth)
	summary := cleanLine(item.Summary)
	b.WriteString(prefix)
	b.WriteString(theme.Cyan(cmd))
	if summary == "" {
		b.WriteByte('\n')
		return
	}
	pad := strings.Repeat(" ", max(0, cmdWidth-utf8.RuneCountInString(cmd)))
	summaryLimit := max(1, limit-prefixLen-cmdWidth-len(colGap))
	b.WriteString(pad)
	b.WriteString(colGap)
	b.WriteString(textx.Truncate(summary, summaryLimit))
	b.WriteByte('\n')
}

func formatPrompt(prompt string, count int, theme ansi.Theme) string {
	label := cleanLine(prompt)
	if label == "" {
		label = defaultPrompt
	}
	return "\n" + theme.Bold(label) + " " + theme.Dim(fmt.Sprintf("[1-%d]", count)) + ": "
}

func readLine(in io.Reader) (string, error) {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", err
		}
		return "", ErrNoInput
	}
	return strings.TrimSpace(scanner.Text()), nil
}

func resolveChoice(input string, items []Item) (Item, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return Item{}, ErrNoInput
	}
	unwrapped := strings.TrimPrefix(strings.TrimSuffix(trimmed, "]"), "[")
	if idx, err := strconv.Atoi(strings.TrimSpace(unwrapped)); err == nil {
		if idx >= 1 && idx <= len(items) {
			return items[idx-1], nil
		}
		return Item{}, fmt.Errorf("%w: %q out of range 1..%d", ErrInvalidChoice, input, len(items))
	}
	if item, ok := Find(items, trimmed); ok {
		return item, nil
	}
	return Item{}, fmt.Errorf("%w: %q", ErrInvalidChoice, input)
}

func normalizeGroup(group string) string {
	if g := strings.TrimSpace(group); g != "" {
		return g
	}
	return DefaultGroup
}
