package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	desktopSchema    = 1
	desktopKillGrace = 2 * time.Second
	exitSignalBase   = 128
)

// The relay opens one connection per stream, each starting with its tag byte.
const (
	streamControl = byte('c')
	streamIn      = byte('i')
	streamOut     = byte('o')
	streamErr     = byte('e')
)

// desktopOrder is the command an ssh login hands to the desktop session; it crosses a private socket, never a file.
type desktopOrder struct {
	Schema  int      `json:"schema"`
	Argv    []string `json:"argv"`
	Env     []string `json:"env"`
	Dir     string   `json:"dir"`
	NoStdin bool     `json:"no_stdin,omitempty"`
}

// desktopExit is the relayed command's end: its exit code, or why it could not start.
type desktopExit struct {
	Schema int    `json:"schema"`
	Code   int    `json:"code"`
	Error  string `json:"error,omitempty"`
}

// acceptStreams takes the relay's n tagged connections.
func acceptStreams(ln net.Listener, n int) (map[byte]net.Conn, error) {
	conns := map[byte]net.Conn{}
	if u, ok := ln.(*net.UnixListener); ok {
		_ = u.SetDeadline(time.Now().Add(desktopDialWait))
	}
	for len(conns) < n {
		conn, err := ln.Accept()
		if err != nil {
			closeAll(conns)
			return nil, fmt.Errorf("desktop session: the relay did not connect: %w", err)
		}
		var tag [1]byte
		if _, err := io.ReadFull(conn, tag[:]); err != nil {
			_ = conn.Close()
			closeAll(conns)
			return nil, fmt.Errorf("desktop session: relay stream: %w", err)
		}
		conns[tag[0]] = conn
	}
	return conns, nil
}

func dialStreams(sock string, tags ...byte) (map[byte]net.Conn, error) {
	conns := map[byte]net.Conn{}
	for _, tag := range tags {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			closeAll(conns)
			return nil, fmt.Errorf("desktop relay: %w", err)
		}
		conns[tag] = conn
		if _, err := conn.Write([]byte{tag}); err != nil {
			closeAll(conns)
			return nil, fmt.Errorf("desktop relay: %w", err)
		}
	}
	return conns, nil
}

func closeAll(conns map[byte]net.Conn) {
	for _, c := range conns {
		_ = c.Close()
	}
}

// exchangeOrder sends the order over the control connection and waits for the exit the relay reports.
func exchangeOrder(control net.Conn, order desktopOrder) desktopExit {
	if err := json.NewEncoder(control).Encode(order); err != nil {
		return desktopExit{Code: 1, Error: "desktop session: send command: " + err.Error()}
	}
	var end desktopExit
	if err := json.NewDecoder(control).Decode(&end); err != nil {
		return desktopExit{Code: 1, Error: "desktop session ended before the command did"}
	}
	return end
}

// ServeDesktopRelay is the desktop side of RunInDesktop: it takes one order from sock, runs it and reports its exit.
func ServeDesktopRelay(ctx context.Context, sock string, tty bool) error {
	dir := filepath.Dir(sock)
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm()&0o077 != 0 || filepath.Dir(dir) != filepath.Dir(DesktopSocket()) {
		return fmt.Errorf("desktop relay: %s is not a relay socket", sock)
	}
	tags := []byte{streamControl}
	if !tty {
		tags = append(tags, streamIn, streamOut, streamErr)
	}
	conns, err := dialStreams(sock, tags...)
	if err != nil {
		return err
	}
	defer closeAll(conns)
	_ = os.RemoveAll(dir)
	control := conns[streamControl]
	var order desktopOrder
	if err := json.NewDecoder(control).Decode(&order); err != nil {
		return fmt.Errorf("desktop relay: read command: %w", err)
	}
	if order.Schema != desktopSchema || len(order.Argv) == 0 {
		return errors.New("desktop relay: unsupported command")
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), order.Argv[0], order.Argv[1:]...)
	cmd.Dir, cmd.Env = order.Dir, relayEnv(order.Env, os.Environ(), tty)
	var end desktopExit
	if tty {
		end = runOnTerminal(cmd)
	} else {
		end = runOnStreams(cmd, conns, order.NoStdin)
	}
	return json.NewEncoder(control).Encode(end)
}

// relayEnv is the ssh login's environment with the desktop session's terminal, security session and agent socket.
func relayEnv(login, desktop []string, tty bool) []string {
	own := []string{"TMUX", "TMUX_PANE", "SECURITYSESSIONID", desktopEnv}
	if tty {
		own = append(own, "TERM")
	}
	out := slices.DeleteFunc(slices.Clone(login), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(own, name)
	})
	hasAgent := slices.ContainsFunc(out, func(kv string) bool { return strings.HasPrefix(kv, "SSH_AUTH_SOCK=") })
	for _, kv := range desktop {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "SECURITYSESSIONID", tty && slices.Contains(own, name), name == "SSH_AUTH_SOCK" && !hasAgent:
			out = append(out, kv)
		}
	}
	return append(out, desktopEnv+"=1")
}

// runOnTerminal runs cmd on the session's own terminal; Ctrl-C reaches cmd and leaves the relay to report its exit.
func runOnTerminal(cmd *exec.Cmd) desktopExit {
	swallow := make(chan os.Signal, 1)
	signal.Notify(swallow, os.Interrupt, syscall.SIGQUIT)
	defer signal.Stop(swallow)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return exitOf(cmd.Run())
}

// runOnStreams runs cmd in its own group on the relayed streams and ends the group when the ssh side goes away.
func runOnStreams(cmd *exec.Cmd, conns map[byte]net.Conn, noStdin bool) desktopExit {
	cmd.Stdout, cmd.Stderr = conns[streamOut], conns[streamErr]
	setGroup(cmd)
	if !noStdin {
		in, err := cmd.StdinPipe()
		if err != nil {
			return desktopExit{Schema: desktopSchema, Code: 1, Error: err.Error()}
		}
		go func() {
			_, _ = io.Copy(in, conns[streamIn])
			_ = in.Close()
		}()
	}
	if err := cmd.Start(); err != nil {
		return exitOf(err)
	}
	ch := &child{cmd: cmd, done: make(chan error, 1)}
	go func() { ch.done <- cmd.Wait() }()
	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conns[streamControl])
		close(gone)
	}()
	var end desktopExit
	select {
	case err := <-ch.done:
		end = exitOf(err)
	case <-gone:
		_ = ch.end(desktopKillGrace)
		end = desktopExit{Schema: desktopSchema, Code: exitSignalBase + int(syscall.SIGHUP)}
	}
	_ = conns[streamOut].Close()
	_ = conns[streamErr].Close()
	return end
}

// exitOf maps a finished command to its shell-style exit code.
func exitOf(err error) desktopExit {
	end := desktopExit{Schema: desktopSchema}
	if err == nil {
		return end
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		end.Code, end.Error = 127, err.Error()
		return end
	}
	end.Code = exitErr.ExitCode()
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		end.Code = exitSignalBase + int(ws.Signal())
	}
	return end
}
