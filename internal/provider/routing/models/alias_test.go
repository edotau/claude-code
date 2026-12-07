package models

import (
	"errors"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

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
