package severity

import "testing"

func TestSeverityTable(t *testing.T) {
	for in, want := range map[string]Level{"HIGH": High, " warn ": Medium, "P0": Critical, "nit": Low, "pre_existing": Unknown, "": Unknown} {
		if got := Of(in); got != want {
			t.Errorf("Of(%q) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[string]Bar{"": DefaultBar, "all": Bar(Low), "CRITICAL": Bar(Critical), "high+": Bar(High), "MEDIUM+": Bar(Medium)} {
		if got, err := ParseBar(in); err != nil || got != want {
			t.Errorf("ParseBar(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"critical+", "bogus", "p9+"} {
		if _, err := ParseBar(bad); err == nil {
			t.Errorf("ParseBar(%q) accepted", bad)
		}
	}
	if got := []string{Bar(Low).String(), Bar(High).String(), Bar(Critical).String(), Bar(0).String()}; got[0] != "all" || got[1] != "HIGH+" || got[2] != "CRITICAL" || got[3] != "MEDIUM+" {
		t.Errorf("Bar.String = %v", got)
	}
	counts := map[Level]int{Low: 3}
	if DefaultBar.Owes(counts) || !Bar(Low).Owes(counts) {
		t.Error("LOW only is owed at the all bar, not the default")
	}
	if Bar(Critical).Owes(map[Level]int{Unknown: 1}) || Bar(0).Serious(Low) || !Bar(0).Serious(Medium) {
		t.Error("unknown is owed at no bar; a zero bar reads as the default")
	}
}
