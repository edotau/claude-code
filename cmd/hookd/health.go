package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// faultWindow bounds how far back a session start looks, so one old error is not repeated for days.
const faultWindow = 24 * time.Hour

// describeHooks builds the catalog of every event at least one module runs for, in canonical order.
func describeHooks(stateDir, configDir, agent string) (event.HookCatalog, []string) {
	cat := event.HookCatalog{Schema: event.HookCatalogSchema, Events: []event.CatalogEvent{}}
	var warnings []string
	for _, ev := range event.HookEvent("").Known() {
		row, warns := wireRunnerForEvent(stateDir, configDir, agent, ev).Describe(ev)
		warnings = append(warnings, warns...)
		if len(row.Modules) > 0 {
			cat.Events = append(cat.Events, row)
		}
	}
	return cat, warnings
}

func printCatalog(stdout, stderr io.Writer, stateDir, configDir, agent string) {
	cat, warnings := describeHooks(stateDir, configDir, agent)
	for _, warning := range warnings {
		warn(stderr, "%s", warning)
	}
	doc, err := json.Marshal(cat)
	if err != nil {
		warn(stderr, "describe: %v", err)
		return
	}
	emit(stdout, stderr, append(doc, '\n'))
}

// startNotice is the SessionStart note: the wiring findings, then the mods line when the session lacks the mods.
func startNotice(stateDir, configDir string, now time.Time) string {
	lines := []string{healthNotice(stateDir, configDir, now), modsNotice(configDir)}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// modsNotice is the line for an interactive session whose plugin folders lack the mods; "" for any other session.
func modsNotice(configDir string) string {
	if os.Getenv("CLAUDE_CODE_ENTRYPOINT") != "cli" || paths.ModsOffered(configDir) {
		return ""
	}
	if _, err := os.Stat(filepath.Join(configDir, "mods", ".claude-plugin", "plugin.json")); err != nil {
		return ""
	}
	return "mods not loaded: this session was not started through " + filepath.Join(configDir, "bin", "claude") +
		", so the dispatch band is off; claude-code agents dashboard --tree --status running lists dispatches"
}

// healthNotice tells a starting session what it would otherwise find out late: unwired events and module errors.
func healthNotice(stateDir, configDir string, now time.Time) string {
	var parts []string
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	if raw, err := os.ReadFile(filepath.Join(configDir, "settings.json")); err == nil {
		var hooks event.SettingsHooks
		if json.Unmarshal(raw, &hooks) == nil {
			cat, _ := describeHooks(stateDir, configDir, "")
			for _, issue := range cat.Wiring(hooks, filepath.Base(self)) {
				parts = append(parts, issue.Event+": "+issue.Detail)
			}
		}
	}
	if note := faultNote(stateDir, self, now); note != "" {
		parts = append(parts, note)
	}
	if len(parts) == 0 {
		return ""
	}
	return "hooks: " + strings.Join(parts, "; ") + " (claude-code doctor hooks)"
}

// faultNote counts module errors since this binary was built, within faultWindow, and quotes the latest.
func faultNote(stateDir, self string, now time.Time) string {
	since := now.Add(-faultWindow)
	if info, err := os.Stat(self); err == nil && info.ModTime().After(since) {
		since = info.ModTime()
	}
	var faults []telemetry.Event
	for _, day := range []time.Time{now.Add(-faultWindow), now} {
		rows, err := telemetry.NewRecorder(telemetryPath(stateDir, day)).HookFaults(since)
		if err != nil {
			continue // the day's rows are a report; an unreadable file leaves them out
		}
		faults = append(faults, rows...)
	}
	if len(faults) == 0 {
		return ""
	}
	last := faults[len(faults)-1]
	detail := last.Detail
	if detail == "" {
		detail = last.Error
	}
	return fmt.Sprintf("%d module errors since this build, latest %s %s: %s", len(faults), last.SubKind, last.Name, detail)
}
