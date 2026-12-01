package providers

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/vault"
)

func TestRoutingOverlayMergesWeightsCellsAndOpencode(t *testing.T) {
	overlay := []byte(`{"routing": {
		"weights": {"price": 0.3, "headroom": 0.7},
		"cells": {"opencode": {"sonnet": {"model": "opencode-go/y"}}},
		"opencode": {"ladder": ["openai"], "workRepoMarkers": ["git.corp.example"], "freeTiers": ["haiku"], "freeFirstOutput": "45s"}
	}}`)
	reg, err := Parse(assets.ProviderDefaults(), overlay)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Routing.Weights["price"] != 0.3 || reg.Routing.Weights["headroom"] != 0.7 {
		t.Errorf("weights = %v", reg.Routing.Weights)
	}
	if c := reg.Routing.Cells["opencode"]["sonnet"]; c.Model != "opencode-go/y" {
		t.Errorf("cells = %+v", c)
	}
	checkMergedOpencode(t, reg.Routing.Opencode)
}

func TestRoutingSpendCapMerge(t *testing.T) {
	reg, err := Parse(assets.ProviderDefaults(), []byte(`{"routing":{"spendCap":{"dayUSD":5}}}`))
	if err != nil {
		t.Fatal(err)
	}
	c := reg.Routing.SpendCap
	if c.DayUSD == nil || *c.DayUSD != 5 || c.SessionUSD != nil || !c.On() {
		t.Errorf("spendCap = %+v, want dayUSD 5 only", c)
	}
	if _, err := Parse(assets.ProviderDefaults(), []byte(`{"routing":{"spendCap":{"sessionUSD":0}}}`)); err == nil ||
		!strings.Contains(err.Error(), "spendCap.sessionUSD") {
		t.Errorf("zero cap: err = %v, want spendCap.sessionUSD", err)
	}
}

func TestValidateRouteWeightsLatencyOptional(t *testing.T) {
	for name, tc := range map[string]struct {
		w    map[string]float64
		fail bool
	}{
		"two-weight overlay loads": {map[string]float64{"price": 0.5, "headroom": 0.5}, false},
		"three weights":            {map[string]float64{"price": 0.4, "headroom": 0.4, "latency": 0.2}, false},
		"unknown name":             {map[string]float64{"price": 0.5, "headroom": 0.4, "speed": 0.1}, true},
		"missing headroom":         {map[string]float64{"price": 1}, true},
	} {
		if err := ValidateRouteWeights(tc.w); (err != nil) != tc.fail {
			t.Errorf("%s: err = %v, want fail=%v", name, err, tc.fail)
		}
	}
}

// checkMergedOpencode asserts the opencode.* fields of the routing overlay above landed whole.
func checkMergedOpencode(t *testing.T, oc OpencodeRouting) {
	t.Helper()
	if ladder := oc.LadderOrder(); len(ladder) != 1 || ladder[0] != "openai" {
		t.Errorf("ladder = %v", ladder)
	}
	if m := oc.Markers(); len(m) != 1 || m[0] != "git.corp.example" {
		t.Errorf("workRepoMarkers = %v", m)
	}
	if oc.FreeTierOK("sonnet") || !oc.FreeTierOK("haiku") {
		t.Errorf("freeTiers = %v, want haiku only", oc.FreeTiers)
	}
	if oc.FirstOutput().String() != "45s" {
		t.Errorf("freeFirstOutput = %v, want 45s", oc.FirstOutput())
	}
}

// TestValidateRejectsOpencodeFreeTiersOpus checks an overlay naming "opus" in freeTiers fails Validate.
func TestValidateRejectsOpencodeFreeTiersOpus(t *testing.T) {
	overlay := []byte(`{"routing": {"opencode": {"freeTiers": ["sonnet", "opus"]}}}`)
	_, err := Parse(assets.ProviderDefaults(), overlay)
	if err == nil || !strings.Contains(err.Error(), `freeTiers cannot include "opus"`) {
		t.Errorf("Parse() = %v, want the freeTiers/opus rule named", err)
	}
}

