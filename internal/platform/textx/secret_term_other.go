//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package textx

import "errors"

// IsTerminal has no stdlib terminal query here: no descriptor counts as a terminal, so secrets print redacted.
func IsTerminal(uintptr) bool {
	return false
}

// echoOff has no terminal to change here; callers check IsTerminal first, which is always false.
func echoOff(uintptr) (func(), error) {
	return nil, errors.New("no terminal support on this platform")
}
