// Package shim is the PATH stand-in for shimmed tools and rtk: it decides, logs one line, then execs.
package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// rtkName is the compact-output tool; exitNoExec is the shell's "command not found" status.
const (
	rtkName    = "rtk"
	exitNoExec = 127
)

// Main runs the command args[0] names; it returns only when exec fails or for the binary's own verbs.
func Main(args []string) int {
	name := filepath.Base(args[0])
	if name == ".rtkwrap" || name == "rtkwrap" {
		return selfMain(args[1:])
	}
	self := selfFile()
	real, kept := resolve(filepath.SplitList(os.Getenv("PATH")), name, self)
	env := withPath(os.Environ(), kept)
	if name == rtkName {
		return rtkMain(args[1:], kept, env)
	}
	if shellwrap.IsShimTool(name) {
		verdict, reason, rule := decideCall(name, args[1:])
		if verdict == shellwrap.VerdictWrapped {
			runWrapped(name, args[1:], kept, env)
		} else {
			record(name, args[1:], verdict, reason, rule)
		}
	}
	return execOrReport(real, name, args, env)
}

// runWrapped execs rtk in front of the call; it returns only when rtk is missing or fails to start.
func runWrapped(name string, args, kept []string, env []string) {
	rtk := findExec(kept, rtkName)
	if rtk == "" {
		record(name, args, shellwrap.VerdictRaw, shellwrap.ReasonEngineMissing, "")
		return
	}
	record(name, args, shellwrap.VerdictWrapped, "", "")
	err := execve(rtk, append([]string{rtkName, name}, args...), env)
	fmt.Fprintf(os.Stderr, "rtkwrap: rtk: %v; running %s as typed\n", err, name)
}

// rtkMain stands in for rtk: code mode drops the prefix from a shimmed tool or a bypass; a bypass is always logged.
func rtkMain(sub, kept []string, env []string) int {
	codemode := shellwrap.EnvCodeModeOn(os.Getenv)
	bypass := len(sub) > 1 && sub[0] == "bypass"
	var rule shellwrap.RuleID
	if bypass {
		rule = shellwrap.BypassRule
	}
	if codemode && (bypass || len(sub) > 0 && shellwrap.IsShimTool(sub[0])) {
		target := sub
		if bypass {
			target = sub[1:]
		}
		record(target[0], target[1:], shellwrap.VerdictStripped, shellwrap.ReasonCodeMode, rule)
		return execOrReport(findExec(kept, target[0]), target[0], target, env)
	}
	switch {
	case bypass:
		record(sub[1], sub[2:], shellwrap.VerdictRaw, shellwrap.ReasonRule, rule)
	case codemode:
		record(rtkName, sub, shellwrap.VerdictRaw, shellwrap.ReasonEngineVerb, "")
	}
	return execOrReport(findExec(kept, rtkName), rtkName, append([]string{rtkName}, sub...), env)
}

func execOrReport(path, name string, argv, env []string) int {
	if path == "" {
		fmt.Fprintf(os.Stderr, "rtkwrap: %s: not found on PATH outside the shim directory\n", name)
		return exitNoExec
	}
	err := execve(path, argv, env)
	fmt.Fprintf(os.Stderr, "rtkwrap: %s: %v\n", name, err)
	return exitNoExec
}

// record appends one decision line; a failed write is reported and the command still runs.
func record(tool string, args []string, v shellwrap.WrapVerdict, r shellwrap.ReasonCode, rule shellwrap.RuleID) {
	d := shellwrap.NewDecision(filepath.Base(tool), args, v, r, rule)
	if err := shellwrap.AppendDecision(shellwrap.DecisionLogPath(), d); err != nil {
		fmt.Fprintf(os.Stderr, "rtkwrap: decision log: %v\n", err)
	}
}

// selfFile is this executable with symlinks followed, so resolve can skip every directory that links to it.
func selfFile() os.FileInfo {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	return fi
}

// resolve finds name on dirs past any shim directory (a relative entry uses the cwd) and returns dirs without shims.
func resolve(dirs []string, name string, self os.FileInfo) (string, []string) {
	if strings.ContainsRune(name, '/') {
		return name, dirs
	}
	var found string
	var kept []string
	for _, d := range dirs {
		p := filepath.Join(d, name)
		fi, err := os.Stat(p)
		if err == nil && isShim(p, fi, self) {
			continue
		}
		if found == "" && err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			found = p
		}
		kept = append(kept, d)
	}
	return found, kept
}

// isShim reports a path that is this binary, or a link to a .rtkwrap when this binary cannot be stat'ed.
func isShim(p string, fi, self os.FileInfo) bool {
	if self != nil {
		return os.SameFile(fi, self)
	}
	target, err := os.Readlink(p)
	return err == nil && filepath.Base(target) == ".rtkwrap"
}

// findExec locates name in dirs (already stripped of shim directories), stopping at the first executable match.
func findExec(dirs []string, name string) string {
	if strings.ContainsRune(name, '/') {
		return name
	}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// withPath sets PATH to dirs so the command's own children never meet a shim.
func withPath(env, dirs []string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })
	return append(out, "PATH="+strings.Join(dirs, string(os.PathListSeparator)))
}
