package safety

import (
	"strings"
	"testing"
)

// Given xargs options with values, Then the command past them is judged: a nested sudo is seen, a plain one is not.
func TestSudoRunsPastXargsOptions(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]bool{
		"xargs -n 1 /usr/bin/xsudo id": false, "xargs -n 1 /usr/bin/sudo id": true, "xargs -I {} /usr/bin/sudo id {}": true,
		"xargs --max-args 1 /usr/bin/sudo id": true, "xargs -P4 -0 /usr/bin/doas id": true, "xargs -- /usr/bin/sudo id": true,
		"xargs -n 1 nice /usr/bin/sudo id": true, "xargs -n 1 grep x": false, "xargs -n 1 -I {} echo {}": false,
	} {
		if got := sudoRuns(cmd, 0); got != want {
			t.Errorf("%q: got %v, want %v", cmd, got, want)
		}
	}
}

// Guards quotedOp: an operator inside a quote is text, one opening a `"$(cat <<'EOF'` substitution or unquoted is code.
func TestQuotedOp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, line string
		want               bool
	}{
		{"double-quoted operator", "", `echo "<<'PY'"`, true},
		{"single-quoted operator", "", `echo '<<PY'`, true},
		{"operator in substitution", "", `echo "$(cat <<'PY'`, false},
		{"unquoted operator", "", `cat <<'PY'`, false},
		{"quote opened on an earlier line", `echo "`, `<<PY`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotedOp(tc.before, tc.line, strings.Index(tc.line, "<<")); got != tc.want {
				t.Errorf("quotedOp(%q, %q) = %v, want %v", tc.before, tc.line, got, tc.want)
			}
		})
	}
}
