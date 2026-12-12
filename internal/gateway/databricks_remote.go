package gateway

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// loginRemoteVar names the ssh host whose browser sign-ins open on by default (env, else vault env).
const loginRemoteVar = "REMOTE_HOST"

var (
	localHostnameFn   = os.Hostname
	resolveSSHHostFn  = resolveSSHConfigHostname
	localInterfaceIPs = currentInterfaceIPs
	lookupHostIPsFn   = lookupHostIPs
)

// dbxLoginMode configures how the sign-in URL reaches a browser besides this machine's own.
type dbxLoginMode struct {
	noBrowser bool
	paste     bool
	remote    string
	port      int
	forwardFn remoteForwardFunc
	reapFn    remoteReapFunc
}

type (
	remoteForwardFunc func(ctx context.Context, host string, port int, argv []string, stdin io.Reader, stderr io.Writer) (remote.Result, error)
	remoteReapFunc    func(ctx context.Context, host string)
)

// configureDbxLoginOpener wires opts.OpenURL/Port/Paste and returns a cleanup hook for any SSH forward.
func configureDbxLoginOpener(
	ctx context.Context, opts *databricks.LoginOpts, paste bool, remoteFlag, vaultPath string, streams verb.IO,
) func() {
	host := loginRemote(ctx, remoteFlag, opts.NoBrowser || paste, vaultPath)
	mode := dbxLoginMode{noBrowser: opts.NoBrowser, paste: paste, remote: host, port: dbxLoginPort(opts.Port)}
	openFn, closeOpener := mode.opener(ctx, streams)
	if opts.OpenURL = openFn; opts.OpenURL != nil {
		opts.Port = mode.port
	} else if !opts.NoBrowser {
		opts.OpenURL = func(authURL string) error { return browser.OpenURL(ctx, authURL, "") }
	}
	if paste {
		opts.Paste = streams.In
	}
	return closeOpener
}

// opener builds LoginOpts.OpenURL and a teardown hook that closes any active SSH reverse forward.
func (m dbxLoginMode) opener(ctx context.Context, streams verb.IO) (func(string) error, func()) {
	if !m.noBrowser && !m.paste && m.remote == "" {
		return nil, func() {}
	}
	sess := newRemoteForwardSession(m.forwardFn, m.reapFn)
	openFn := func(authURL string) error {
		if m.noBrowser || m.paste {
			printDbxSignInURL(streams.Err, authURL, m.port)
		}
		if m.paste {
			fmt.Fprintln(streams.Err, "Or paste the redirected URL (or its code) from the browser's address bar, then Enter:")
		}
		if m.remote != "" {
			sess.start(ctx, streams, m.remote, m.port, authURL)
		}
		return nil
	}
	return openFn, sess.closeActive
}

// printDbxSignInURL prints the URL and the ssh -L line that carries the browser's redirect back to this machine.
func printDbxSignInURL(w io.Writer, authURL string, port int) {
	fmt.Fprintf(w, "Open this URL to sign in:\n  %s\n", authURL)
	host, err := localHostnameFn()
	if err != nil || host == "" {
		host = "<this host>"
	}
	fmt.Fprintf(w, "From another machine, forward the callback first: ssh -L %d:127.0.0.1:%d %s\n", port, port, host)
}

// loginRemote resolves --remote, else REMOTE_HOST (env, then vault env); returns "" when it targets this machine.
func loginRemote(ctx context.Context, flagHost string, otherFlow bool, vaultPath string) string {
	if otherFlow {
		return strings.TrimSpace(flagHost)
	}
	candidate := strings.TrimSpace(flagHost)
	if candidate == "" {
		candidate = strings.TrimSpace(os.Getenv(loginRemoteVar))
	}
	if candidate == "" {
		store, err := OpenVaultStore(ctx, vaultPath)
		if err != nil {
			return ""
		}
		defer func() { _ = store.Close() }()
		val, _, _ := store.GetEnv(loginRemoteVar)
		candidate = strings.TrimSpace(val)
	}
	if candidate == "" || isSelfLoginHost(ctx, candidate) {
		return ""
	}
	return candidate
}

// isSelfLoginHost reports whether target refers to this machine (avoiding a self-SSH port-8020 collision on WSL/local).
func isSelfLoginHost(ctx context.Context, target string) bool {
	cand := normalizeHostName(target)
	if cand == "" {
		return false
	}
	if cand == "localhost" {
		return true
	}
	localFull, _ := localHostnameFn()
	localNorm := normalizeHostName(localFull)
	localShort := firstDNSLabel(localNorm)
	candShort := firstDNSLabel(cand)
	if localNorm != "" && (cand == localNorm || candShort == localShort) {
		return true
	}
	resolved := normalizeHostName(resolveSSHHostFn(ctx, target))
	if resolved == "" {
		resolved = cand
	}
	resShort := firstDNSLabel(resolved)
	if localNorm != "" && (resolved == localNorm || resShort == localShort) {
		return true
	}
	// Match a workstation nickname prefix (e.g. REMOTE_HOST=wks on WKS0003289670) when ssh config has no external redirect.
	if len(candShort) >= 3 && strings.HasPrefix(localShort, candShort) && resolved == cand {
		return true
	}
	return resolvesToLocalIP(ctx, resolved)
}

