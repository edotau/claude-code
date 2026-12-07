package event_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

// A settings.json that wires one event under the wrong key, one with a short timeout, and leaves one out.
func TestHookCatalogWiringReportsEachDisagreement(t *testing.T) {
	cat := event.HookCatalog{Schema: 1, Events: []event.CatalogEvent{
		{Event: "PreToolUse", Modules: []string{"rewrite"}, BudgetMS: 500},
		{Event: "Stop", Modules: []string{"quality"}, BudgetMS: 10000},
		{Event: "SubagentStart", Modules: []string{"spawn"}, BudgetMS: 500},
	}}
	var hooks event.SettingsHooks
	doc := `{"hooks":{
		"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"bin/.hookd PreToolUse"}]}],
		"Stop":[{"hooks":[{"type":"command","command":"bin/.hookd Stop","timeout":2}]}],
		"PostToolUse":[{"matcher":"([","hooks":[{"type":"command","command":"bin/.hookd SubagentStart"}]}],
		"Notification":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
	if err := json.Unmarshal([]byte(doc), &hooks); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, issue := range cat.Wiring(hooks, ".hookd") {
		kinds = append(kinds, string(issue.Kind)+":"+issue.Event)
	}
	slices.Sort(kinds)
	want := []string{"matcher:PostToolUse", "mismatch:PostToolUse", "missing:SubagentStart", "timeout:Stop"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("Wiring kinds = %v, want %v", kinds, want)
	}
	if issues := cat.Wiring(nil, ".hookd"); len(issues) != len(cat.Events) {
		t.Fatalf("empty settings: %d issues, want one missing row per declared event", len(issues))
	}
}
