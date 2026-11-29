package ask

import (
	"slices"
	"testing"
)

// A --retry types the line's keys again over the record: lists are replaced whole, untyped keys keep the record's.
func TestTypeLineReplacesRecordKeys(t *testing.T) {
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--model", "opus", "--env", "A=1,2", "--env", "B=3"}); err != nil {
		t.Fatal(err)
	}
	r := (&askRun{}).takeFlags(fs, f)
	r.conf.model, r.conf.env, r.conf.effort = "record", []string{"C=9"}, "high" // what a replayed record wrote
	r.typeLine()
	if r.conf.model != "opus" || !slices.Equal(r.conf.env, []string{"A=1,2", "B=3"}) || r.conf.effort != "high" {
		t.Errorf("settings model %q env %q effort %q, want opus, the line's env, the record's effort", r.conf.model, r.conf.env, r.conf.effort)
	}
	if !r.typed("model") || !r.typed("env") || r.typed("effort") {
		t.Errorf("typed model %v env %v effort %v, want the line's keys typed only", r.typed("model"), r.typed("env"), r.typed("effort"))
	}
}
