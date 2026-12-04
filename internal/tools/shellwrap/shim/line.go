package shim

import (
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// hostComms are agent processes whose tool shells the shim serves; JS runtimes host the CLIs written in TypeScript.
var hostComms = []string{"pi", "codex", "opencode", "gemini", "copilot", "agy", "node", "bun", "deno"}

// toolShells are the shells an agent's bash tool spawns as `<shell> -c|-lc <command>`.
var toolShells = []string{"sh", "bash", "zsh", "dash", "ksh"}

// decideCall decides one shimmed call from the agent's tool line, so a script's own git call is never wrapped.
func decideCall(name string, args []string) (shellwrap.WrapVerdict, shellwrap.ReasonCode, shellwrap.RuleID) {
	if shellwrap.CodeModeOn(os.Getenv(codemodeEnv)) {
		return shellwrap.VerdictRaw, shellwrap.ReasonCodeMode, ""
	}
	if !stdoutPipe() {
		return shellwrap.VerdictRaw, shellwrap.ReasonNotPipe, ""
	}
	line, reason := toolLine(name, args)
	if reason != "" {
		return shellwrap.VerdictRaw, reason, ""
	}
	out := shellwrap.Decide(shellwrap.Call{Line: line})
	if out.Verdict != shellwrap.VerdictWrapped {
		return out.Verdict, out.Reason, out.Rule
	}
	for _, s := range out.Steps {
		if string(s.Tool) == name && slices.Equal(s.Args, args) {
			return s.Verdict, s.Reason, s.Rule
		}
	}
	return shellwrap.VerdictRaw, shellwrap.ReasonLineUnseen, ""
}

// toolLine is the command line the agent ran: the parent shell's -c text, or this call when the shell exec'd it.
func toolLine(name string, args []string) (string, shellwrap.ReasonCode) {
	ppid := os.Getppid()
	grand, comm, err := procParent(ppid)
	if err != nil {
		return "", shellwrap.ReasonNotToolShell
	}
	if slices.Contains(hostComms, comm) {
		return shell.Join(append([]string{name}, args...)), ""
	}
	if !slices.Contains(toolShells, comm) {
		return "", shellwrap.ReasonNotToolShell
	}
	if _, host, err := procParent(grand); err != nil || !slices.Contains(hostComms, host) {
		return "", shellwrap.ReasonNotToolShell
	}
	argv, err := procArgv(ppid)
	if err != nil {
		return "", shellwrap.ReasonNotToolShell
	}
	line, ok := shellLine(argv)
	if !ok {
		return "", shellwrap.ReasonNotToolShell
	}
	return line, ""
}

// shellLine is the command of `sh [-flags] -c|-lc <command>`, leading flags such as -l or --login skipped.
func shellLine(argv []string) (string, bool) {
	for i := 1; i < len(argv) && strings.HasPrefix(argv[i], "-"); i++ {
		a := argv[i]
		if !strings.HasPrefix(a, "--") && strings.HasSuffix(a, "c") {
			if i+1 < len(argv) {
				return argv[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

// stdoutPipe reports whether stdout is a pipe or socket: a terminal or file is not output an agent reads back.
func stdoutPipe() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0
}