// TestValidateRejectsBadFreeFirstOutput checks a non-duration or non-positive freeFirstOutput fails Validate.
func TestValidateRejectsBadFreeFirstOutput(t *testing.T) {
	for _, bad := range []string{"not-a-duration", "-5s", "0s"} {
		overlay := []byte(`{"routing": {"opencode": {"freeFirstOutput": "` + bad + `"}}}`)
		_, err := Parse(assets.ProviderDefaults(), overlay)
		if err == nil || !strings.Contains(err.Error(), "freeFirstOutput") {
			t.Errorf("freeFirstOutput=%q: err = %v, want it to name the rule", bad, err)
		}
	}
}

func TestUpdateRoutingRoundTripsAndKeepsPrev(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if err := UpdateRouting(func(r *Routing) error {
		r.Weights = map[string]float64{"price": 0.4, "headroom": 0.6}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first, err := OverlayDoc()
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateRouting(func(r *Routing) error {
		r.Weights = map[string]float64{"price": 0.1, "headroom": 0.9}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Routing.Weights["price"] != 0.1 {
		t.Errorf("round-tripped weights = %v, want price=0.1", reg.Routing.Weights)
	}
	if err := vault.View(func(tx *vault.Tx) error {
		prev, ok := tx.Get(vault.Overlay, "providers.prev")
		if !ok || prev != string(first) {
			t.Errorf("providers.prev = %q, present %v; want the first write's doc", prev, ok)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An explicitly empty freeTiers (pointer to an empty slice) round-trips, blocks zen-free and survives unrelated edits.
func TestFreeTiersNoneRoundTripsAndSurvivesUnrelatedEdit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	empty := []string{}
	if err := UpdateRouting(func(r *Routing) error {
		r.Opencode.FreeTiers = &empty
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Routing.Opencode.FreeTierOK("sonnet") || reg.Routing.Opencode.FreeTierOK("haiku") {
		t.Errorf("freeTiers=none must block every alias, got FreeTiers=%v", reg.Routing.Opencode.FreeTiers)
	}
	// an unrelated write (weights only) must not revert freeTiers back to nil (unset/default).
	if err := UpdateRouting(func(r *Routing) error {
		r.Weights = map[string]float64{"price": 0.2, "headroom": 0.8}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Routing.Opencode.FreeTiers == nil {
		t.Fatal("an unrelated UpdateRouting write must not clear a previously-set explicit-empty freeTiers")
	}
	if reg.Routing.Opencode.FreeTierOK("sonnet") || reg.Routing.Opencode.FreeTierOK("haiku") {
		t.Errorf("freeTiers=none must still block every alias after an unrelated edit, got %v", reg.Routing.Opencode.FreeTiers)
	}
}

func TestUpdateRoutingRejectsInvalidResult(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	err := UpdateRouting(func(r *Routing) error {
		r.Weights = map[string]float64{"price": 2, "headroom": -1}
		return nil
	})
	if err == nil {
		t.Fatal("an out-of-range weight must fail UpdateRouting")
	}
	if _, err := OverlayDoc(); err == nil {
		t.Error("a rejected UpdateRouting must not create an overlay document")
	}
}

func TestValidateRouteCellsOrderIsDeterministic(t *testing.T) {
	cells := map[string]map[string]RouteCell{"zz": nil, "aa": nil, "mm": nil, "bb": nil, "cc": nil}
	want := validateRouteCells(cells)
	for range 30 {
		if got := validateRouteCells(cells); !slices.Equal(got, want) {
			t.Fatalf("error order varies: %v vs %v", got, want)
		}
	}
	if !slices.IsSorted(want) {
		t.Fatalf("errors not sorted by agent: %v", want)
	}
}

// TestDatabricksLadderParses: the embedded databricks ladder loads and every rung names a roster agent or a provider.
func TestDatabricksLadderParses(t *testing.T) {
	reg, err := Parse(assets.ProviderDefaults(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rungs := reg.Routing.Ladders[LadderDatabricks]
	if len(rungs) == 0 {
		t.Fatalf("no %s ladder in defaults.json", LadderDatabricks)
	}
	for i, g := range rungs {
		if errs := validateRung(reg, g.label(), g); len(errs) > 0 {
			t.Errorf("rung %d %s: %v", i, g.label(), errs)
		}
	}
}

func TestUpdateRoutingNamesUnknownStoredKey(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if err := vault.Update(func(tx *vault.Tx) error {
		return tx.Put(vault.Overlay, "providers", `{"routing": {"wieghts": {"price": 1}}}`)
	}); err != nil {
		t.Fatal(err)
	}
	err := UpdateRouting(func(r *Routing) error { r.Weights = map[string]float64{"price": 1}; return nil })
	if err == nil || !strings.Contains(err.Error(), "wieghts") {
		t.Fatalf("UpdateRouting = %v; want an error naming the unknown key wieghts", err)
	}
}

func TestFormatUSD(t *testing.T) {
	for v, want := range map[float64]string{0.0001: "$0.0001", 0: "$0.00", 0.01: "$0.01", 12.345: "$12.35"} {
		if got := FormatUSD(v); got != want {
			t.Errorf("FormatUSD(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestValidateModelRoutes(t *testing.T) {
	if errs := validateModelRoutes(map[string][]string{"opus": {"databricks:auto", "anthropic:ultra"}}); len(errs) != 0 {
		t.Fatalf("valid routes flagged: %v", errs)
	}
	if errs := validateModelRoutes(map[string][]string{"opus": {"databricks", "nowhere:x", "anthropic:a", "anthropic:a"}}); len(errs) != 3 {
		t.Fatalf("want 3 errors, got %v", errs)
	}
	if errs := validateModelRoutes(map[string][]string{"nomodel": {"databricks:auto"}}); len(errs) != 1 {
		t.Fatalf("unknown model key: want 1 error, got %v", errs)
	}
	if errs := validateModelRoutes(map[string][]string{"opus": {}}); len(errs) != 1 {
		t.Fatalf("empty route list: want 1 error, got %v", errs)
	}
	in := Routing{ModelRoutes: map[string][]string{"opus": {"databricks:auto"}}}
	cp := in.clone()
	cp.ModelRoutes["opus"][0] = "anthropic:x"
	base := Routing{ModelRoutes: map[string][]string{"sonnet": {"anthropic:a"}}}
	applyRoutingOverlay(&base, &in)
	if in.ModelRoutes["opus"][0] != "databricks:auto" || len(base.ModelRoutes) != 1 || base.ModelRoutes["opus"] == nil {
		t.Fatalf("clone or overlay replace broken: in=%v base=%v", in.ModelRoutes, base.ModelRoutes)
	}
}

// An explicit empty classifier list (keywords only) must survive a save and reload, apart from unset.
func TestRoutingClassifierEmptyRoundTrip(t *testing.T) {
	for _, in := range []Routing{{}, {Classifier: []string{}}} {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var out Routing
		if err := json.Unmarshal(b, &out); err != nil || (out.Classifier == nil) != (in.Classifier == nil) {
			t.Fatalf("round trip of %#v via %s = %#v, %v", in.Classifier, b, out.Classifier, err)
		}
	}
}

func TestValidateClassifierOrders(t *testing.T) {
	for _, ok := range [][]string{nil, {}, {ClassifierJev, ClassifierFast}, {ClassifierFast, ClassifierJev}, {ClassifierFast, ClassifierLocal}, {"haiku"}} {
		if errs := validateClassifier(ok); len(errs) != 0 {
			t.Errorf("validateClassifier(%v) = %v, want valid", ok, errs)
		}
	}
	for _, bad := range [][]string{{"unknown"}, {ClassifierFast, ClassifierFast}} {
		if errs := validateClassifier(bad); len(errs) == 0 {
			t.Errorf("validateClassifier(%v) = nil, want error", bad)
		}
	}
}

func TestValidatePoolAndEffective(t *testing.T) {
	if got := (Routing{}).EffectivePool(); got != DefaultPool {
		t.Fatalf("empty EffectivePool = %q, want %q", got, DefaultPool)
	}
	for _, ok := range append([]string{""}, PoolNames...) {
		if errs := validatePool(ok); len(errs) != 0 {
			t.Errorf("validatePool(%q) = %v, want valid", ok, errs)
		}
	}
	if errs := validatePool("bogus"); len(errs) == 0 {
		t.Error("validatePool(bogus) = nil, want error")
	}
}
