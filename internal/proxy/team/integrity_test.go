package team

import (
	"slices"
	"testing"
	"time"
)

func TestOfAndLifetime(t *testing.T) {
	if got := Of(Facts{Interactive: true, Group: true, Lane: true}); got != KindInteractive {
		t.Fatalf("Of interactive priority: got %q", got)
	}
	if got := Of(Facts{Group: true, Memory: true}); got != KindGroup {
		t.Fatalf("Of group priority: got %q", got)
	}
	if got := Of(Facts{Memory: true, Carried: true}); got != KindMemory {
		t.Fatalf("Of memory priority: got %q", got)
	}
	if got := Of(Facts{Carried: true, Nested: true}); got != KindCarried {
		t.Fatalf("Of carried priority: got %q", got)
	}
	if got := Of(Facts{Nested: true, Lane: true}); got != KindNested {
		t.Fatalf("Of nested priority: got %q", got)
	}
	if got := Of(Facts{Lane: true}); got != KindLane {
		t.Fatalf("Of lane: got %q", got)
	}
	if got := Of(Facts{}); got != KindSingle {
		t.Fatalf("Of empty: got %q", got)
	}
	if LifetimeOf(HostRun) != LifeRun || LifetimeOf(HostDetached) != LifeStanding || LifetimeOf(HostAsk) != LifeAsk || LifetimeOf(HostDaemon) != LifeShared {
		t.Fatal("LifetimeOf returned unexpected mapping")
	}
	if got := RefOf(Shared, "abc"); got != "shared@abc" {
		t.Fatalf("RefOf: got %q", got)
	}
}

func TestLoadMergeValidationAndLookup(t *testing.T) {
	empty, err := Load(nil, nil)
	if err != nil || empty.Count() != 1 || empty.For(KindSingle).Name != Shared {
		t.Fatalf("Load(nil, nil): err=%v count=%d", err, empty.Count())
	}
	defaults := []byte(`{"schema":1,"teams":[{"name":"beta","kinds":["lane"],"host":"run","token_budget":100},{"name":"alpha","kinds":["lane"],"host":"detached"}]}`)
	overlay := []byte(`{"schema":1,"teams":[{"name":"beta","kinds":["memory"],"host":"ask","default":true,"token_budget":50}]}`)
	teams, err := Load(defaults, overlay)
	if err != nil {
		t.Fatalf("Load valid: %v", err)
	}
	if got := teams.Names(); !slices.Equal(got, []Name{"alpha", "beta", Shared}) {
		t.Fatalf("Names: got %v", got)
	}
	if row, ok := teams.Get("beta"); !ok || row.Lifetime != LifeAsk || row.TokenBudget != 50 {
		t.Fatalf("overlay did not replace beta: ok=%v row=%+v", ok, row)
	}
	if got := teams.For(KindLane).Name; got != "alpha" {
		t.Fatalf("For(lane): want alpha, got %q", got)
	}
	if got := teams.For(KindSingle).Name; got != "beta" {
		t.Fatalf("For(single) fallback to default: want beta, got %q", got)
	}
	badDocs := []string{
		`{not-json`,
		`{"schema":99,"teams":[]}`,
		`{"schema":1,"teams":[{"name":"","host":"run"}]}`,
		`{"schema":1,"teams":[{"name":"x","host":"run","reserved":17}]}`,
		`{"schema":1,"teams":[{"name":"x","host":"run","token_budget":-1}]}`,
		`{"schema":1,"teams":[{"name":"x","host":"run","overlay":{"runner":"bogus"}}]}`,
		`{"schema":1,"teams":[{"name":"x","host":"unknown"}]}`,
	}
	for _, raw := range badDocs {
		if _, err := Load([]byte(raw), nil); err == nil {
			t.Fatalf("expected error for invalid doc %s", raw)
		}
	}
}

func TestChargeAndDayRollover(t *testing.T) {
	teams, err := Load([]byte(`{"schema":1,"teams":[{"name":"capped","host":"run","token_budget":100}]}`), nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	day := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	teams.now = func() time.Time { return day }

	if teams.Remaining(Shared) != -1 || !teams.Charge(Shared, 9999) {
		t.Fatal("unbounded team should report -1 remaining and always accept charge")
	}
	if !teams.Charge("capped", -50) || teams.Remaining("capped") != 100 {
		t.Fatalf("negative charge should clamp to 0: remaining=%d", teams.Remaining("capped"))
	}
	if !teams.Charge("capped", 60) || teams.Remaining("capped") != 40 {
		t.Fatalf("after 60: remaining=%d", teams.Remaining("capped"))
	}
	if teams.Charge("capped", 50) || teams.Remaining("capped") != 0 {
		t.Fatalf("exceeding budget should report false and floor remaining at 0: remaining=%d", teams.Remaining("capped"))
	}
	day = day.Add(24 * time.Hour)
	if teams.Remaining("capped") != 100 || !teams.Charge("capped", 100) {
		t.Fatalf("day rollover did not reset spend: remaining=%d", teams.Remaining("capped"))
	}
}
