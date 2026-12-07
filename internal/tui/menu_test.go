package tui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMenuByGroupAndFind(t *testing.T) {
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

func TestRenderMenuRespectsWidth(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if got := RenderMenu(nil, 80, false); got != "" {
		t.Fatalf("RenderMenu(nil) = %q, want empty", got)
	}
	items := []Item{
		{Group: "OPS", Command: "doctor", Summary: "line1\nline2\t" + strings.Repeat("x", 120)},
	}
	for _, width := range []int{32, 200} {
		limit := min(width, MaxMenuWidth)
		rendered := RenderMenu(items, width, false)
		for line := range strings.SplitSeq(strings.TrimRight(rendered, "\n"), "\n") {
			if n := utf8.RuneCountInString(line); n > limit {
				t.Errorf("width=%d: line len %d exceeds %d: %q", width, n, limit, line)
			}
		}
	}
}

func TestChooseSelectionAndErrors(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	items := []Item{
		{Group: "A", Command: "vault", Summary: "secrets"},
		{Group: "A", Command: "doctor", Summary: "checks"},
	}
	if _, err := Choose(strings.NewReader("1\n"), nil, "", nil); !errors.Is(err, ErrEmptyItems) {
		t.Errorf("empty items err = %v, want ErrEmptyItems", err)
	}
	if _, err := Choose(nil, nil, "", items); !errors.Is(err, ErrNoInput) {
		t.Errorf("nil reader err = %v, want ErrNoInput", err)
	}
	for _, bad := range []string{"", "0\n", "9\n", "nope\n"} {
		_, err := Choose(strings.NewReader(bad), nil, "", items)
		want := ErrInvalidChoice
		if bad == "" {
			want = ErrNoInput
		}
		if !errors.Is(err, want) {
			t.Errorf("Choose(%q) err = %v, want %v", bad, err, want)
		}
	}
	var out bytes.Buffer
	for _, tc := range []struct{ in, want string }{{"2\n", "doctor"}, {"[1]\n", "vault"}, {"DOCTOR\n", "doctor"}} {
		out.Reset()
		got, err := Choose(strings.NewReader(tc.in), &out, "Pick", items)
		if err != nil || got.Command != tc.want || !strings.Contains(out.String(), "[1]") {
			t.Errorf("Choose(%q) = (%+v, %v) out=%q", tc.in, got, err, out.String())
		}
	}
}
