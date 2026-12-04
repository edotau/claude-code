package shim

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

const usage = `usage: .rtkwrap decide [--codemode] <line>...   print the decision for each command line
       .rtkwrap ensure <dir>                       link every shimmed tool and rtk in <dir> to this binary`

// Ensure makes dir hold one symlink per shimmed tool, plus rtk, to bin; a wrong entry is replaced atomically.
func Ensure(dir, bin string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create shim dir: %w", err)
	}
	names := []string{rtkName}
	for _, t := range shellwrap.ShimTools() {
		names = append(names, string(t))
	}
	for _, name := range names {
		link := filepath.Join(dir, name)
		if got, err := os.Readlink(link); err == nil && got == bin {
			continue
		}
		tmp := link + ".tmp"
		if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clear %s: %w", tmp, err)
		}
		if err := os.Symlink(bin, tmp); err != nil {
			return fmt.Errorf("link %s: %w", name, err)
		}
		if err := os.Rename(tmp, link); err != nil {
			return fmt.Errorf("place %s: %w", name, err)
		}
	}
	return nil
}

// selfMain serves the binary's own verbs when it is run by its own name rather than through a shim link.
func selfMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "decide":
		return decideLines(args[1:])
	case "ensure":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, usage)
			return 2
		}
		return ensureHere(args[1])
	}
	fmt.Fprintln(os.Stderr, usage)
	return 2
}

func ensureHere(dir string) int {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err == nil {
		err = Ensure(dir, exe)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "rtkwrap: ensure: %v\n", err)
		return 1
	}
	return 0
}

// decideLines prints line, verdict, reason, rule and the form to run, tab-separated, one row per line.
func decideLines(lines []string) int {
	codemode := len(lines) > 0 && lines[0] == "--codemode"
	if codemode {
		lines = lines[1:]
	}
	for _, line := range lines {
		out := shellwrap.Decide(shellwrap.Call{Line: line, CodeMode: codemode})
		fmt.Printf("%s\t%s\t%s\t%s\t%s\n", line, out.Verdict, out.Reason, out.Rule, out.Line)
	}
	return 0
}