func resolvesToLocalIP(ctx context.Context, host string) bool {
	selfIPs := localInterfaceIPs()
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || selfIPs[ip.String()]
	}
	for _, ip := range lookupHostIPsFn(ctx, host) {
		if ip.IsLoopback() || selfIPs[ip.String()] {
			return true
		}
	}
	return false
}

func normalizeHostName(raw string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
}

func firstDNSLabel(host string) string {
	if idx := strings.IndexByte(host, '.'); idx >= 0 {
		return host[:idx]
	}
	return host
}

func resolveSSHConfigHostname(ctx context.Context, target string) string {
	subCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	out, err := exec.CommandContext(subCtx, "ssh", "-G", "--", target).Output()
	if err != nil {
		return target
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, "hostname "); ok {
			return strings.TrimSpace(rest)
		}
	}
	return target
}

func currentInterfaceIPs() map[string]bool {
	out := make(map[string]bool)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil {
			out[ip.String()] = true
		}
	}
	return out
}

func lookupHostIPs(ctx context.Context, host string) []net.IP {
	subCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(subCtx, host)
	if err != nil {
		return nil
	}
	out := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.IP)
	}
	return out
}

type remoteForwardSession struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	stdin     io.Closer
	done      chan struct{}
	forwardFn remoteForwardFunc
	reapFn    remoteReapFunc
}

func newRemoteForwardSession(fwd remoteForwardFunc, reap remoteReapFunc) *remoteForwardSession {
	if fwd == nil {
		fwd = defaultRemoteForward
	}
	if reap == nil {
		reap = defaultReapStaleForward
	}
	return &remoteForwardSession{forwardFn: fwd, reapFn: reap}
}

func defaultRemoteForward(
	ctx context.Context, host string, port int, argv []string, stdin io.Reader, stderr io.Writer,
) (remote.Result, error) {
	client := remote.New(remote.Options{})
	return client.RunForward(ctx, remote.Machine{DNSName: host, Name: host}, port, argv,
		remote.Streams{Stdin: stdin, Stderr: stderr})
}

func defaultReapStaleForward(ctx context.Context, host string) {
	subCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client := remote.New(remote.Options{})
	_, _ = client.Run(subCtx, remote.Machine{DNSName: host, Name: host},
		[]string{"sh", "-c", "pkill -f 'databricks open-url' 2>/dev/null || true"}, remote.Streams{})
}

func (s *remoteForwardSession) closeActive() {
	s.mu.Lock()
	stdin, cancel, done := s.stdin, s.cancel, s.done
	s.stdin, s.cancel, s.done = nil, nil, nil
	s.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
			// Give sshd / tailscaled a brief beat to finish releasing the remote loopback listener.
			time.Sleep(120 * time.Millisecond)
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *remoteForwardSession) start(parentCtx context.Context, streams verb.IO, host string, port int, authURL string) {
	s.closeActive()
	fmt.Fprintf(streams.Err, "Opening the sign-in URL in %s's browser (forwarding port %d back here)...\n", host, port)

	subCtx, cancel := context.WithCancel(parentCtx)
	pr, pw := io.Pipe()
	done := make(chan struct{})

	s.mu.Lock()
	s.cancel, s.stdin, s.done = cancel, pw, done
	s.mu.Unlock()

	// Block on stdin EOF instead of sleep 900 so Tailscale SSH releases port 8020 on workspace advance or exit.
	far := []string{
		"sh", "-c",
		`PATH="$HOME/.local/bin:$HOME/.claude/bin:$PATH" claude-code databricks open-url "$1"; IFS= read -r _ || true`,
		"sh", authURL,
	}
	go func() {
		defer close(done)
		res, err := s.forwardFn(subCtx, host, port, far, pr, streams.Err)
		if subCtx.Err() != nil {
			return
		}
		if err != nil || res.SSHFailed {
			s.reapFn(subCtx, host)
			time.Sleep(150 * time.Millisecond)
			pr2, pw2 := io.Pipe()
			s.mu.Lock()
			if s.done == done {
				s.stdin = pw2
			} else {
				_ = pw2.Close()
			}
			s.mu.Unlock()
			res, err = s.forwardFn(subCtx, host, port, far, pr2, streams.Err)
			if subCtx.Err() != nil {
				return
			}
		}
		if err != nil || res.SSHFailed {
			fmt.Fprintf(streams.Err, "remote open on %s failed (ssh/forward); falling back to manual URL:\n", host)
			printDbxSignInURL(streams.Err, authURL, port)
		}
	}()
}
