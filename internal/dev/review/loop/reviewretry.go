package loop

import (
	"context"
	"slices"
)

// unchangedNote leads the one retry ask for findings the fixer marked fixed whose files did not change.
const unchangedNote = "Your last answer marked these findings fixed, but their files did not change: the edit was " +
	"denied or failed. Apply each fix now with the edit or write tool, one file at a time.\n\n"

// retryUnchanged asks once more for findings marked fixed whose files did not change, before a round re-reviews them.
func (d *reviewLoop) retryUnchanged(ctx context.Context, stat *loopRoundStat, open []roundFinding, outs []fixOutcome,
	fixRoot string, before map[string]string) []fixOutcome {
	changed := changedFiles(ctx, fixRoot, before)
	var again []roundFinding
	for _, f := range open {
		_, touched := changed[f.File]
		if !touched && slices.ContainsFunc(outs, func(x fixOutcome) bool { return x.ID == f.ID && x.Action == "fix" }) {
			again = append(again, f)
		}
	}
	if len(again) == 0 {
		return outs
	}
	loopLogf("%d finding(s) marked fixed left their files unchanged; asking %s once more", len(again), d.fixer)
	retried, usage, err := d.runFixer(d.root, unchangedNote+fixOncePrompt(d.root, d.lens.concept, again, nativeSchema(d.fixer)), true)
	addFixTokens(d.job, stat, usage)
	if err != nil {
		loopLogf("retry: %v; the findings stay open", err) // drop first answers: partial edits must not resolve them
		same := func(o fixOutcome) func(roundFinding) bool { return func(f roundFinding) bool { return f.ID == o.ID } }
		return slices.DeleteFunc(slices.Clone(outs), func(o fixOutcome) bool { return slices.ContainsFunc(again, same(o)) })
	}
	out := slices.Clone(outs)
	for _, x := range retried {
		if i := slices.IndexFunc(out, func(o fixOutcome) bool { return o.ID == x.ID }); i >= 0 {
			out[i] = x
		}
	}
	return out
}
