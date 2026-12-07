package menu

import (
	"testing"
)

func TestByGroupFilterAndFind(t *testing.T) {
	if got := ByGroup(nil); got != nil {
		t.Fatalf("ByGroup(nil) = %v, want nil", got)
	}
	items := []Item{
		{Group: "CORE", Command: "vault", Summary: "secrets"},
		{Group: "", Command: "misc", Summary: "ungrouped"},
		{Group: "CORE", Command: "gateway", Summary: "routes"},
	}
	sections := ByGroup(items)
	if len(sections) != 2 || sections[0].Name != "CORE" || len(sections[0].Items) != 2 || sections[1].Name != DefaultGroup {
		t.Fatalf("unexpected sections: %+v", sections)
	}
	if filtered := FilterGroup(items, "core"); len(filtered) != 2 {
		t.Errorf("FilterGroup(core) len = %d, want 2", len(filtered))
	}
	if FilterGroup(items, " ") != nil {
		t.Error("FilterGroup blank should return nil")
	}
	if item, ok := Find(items, "VAULT"); !ok || item.Command != "vault" {
		t.Errorf("Find(VAULT) = (%+v, %v), want vault", item, ok)
	}
	if _, ok := Find(items, "missing"); ok {
		t.Error("Find(missing) = true, want false")
	}
	seen := map[string]bool{}
	for _, it := range DefaultItems() {
		if it.Command == "" || seen[it.Command] {
			t.Fatalf("DefaultItems invalid or duplicate command %q", it.Command)
		}
		seen[it.Command] = true
	}
}
