package menu

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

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
