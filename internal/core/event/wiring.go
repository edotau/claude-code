package event

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// HookCatalogSchema is the layout of the document the hook binary prints for --describe.
const HookCatalogSchema = 1

// HookCatalog lists, per event, the modules the hook binary runs and the time they may take together.
type HookCatalog struct {
	Schema int            `json:"schema"`
	Events []CatalogEvent `json:"events"`
}

// CatalogEvent is one event's modules in run order; BudgetMS is the sum of their deadlines.
type CatalogEvent struct {
	Event    HookEvent `json:"event"`
	Modules  []string  `json:"modules"`
	BudgetMS int64     `json:"budget_ms"`
}

// SettingsHook is one command entry of a settings.json hooks block; Timeout is in seconds, zero when unset.
type SettingsHook struct {
	Event   string
	Matcher string
	Type    string
	Command string
	Timeout float64
}

// SettingsHooks is the hooks block of a settings.json document, flattened in event order.
type SettingsHooks []SettingsHook

// UnmarshalJSON reads a whole settings.json document; one without a hooks block yields no entries.
func (s *SettingsHooks) UnmarshalJSON(raw []byte) error {
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string  `json:"type"`
				Command string  `json:"command"`
				Timeout float64 `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("settings hooks: %w", err)
	}
	var out SettingsHooks
	for _, name := range slices.Sorted(maps.Keys(doc.Hooks)) {
		for _, group := range doc.Hooks[name] {
			for _, h := range group.Hooks {
				out = append(out, SettingsHook{
					Event: name, Matcher: group.Matcher, Type: h.Type, Command: h.Command, Timeout: h.Timeout,
				})
			}
		}
	}
	*s = out
	return nil
}

// WiringKind is how settings.json and the hook binary disagree: missing, mismatch, undeclared, matcher, timeout.
type WiringKind string

const (
	WiringMissing    WiringKind = "missing"
	WiringMismatch   WiringKind = "mismatch"
	WiringUndeclared WiringKind = "undeclared"
	WiringMatcher    WiringKind = "matcher"
	WiringTimeout    WiringKind = "timeout"
)

// WiringIssue is one report line about how settings.json wires the hook binary; it never blocks anything.
type WiringIssue struct {
	Kind   WiringKind `json:"kind"`
	Event  string     `json:"event"`
	Detail string     `json:"detail"`
}

// Wiring compares the catalog with the settings entries that run binary (its base name, such as ".hookd").
func (cat HookCatalog) Wiring(hooks SettingsHooks, binary string) []WiringIssue {
	declared := map[string]CatalogEvent{}
	for _, ev := range cat.Events {
		declared[string(ev.Event)] = ev
	}
	wired := map[string]bool{}
	var issues []WiringIssue
	for _, h := range hooks {
		arg, ok := h.EventArg(binary)
		if !ok {
			continue
		}
		wired[arg] = wired[arg] || arg == h.Event
		issues = append(issues, h.issues(arg, declared)...)
	}
	for _, ev := range cat.Events {
		if !wired[string(ev.Event)] {
			detail := "no " + binary + " entry; modules that never run: " + strings.Join(ev.Modules, ", ")
			issues = append(issues, WiringIssue{Kind: WiringMissing, Event: string(ev.Event), Detail: detail})
		}
	}
	return issues
}

func (h SettingsHook) issues(arg string, declared map[string]CatalogEvent) []WiringIssue {
	var issues []WiringIssue
	add := func(kind WiringKind, detail string) {
		issues = append(issues, WiringIssue{Kind: kind, Event: h.Event, Detail: detail})
	}
	if arg != h.Event {
		add(WiringMismatch, "entry under "+h.Event+" runs the hook binary for "+arg)
	}
	ev, ok := declared[arg]
	if !ok {
		add(WiringUndeclared, "no module declares "+arg+"; the entry does nothing")
	}
	if h.Matcher != "" && h.Matcher != "*" {
		re, err := regexp.Compile(h.Matcher)
		if err != nil {
			add(WiringMatcher, "matcher "+h.Matcher+" is not a valid pattern: "+err.Error())
		} else if ok && h.narrowMatcher(arg, ev.Modules, re) {
			add(WiringMatcher, "matcher "+h.Matcher+" omits lookup or MCP tools needed by "+arg+" modules")
		}
	}
	if ok && h.Timeout > 0 && h.Timeout*1000 < float64(ev.BudgetMS) {
		add(WiringTimeout, fmt.Sprintf("timeout %g s is below the modules' deadlines, %.1f s", h.Timeout, float64(ev.BudgetMS)/1000))
	}
	return issues
}

func (h SettingsHook) narrowMatcher(arg string, modules []string, re *regexp.Regexp) bool {
	if arg == string(PreToolUse) && slices.Contains(modules, "guide") {
		return !re.MatchString("Read") || !re.MatchString("Grep") || !re.MatchString("Glob") ||
			!re.MatchString("mcp__harness-mods__run_goroutines")
	}
	if arg == string(PostToolUse) && slices.Contains(modules, "mask") {
		return !re.MatchString("Read") || !re.MatchString("mcp__harness-mods__run_goroutines")
	}
	return false
}

// EventArg returns the event the command passes to binary; ok is false when the command does not run it.
func (h SettingsHook) EventArg(binary string) (string, bool) {
	segments, err := shell.SplitSegments(h.Command)
	if err != nil {
		return "", false
	}
	for _, seg := range segments {
		u := shell.Unwrap(seg.Words)
		if filepath.Base(u.Program) != binary {
			continue
		}
		for _, arg := range u.Args {
			if !strings.HasPrefix(arg, "-") {
				return arg, true
			}
		}
		return "", true
	}
	return "", false
}
