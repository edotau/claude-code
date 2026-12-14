package proc

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
)

// Process is one row of the process table: its id, parent, group, elapsed time and full command line.
type Process struct {
	PID     int
	PPID    int
	PGID    int
	Elapsed string
	Command string
}

// Table lists every process from ps; a host without ps returns its error.
func Table(ctx context.Context) ([]Process, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,pgid=,etime=,command=").Output()
	if err != nil {
		return nil, err
	}
	var rows []Process
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		if p, ok := parseRow(sc.Text()); ok {
			rows = append(rows, p)
		}
	}
	return rows, sc.Err()
}

func parseRow(line string) (Process, bool) {
	f := strings.Fields(line)
	if len(f) < 5 {
		return Process{}, false
	}
	pid, e1 := strconv.Atoi(f[0])
	ppid, e2 := strconv.Atoi(f[1])
	pgid, e3 := strconv.Atoi(f[2])
	if e1 != nil || e2 != nil || e3 != nil {
		return Process{}, false
	}
	cmd := strings.TrimSpace(line)
	for range 4 {
		cmd = strings.TrimSpace(cmd[strings.IndexAny(cmd, " \t"):])
	}
	return Process{PID: pid, PPID: ppid, PGID: pgid, Elapsed: f[3], Command: cmd}, true
}
