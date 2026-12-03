//go:build !linux && !darwin && !windows

package proc

import "errors"

// StartTime has no source on this OS: an error, so callers reject rather than trust a bare pid.
func StartTime(pid int) (string, error) {
	return "", errors.New("proc: start time unsupported on this OS")
}

// StartUnix has no source on this OS: an error, so callers fall back to the bare pid probe.
func StartUnix(pid int) (int64, error) {
	return 0, errors.New("proc: start time unsupported on this OS")
}
