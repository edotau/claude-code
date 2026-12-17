package cli

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/verb"
)

func TestCodingEvalRejectsInvalidInputsBeforeReplay(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"--format", "yaml"}, verb.ExitUsage},
		{[]string{"unexpected"}, verb.ExitUsage},
		{[]string{"--attempts", filepath.Join(t.TempDir(), "missing.json")}, verb.ExitRuntime},
	} {
		var out, stderr bytes.Buffer
		code := runCodingEval(t.Context(), tc.args, verb.IO{Out: &out, Err: &stderr})
		if code != tc.code || out.Len() != 0 || stderr.Len() == 0 {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", tc.args, code, out.String(), stderr.String())
		}
	}
}
