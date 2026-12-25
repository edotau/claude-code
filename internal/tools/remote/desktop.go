package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const (
	// DesktopAgentLabel names the macOS LaunchAgent that keeps the tmux server of the desktop login session.
	DesktopAgentLabel = "com.claude-code.desktop"
	// desktopEnv marks a process already running in the desktop session, so it never relays twice.
	desktopEnv = "CLAUDE_CODE_DESKTOP_SESSION"

	desktopDialWait  = 10 * time.Second
	desktopStartWait = 3 * time.Second
)

// ErrNoDesktop means no desktop session can take the command, so the caller runs it where it is.
var ErrNoDesktop = errors.New("no desktop session")

// InSSHLogin reports a macOS ssh login outside the desktop session, where the login keychain stays locked.
func InSSHLogin() bool {
	return runtime.GOOS == "darwin" && os.Getenv("SSH_CONNECTION") != "" && os.Getenv(desktopEnv) == ""
}

// DesktopSocket is the desktop tmux server's socket, kept in the private state directory.
func DesktopSocket() string { return filepath.Join(paths.StateDir(), "desktop", "tmux.sock") }

// DesktopServerArgv is the foreground tmux server the LaunchAgent runs, or nil without tmux.
func DesktopServerArgv() []string {
	bin := tmuxBinary()
	if bin == "" {
		return nil
	}
	return []string{bin, "-S", DesktopSocket(), "-D"}
}

func tmuxBinary() string {
	if bin, err := exec.LookPath("tmux"); err == nil {
		return bin
	}
	for _, bin := range []string{"/opt/homebrew/bin/tmux", "/usr/local/bin/tmux", "/opt/local/bin/tmux"} {
		if info, err := os.Stat(bin); err == nil && info.Mode()&0o111 != 0 {
			return bin
		}
	}
	return ""
}

// DesktopSessions counts the live sessions; ok is false when the server does not answer.
func DesktopSessions(ctx context.Context) (n int, ok bool) {
	bin := tmuxBinary()
	if bin == "" {
		return 0, false
	}
	out, err := exec.CommandContext(ctx, bin, "-S", DesktopSocket(), "list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		return 0, false
	}
	return len(strings.Fields(string(out))), true
}

// readyDesktop starts the desktop server through its LaunchAgent when it does not answer.
func readyDesktop(ctx context.Context) bool {
	if _, ok := DesktopSessions(ctx); ok {
		return true
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), DesktopAgentLabel)
	if tmuxBinary() == "" || host.Kickstart(ctx, target, false) != nil {
		return false
	}
	for deadline := time.Now().Add(desktopStartWait); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, ok := DesktopSessions(ctx); ok {
			return true
		}
	}
	return false
}

// RunInDesktop runs argv in the desktop session on this process's stdio and returns its exit code.
func RunInDesktop(ctx context.Context, argv []string, tty bool, s Streams) (int, error) {
	if !readyDesktop(ctx) {
		return 0, ErrNoDesktop
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("desktop session: %w", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return 0, fmt.Errorf("desktop session: %w", err)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(DesktopSocket()), "r")
	if err != nil {
		return 0, fmt.Errorf("desktop session: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	sock := filepath.Join(tmp, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return 0, fmt.Errorf("desktop session: %w", err)
	}
	defer func() { _ = ln.Close() }()
	order := desktopOrder{Schema: desktopSchema, Argv: argv, Env: os.Environ(), Dir: dir, NoStdin: s.Stdin == nil}
	relay := []string{exe, "remote", "desktop", "--relay", sock}
	if tty {
		relay = append(relay, "--tty")
		return attachDesktop(ctx, ln, order, sessionName(argv), relay, s)
	}
	return pipeDesktop(ctx, ln, order, sessionName(argv), relay, s)
}

// sessionName is the tmux session of one relayed command: its verb and this process's id.
func sessionName(argv []string) string {
	name := "shell"
	if len(argv) > 1 {
		name = argv[1]
	} else if len(argv) == 1 {
		name = filepath.Base(argv[0])
	}
	clean := strings.Map(func(r rune) rune {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '-'
	}, name)
	return fmt.Sprintf("%s-%d", strings.TrimLeft(clean, "-"), os.Getpid())
}

func desktopTmux(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, tmuxBinary(), append([]string{"-S", DesktopSocket()}, args...)...)
}

// attachDesktop shows the command in this terminal; a dropped connection leaves it running for a later attach.
func attachDesktop(
	ctx context.Context, ln net.Listener, order desktopOrder, name string, relay []string, s Streams,
) (int, error) {
	args := append([]string{"new-session", "-s", name, "-c", order.Dir}, relay...)
	args = append(args, ";", "set-option", "status", "off", ";", "set-option", "prefix", "None",
		";", "set-option", "mouse", "on")
	cmd := desktopTmux(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TMUX=") })
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("desktop session: %w", err)
	}
	exit := make(chan desktopExit, 1)
	go func() {
		conns, err := acceptStreams(ln, 1)
		if err != nil {
			exit <- desktopExit{Code: 1, Error: err.Error()}
			return
		}
		defer closeAll(conns)
		exit <- exchangeOrder(conns[streamControl], order)
	}()
	waitErr := cmd.Wait()
	select {
	case end := <-exit:
		if end.Error != "" {
			return end.Code, errors.New(end.Error)
		}
		return end.Code, nil
	case <-time.After(500 * time.Millisecond):
	}
	if waitErr != nil {
		return 0, fmt.Errorf("desktop session: tmux: %w", waitErr)
	}
	fmt.Fprintf(s.Stderr, "still running; reattach: claude-code remote desktop --attach %s\n", name)
	return 0, nil
}

// pipeDesktop relays separate stdin, stdout and stderr, so scripts read the same bytes as without the relay.
func pipeDesktop(
	ctx context.Context, ln net.Listener, order desktopOrder, name string, relay []string, s Streams,
) (int, error) {
	args := append([]string{"new-session", "-d", "-s", name, "-c", order.Dir}, relay...)
	if out, err := desktopTmux(ctx, args...).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("%w: tmux: %w: %s", ErrNoDesktop, err, strings.TrimSpace(string(out)))
	}
	conns, err := acceptStreams(ln, 4)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrNoDesktop, err)
	}
	defer closeAll(conns)
	stop := context.AfterFunc(ctx, func() { closeAll(conns) })
	defer stop()
	go copyStdin(conns[streamIn], s.Stdin)
	copied := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(cmp.Or(s.Stdout, io.Discard), conns[streamOut]); copied <- struct{}{} }()
	go func() { _, _ = io.Copy(cmp.Or(s.Stderr, io.Discard), conns[streamErr]); copied <- struct{}{} }()
	end := exchangeOrder(conns[streamControl], order)
	<-copied
	<-copied
	if ctx.Err() != nil {
		return end.Code, ctx.Err()
	}
	if end.Error != "" {
		return end.Code, errors.New(end.Error)
	}
	return end.Code, nil
}

func copyStdin(conn net.Conn, in io.Reader) {
	if in != nil {
		_, _ = io.Copy(conn, in)
	}
	if u, ok := conn.(*net.UnixConn); ok {
		_ = u.CloseWrite()
	}
}

// AttachDesktop returns the argv that attaches this terminal to a desktop session.
func AttachDesktop(name string) ([]string, error) {
	bin := tmuxBinary()
	if bin == "" {
		return nil, errors.New("tmux not found")
	}
	return []string{bin, "-S", DesktopSocket(), "attach-session", "-t", name}, nil
}
