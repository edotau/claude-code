package proc

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// StartTime returns an opaque token identifying pid's start (stat field 22, clock ticks since boot).
func StartTime(pid int) (string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoProcess
	}
	if err != nil {
		return "", err
	}
	_, after, ok := strings.CutLast(string(raw), ") ")
	if !ok {
		return "", errors.New("proc: unparsable stat")
	}
	f := strings.Fields(after) // after comm: field 3 (state) is f[0], so field 22 is f[19]
	if len(f) < 20 {
		return "", errors.New("proc: short stat")
	}
	return f[19], nil
}

// userHz is the fixed user-visible clock tick rate (USER_HZ) of /proc stat times.
const userHz = 100

// StartUnix returns pid's start as unix seconds: boot time plus stat field 22 at the fixed 100 Hz user tick.
func StartUnix(pid int) (int64, error) {
	s, err := StartTime(pid)
	if err != nil {
		return 0, err
	}
	ticks, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return boot + ticks/userHz, err
		}
	}
	return 0, errors.New("proc: no btime in /proc/stat")
}
