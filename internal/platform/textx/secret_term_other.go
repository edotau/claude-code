//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package textx

// IsTerminal has no stdlib terminal query here: no descriptor counts as a terminal, so secrets print redacted.
func IsTerminal(uintptr) bool {
	return false
}
