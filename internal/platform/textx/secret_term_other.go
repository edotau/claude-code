//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package textx

// isTerminal has no stdlib terminal query here, so secrets are always printed redacted.
func isTerminal(uintptr) bool {
	return false
}
