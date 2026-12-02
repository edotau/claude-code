// Package gitx is the foundational Git plumbing runner and batch-process client for Lanes v2.
package gitx

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

var (
	readConfigArgs  = []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	writeConfigArgs = []string{
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "core.filesRefLockTimeout=1000",
		"-c", "core.packedRefsTimeout=3000",
	}
	readFixedEnv  = []string{"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
	writeFixedEnv = []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
)

// Runner executes Git plumbing commands against Dir with non-interactive, lock-bounded settings.
type Runner struct {
	Dir string
	Env []string
}

// New returns a Runner rooted at dir.
func New(dir string) *Runner {
	return &Runner{Dir: dir}
}

// Command builds an *exec.Cmd for git with read-only or write-safe flags and environment.
func (r *Runner) Command(ctx context.Context, readOnly bool, args ...string) *exec.Cmd {
	cfg := writeConfigArgs
	fixedEnv := writeFixedEnv
	if readOnly {
		cfg = readConfigArgs
		fixedEnv = readFixedEnv
	}
	var dirArgs []string
	if r != nil && r.Dir != "" {
		dirArgs = []string{"-C", r.Dir}
	}
	full := slices.Concat(dirArgs, cfg, args)
	cmd := exec.CommandContext(ctx, "git", full...)
	var extra []string
	if r != nil {
		extra = r.Env
	}
	cmd.Env = slices.Concat(proc.GitEnv(), extra, fixedEnv)
	cmd.WaitDelay = proc.ExecWaitDelay
	return cmd
}

// Read executes a read-only git command with GIT_OPTIONAL_LOCKS=0 and auto-maintenance disabled.
func (r *Runner) Read(ctx context.Context, args ...string) ([]byte, error) {
	return runCapped(r.Command(ctx, true, args...), args)
}

// Write executes a mutating git command with bounded ref-lock timeouts and auto-maintenance disabled.
func (r *Runner) Write(ctx context.Context, args ...string) ([]byte, error) {
	return runCapped(r.Command(ctx, false, args...), args)
}

func runCapped(cmd *exec.Cmd, args []string) ([]byte, error) {
	out, err := proc.OutputCapped(cmd)
	if err != nil {
		return out, wrapGitErr(args, out, err)
	}
	return out, nil
}

func wrapGitErr(args []string, out []byte, err error) error {
	detail := strings.TrimSpace(string(out))
	if ee, ok := asExitError(err); ok && len(ee.Stderr) > 0 {
		detail = strings.TrimSpace(string(ee.Stderr))
	}
	if detail != "" {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
	}
	return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

func asExitError(err error) (*exec.ExitError, bool) {
	return errors.AsType[*exec.ExitError](err)
}

func exitCode(err error) (int, bool) {
	if ee, ok := asExitError(err); ok {
		return ee.ExitCode(), true
	}
	return 0, false
}
