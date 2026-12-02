package safety

import (
	"slices"
	"strings"
	"testing"
)

// Guards pyScripts: only a plain stdin heredoc into python is a script; quoted, piped or unterminated ones are not.
func TestPyScripts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cmd string
		want      []pyScript
	}{
		{"plain stdin", "python3 <<'PY'\nprint('ok')\nPY", []pyScript{{1, 2}}},
		{"value-free flag", "python3 -u <<'PY'\nprint(1)\nPY", []pyScript{{1, 2}}},
		{"two scripts", "python3 <<'PY'\nprint(1)\nPY\npython3 <<'PY'\nprint(2)\nPY", []pyScript{{1, 2}, {4, 5}}},
		{"quoted operator", "echo \"python3 <<'PY'\"\nprint('ok')\nPY", nil},
		{"piped onward", "python3 <<'PY' | tee f\nprint(1)\nPY", nil},
		{"unterminated", "python3 <<'PY'\nprint(1)", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pyScripts(strings.Split(tc.cmd, "\n")); !slices.Equal(got, tc.want) {
				t.Errorf("pyScripts(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}

// Guards pyDataCall: str.replace(a, b) and list.remove(x) are data; os.*, one-argument replace and bare calls are not.
func TestPyDataCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		call, name string
		want       bool
	}{
		{"value.replace('a', 'b')", "replace", true},
		{"os.replace('a', 'b')", "replace", false},
		{"items.remove(x)", "remove", true},
		{"shutil.remove(x)", "remove", false},
		{"Path(p).replace('b')", "replace", false},
		{"x.remove()", "remove", false},
		{"replace('a', 'b')", "replace", false},
	} {
		t.Run(tc.call, func(t *testing.T) {
			start := strings.Index(tc.call, tc.name)
			args := strings.Index(tc.call[start:], "(") + start + 1
			if got := pyDataCall(tc.call, start, start+len(tc.name), args); got != tc.want {
				t.Errorf("pyDataCall(%q) = %v, want %v", tc.call, got, tc.want)
			}
		})
	}
}
