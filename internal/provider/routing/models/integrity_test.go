package models

import (
	"errors"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestLoadJSONAndResolve(t *testing.T) {
	raw := []byte(`{
		"schema": 1,
		"models": [
			{"id":"claude-sonnet-5-5","family":"claude","tier":"standard","wire":"anthropic","context_window":200000},
			{"id":"gpt-5","family":"gpt","tier":"deep","wire":"responses","aliases":["g5"]}
		],
		"aliases": {"fast-gpt":"gpt-5"}
	}`)
	cat, err := LoadJSON(raw)
	if err != nil {
		t.Fatalf("LoadJSON() error = %v", err)
	}
	if got := cat.IDs(); !slices.Equal(got, []route.ModelID{"claude-sonnet-5-5", "gpt-5"}) {
		t.Fatalf("IDs() = %v; want [claude-sonnet-5-5 gpt-5]", got)
	}
	meta, ok := cat.Lookup("gpt-5")
	if !ok || meta.Family != "gpt" {
		t.Fatalf("Lookup(gpt-5) = %+v, %v; want found gpt", meta, ok)
	}
	meta.Aliases[0] = "mutated"
	if again, _ := cat.Lookup("gpt-5"); again.Aliases[0] != "g5" {
		t.Fatalf("Lookup() aliased internal slice: got %v", again.Aliases)
	}
	for alias, want := range map[string]route.ModelID{"fast-gpt": "gpt-5", "sonnet": "claude-sonnet-5-5"} {
		resolved, err := cat.Resolve(alias)
		if err != nil || resolved.ID != want {
			t.Fatalf("Resolve(%q) = %q, %v; want %q, nil", alias, resolved.ID, err, want)
		}
	}
	if _, err := cat.Resolve("gpt-6"); !errors.Is(err, ErrUnserved) {
		t.Fatalf("Resolve(gpt-6) error = %v; want ErrUnserved", err)
	}
	arrCat, err := LoadJSON([]byte(`[{"id":"gpt-5","family":"gpt","tier":"deep","wire":"responses"}]`))
	if err != nil || len(arrCat.IDs()) != 1 {
		t.Fatalf("LoadJSON(array) = %v, %v; want 1 model", arrCat, err)
	}
}

func TestCatalogValidationErrors(t *testing.T) {
	badJSON := [][]byte{
		[]byte(""),
		[]byte("null"),
		[]byte(`{"schema":2,"models":[]}`),
		[]byte(`[{"id":"m1","family":"bogus","tier":"fast","wire":"openai"}]`),
		[]byte(`[{"id":"m1","family":"gpt","tier":"fast","wire":"openai","context_window":-1}]`),
		[]byte(`{"schema":1,"models":[{"id":"m1","family":"gpt","tier":"fast","wire":"openai"}],"aliases":{"a":"missing"}}`),
		[]byte(`[{"id":"m1","family":"gpt","tier":"fast","wire":"openai"},{"id":"m2","family":"gpt","tier":"fast","wire":"openai","aliases":["m1"]}]`),
	}
	for i, raw := range badJSON {
		if _, err := LoadJSON(raw); err == nil {
			t.Errorf("case %d: LoadJSON(%s) = nil; want error", i, raw)
		}
	}
	if err := ValidatePlainModelID("openai/gpt-5"); err == nil {
		t.Fatal("ValidatePlainModelID(openai/gpt-5) = nil; want error")
	}
}

func TestUnservedRanking(t *testing.T) {
	err := Unserved("gpt-5o", []route.ModelID{"claude-opus", "gpt-5", "gpt-4o", "gpt-5", "gpt-4"})
	if !errors.Is(err, ErrUnserved) {
		t.Fatalf("Unserved() does not unwrap to ErrUnserved: %v", err)
	}
	want := []route.ModelID{"gpt-4o", "gpt-5", "gpt-4"}
	if !slices.Equal(err.Nearest, want) {
		t.Fatalf("Nearest = %v; want %v", err.Nearest, want)
	}
	empty := Unserved("gpt-5", nil)
	if !errors.Is(empty, ErrUnserved) || len(empty.Nearest) != 0 {
		t.Fatalf("Unserved(empty) = %+v; want empty nearest", empty)
	}
}
