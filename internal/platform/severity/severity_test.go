package severity

import (
	"testing"

	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

func TestOfAliases(t *testing.T) {
	for in, want := range map[string]Level{"p1": High, "important": High, "warn": Medium, "nit": Low, "P0": Critical, "bogus": Unknown} {
		if got := Of(in); got != want {
			t.Errorf("Of(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseBarOwes(t *testing.T) {
	for _, c := range []struct {
		bar      string
		low, med bool
		want     Bar
		wantErr  bool
	}{
		{"", false, true, DefaultBar, false},
		{"all", true, true, Bar(Low), false},
		{"x+", false, true, DefaultBar, true}, // not a level: the default bar and an error
	} {
		b, err := ParseBar(c.bar)
		if (err != nil) != c.wantErr || b != c.want {
			t.Fatalf("ParseBar(%q) = %v, %v; want %v, err %v", c.bar, b, err, c.want, c.wantErr)
		}
		if got := b.Owes(map[Level]int{Low: 1}); got != c.low {
			t.Errorf("bar %q owes an open LOW = %v, want %v", c.bar, got, c.low)
		}
		if got := b.Owes(map[Level]int{Medium: 1}); got != c.med {
			t.Errorf("bar %q owes an open MEDIUM = %v, want %v", c.bar, got, c.med)
		}
	}
	if DefaultBar.Owes(map[Level]int{Medium: 0, Unknown: 3}) {
		t.Error("a zero count or an unknown level owes nothing")
	}
}
