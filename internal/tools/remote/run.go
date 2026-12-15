package remote

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// sshFailure is the status ssh itself exits with on a connection, auth or host-key failure.
const sshFailure = 255

// Streams carries a remote command's stdio; a nil reader is empty input and a nil writer discards.
type Streams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Result is how one remote command ended.
type Result struct {
	Machine   string        `json:"machine"`
	ExitCode  int           `json:"exit_code"`  // the remote status; -1 when ssh never exited normally
	SSHFailed bool          `json:"ssh_failed"` // ssh exited 255, so the command may never have run
	Elapsed   time.Duration `json:"elapsed"`
}

// Run executes argv on m with each word quoted for the far shell; a non-zero exit is a Result, not an error.
func (c *Client) Run(ctx context.Context, m Machine, argv []string, s Streams) (Result, error) {
	return c.run(ctx, m, nil, argv, s)
}

// RunForward is Run with a reverse forward: m's 127.0.0.1:port reaches this machine's 127.0.0.1:port while it runs.
// The forward ends with the command, and ssh fails at once when m cannot bind the port.
func (c *Client) RunForward(ctx context.Context, m Machine, port int, argv []string, s Streams) (Result, error) {
	spec := strconv.Itoa(port) + ":127.0.0.1:" + strconv.Itoa(port)
	return c.run(ctx, m, []string{"-o", "ExitOnForwardFailure=yes", "-R", spec}, argv, s)
}

func (c *Client) run(ctx context.Context, m Machine, extra, argv []string, s Streams) (Result, error) {
	if len(argv) == 0 {
		return Result{Machine: m.DNSName, ExitCode: -1}, errors.New("remote run: empty argv")
	}
	var remoteCmd string
	if m.IsWindows() {
		remoteCmd = windowsCommand(argv)
	} else {
		far := append([]string{"sh", "-c", orphanGuard, "sh"}, argv...)
		remoteCmd = shell.Join(far)
	}
	args := append(append(append(c.batchArgs(), extra...), c.destination(ctx, m)...), remoteCmd)
	return c.runSSH(ctx, m, args, s)
}

// windowsCommand executes argv safely across Windows OpenSSH shells (cmd.exe or PowerShell) with zero injection.
func windowsCommand(argv []string) string {
	if len(argv) == 1 && argv[0] == "true" {
		return `cmd.exe /c "exit 0"`
	}
	allBare := true
	for _, w := range argv {
		if w == "" || !isWindowsBareWord(w) {
			allBare = false
			break
		}
	}
	if allBare {
		return strings.Join(argv, " ")
	}
	quoted := make([]string, len(argv))
	for i, w := range argv {
		quoted[i] = "'" + strings.ReplaceAll(w, "'", "''") + "'"
	}
	script := "& " + strings.Join(quoted, " ") + "; if ($null -ne $LASTEXITCODE) { exit $LASTEXITCODE }"
	return powershellEncodedCommand(script)
}

// powershellEncodedCommand encodes script as UTF-16LE base64 so cmd.exe never parses quotes, &, |, or %VAR%.
func powershellEncodedCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(buf)
}

func isWindowsBareWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' && c != '/' && c != '\\' && c != ':' {
			return false
		}
	}
	return true
}

// orphanGuard ends the far command within a second of its ssh session closing; with no tty nothing else would.
// sshd's session process is the parent; Tailscale SSH keeps the parent and drops the session leader instead.
// macOS ps has no sid column and prints its keyword list, so anything but a number falls back to the parent.
const orphanGuard = `s=$(ps -o sid= -p $$ 2>/dev/null | tr -d ' '); case $s in ''|*[!0-9]*) s=$PPID ;; esac; ` +
	`(while ps -p $PPID >/dev/null 2>&1 && ps -p $s >/dev/null 2>&1 && ps -p $$ >/dev/null 2>&1; do sleep 1; done; ` +
	`kill $$ 2>/dev/null) </dev/null >/dev/null 2>&1 & exec "$@"`

// Harness runs the far side's harness binary with args: a remote verb or dispatch is the same verb over there.
func (c *Client) Harness(ctx context.Context, m Machine, s Streams, args ...string) (Result, error) {
	return c.Run(ctx, m, append([]string{c.opts.Harness}, args...), s)
}

// Attach returns the argv, binary first, that attaches a terminal to a tmux session on m; the caller execs it.
func (c *Client) Attach(m Machine, session string) []string {
	remote := shell.Join([]string{"tmux", "attach-session", "-t", session})
	argv := append([]string{c.opts.SSH, "-t", "-o", c.connectTimeout()}, c.destination(context.Background(), m)...)
	return append(argv, remote)
}

// batchArgs never prompts: a password or unknown host key fails with ssh's reason instead.
func (c *Client) batchArgs() []string {
	return []string{"-o", "BatchMode=yes", "-o", c.connectTimeout()}
}

func (c *Client) connectTimeout() string {
	secs := int((c.opts.ConnectTimeout + time.Second - 1) / time.Second)
	return "ConnectTimeout=" + strconv.Itoa(secs)
}

func (c *Client) runSSH(ctx context.Context, m Machine, args []string, s Streams) (Result, error) {
	res := Result{Machine: m.DNSName, ExitCode: -1}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	start := time.Now()
	ch, err := c.spawn(ctx, args, s)
	if err != nil {
		return res, err
	}
	var waitErr error
	select {
	case waitErr = <-ch.done:
	case <-ctx.Done():
		waitErr = errors.Join(ctx.Err(), ch.end(c.opts.Grace))
	}
	res.Elapsed = time.Since(start)
	if ch.cmd.ProcessState != nil {
		res.ExitCode = ch.cmd.ProcessState.ExitCode()
		// ssh also exits 255 on our own cancel signal, which is not a transport failure.
		res.SSHFailed = res.ExitCode == sshFailure && ctx.Err() == nil
	}
	if _, exited := errors.AsType[*exec.ExitError](waitErr); exited && ctx.Err() == nil {
		return res, nil
	}
	return res, waitErr
}

// child is one ssh process leading its own process group.
type child struct {
	cmd  *exec.Cmd
	done chan error
}

// spawn detaches from ctx's cancel: end() signals the whole group, where exec's own cancel kills only ssh.
func (c *Client) spawn(ctx context.Context, args []string, s Streams) (*child, error) {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), c.opts.SSH, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	// Bounds pipe copying when a descendant keeps an inherited descriptor open after ssh exits.
	cmd.WaitDelay = c.opts.Grace
	setGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", c.opts.SSH, err)
	}
	ch := &child{cmd: cmd, done: make(chan error, 1)}
	go func() { ch.done <- cmd.Wait() }()
	return ch, nil
}

// end terminates the whole group, escalating to SIGKILL after grace, and returns once ssh is reaped.
func (ch *child) end(grace time.Duration) error {
	termErr := signalGroup(ch.cmd.Process, false)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-ch.done:
		// The leader can exit before its descendants, so the group still gets SIGKILL.
		return errors.Join(termErr, signalGroup(ch.cmd.Process, true), ignoreSignalExit(err))
	case <-timer.C:
	}
	killErr := signalGroup(ch.cmd.Process, true)
	return errors.Join(termErr, killErr, ignoreSignalExit(<-ch.done))
}

// ignoreSignalExit drops the exit error our own signal caused; anything else is kept.
func ignoreSignalExit(err error) error {
	if _, exited := errors.AsType[*exec.ExitError](err); exited {
		return nil
	}
	return err
}
