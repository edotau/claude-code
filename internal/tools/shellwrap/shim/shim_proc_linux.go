package shim

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// procParent reads /proc/<pid>/stat; comm sits in parentheses and may itself hold spaces or parentheses.
func procParent(pid int) (int, string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, "", err
	}
	s := string(raw)
	open, closing := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || closing < open {
		return 0, "", errors.New("proc stat: no comm field")
	}
	fields := strings.Fields(s[closing+1:])
	if len(fields) < 2 {
		return 0, "", errors.New("proc stat: no ppid field")
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, "", err
	}
	return ppid, s[open+1 : closing], nil
}

// procArgv reads /proc/<pid>/cmdline, NUL-separated.
func procArgv(pid int) ([]string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), nil
}

func execve(path string, argv, env []string) error { return syscall.Exec(path, argv, env) }
