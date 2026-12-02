package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// maxOutput caps Result.Output.
const maxOutput = 64 * 1024

// Result reports a hook run; policy on ExitCode and Err belongs to the caller.
type Result struct {
	Ran      bool
	HookPath string
	ExitCode int
	Output   string
	Duration time.Duration
	Err      error
}

// Run executes the hook synchronously (default timeout if ctx has no deadline); out gets prefixed lines.
func Run(ctx context.Context, workDir, repoRoot, commonGitDir string, event Event, env Env, out io.Writer) Result {
	path, ok, warn := Find(repoRoot, commonGitDir, event)
	printWarn(out, warn)
	if !ok {
		return Result{}
	}
	if _, has := ctx.Deadline(); !has {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, event.DefaultTimeout())
		defer cancel()
	}
	capt := &capBuffer{limit: maxOutput}
	var w io.Writer = capt
	if out != nil {
		pw := &prefixWriter{w: out, prefix: "[hook:" + string(event) + "] "}
		defer pw.flush()
		w = io.MultiWriter(capt, pw)
	}
	cmd := exec.CommandContext(ctx, path)
	cmd.Dir = workDir
	cmd.Env = env.Environ(os.Environ())
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = proc.ExecWaitDelay
	groupIsolate(cmd)
	start := time.Now()
	err := cmd.Run()
	res := Result{Ran: true, HookPath: path, Output: capt.buf.String(), Duration: time.Since(start), Err: err}
	if ee, isExit := errors.AsType[*exec.ExitError](err); isExit {
		res.ExitCode = ee.ExitCode()
	} else if err != nil {
		res.ExitCode = -1
	}
	return res
}

// printWarn reports a skipped non-executable hook on out, or stderr when the caller passed no writer.
func printWarn(out io.Writer, warn string) {
	if warn == "" {
		return
	}
	if out == nil {
		out = os.Stderr
	}
	fmt.Fprintln(out, "warning: "+warn)
}

// RunAsync starts the hook detached, logging to logPath (or the null device) and returns without waiting.
func RunAsync(workDir, repoRoot, commonGitDir string, event Event, env Env, logPath string) (started bool, err error) {
	path, ok, warn := Find(repoRoot, commonGitDir, event)
	printWarn(nil, warn)
	if !ok {
		return false, nil
	}
	name := logPath
	flag := os.O_WRONLY | os.O_CREATE | os.O_APPEND
	if name == "" {
		name, flag = os.DevNull, os.O_WRONLY
	}
	f, err := os.OpenFile(name, flag, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()
	cmd := exec.CommandContext(context.Background(), path)
	cmd.Dir = workDir
	cmd.Env = env.Environ(os.Environ())
	cmd.Stdout, cmd.Stderr = f, f
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return false, err
	}
	return true, cmd.Process.Release()
}

// capBuffer keeps at most limit bytes and silently drops the rest.
type capBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// prefixWriter prefixes each complete line written to w.
type prefixWriter struct {
	w      io.Writer
	prefix string
	part   []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.part = append(p.part, b...)
	for {
		i := bytes.IndexByte(p.part, '\n')
		if i < 0 {
			return len(b), nil
		}
		if _, err := io.WriteString(p.w, p.prefix+string(p.part[:i+1])); err != nil {
			return len(b), err
		}
		p.part = p.part[i+1:]
	}
}

func (p *prefixWriter) flush() {
	if len(p.part) > 0 {
		_, _ = io.WriteString(p.w, p.prefix+string(p.part)+"\n")
		p.part = nil
	}
}
