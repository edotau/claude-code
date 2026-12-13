package dbx

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/provider/auth"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// loginRemoteVar names the tailnet host whose browser sign-ins open on by default (env, else vault env).
const loginRemoteVar = "REMOTE_HOST"

var (
	localHostnameFn = os.Hostname
	lookupMachineFn = remote.LookupMachine
)

type remoteOpenForwardFunc func(ctx context.Context, m remote.Machine, port int, authURL string, stderr io.Writer) (io.Closer, error)

// dbxLoginMode configures how the sign-in URL reaches a browser besides this machine's own.
type dbxLoginMode struct {
	noBrowser bool
	paste     bool
	machine   remote.Machine
	hasRemote bool
	port      int
	openFwdFn remoteOpenForwardFunc
}

// configureDbxLoginOpener wires opts.OpenURL/Paste and optional Tailscale egress when --remote is explicit.
func configureDbxLoginOpener(
	ctx context.Context, opts *provdbx.LoginOpts, paste bool, remoteFlag, vaultPath string, streams verb.IO,
) func() {
	client := remote.New(remote.Options{})
	explicitRemote := strings.TrimSpace(remoteFlag)
	m, hasRemote := resolveLoginMachine(ctx, client, explicitRemote, opts.NoBrowser || paste, vaultPath)
	cleanupEgress := func() {}
	if hasRemote && explicitRemote != "" {
		if _, _, active := remote.ActiveRemoteEnv(); !active {
			cleanupEgress = attachLoginRemoteEgress(ctx, client, m, streams.Err)
		}
	}
	mode := dbxLoginMode{
		noBrowser: opts.NoBrowser, paste: paste, machine: m, hasRemote: hasRemote, port: opts.Port,
	}
	openFn, closeFwd := mode.opener(ctx, streams)
	if opts.OpenURL = openFn; opts.OpenURL == nil && !opts.NoBrowser {
		opts.OpenURL = func(authURL string) error { return browser.OpenURL(ctx, authURL, "") }
	}
	if paste {
		opts.Paste = streams.In
	}
	return func() {
		closeFwd()
		cleanupEgress()
	}
}

func attachLoginRemoteEgress(ctx context.Context, client *remote.Client, m remote.Machine, errW io.Writer) func() {
	tunnel, err := client.Egress(ctx, m)
	if err != nil {
		fmt.Fprintf(errW, "warning: remote egress via %s unavailable (%v); using direct local HTTP\n", m.Name, err)
		return func() {}
	}
	saved := snapshotProxyEnv()
	if err := remote.ProxyThroughMachine(m, tunnel); err != nil {
		_ = tunnel.Close()
		restoreProxyEnv(saved)
		return func() {}
	}
	return func() {
		restoreProxyEnv(saved)
		_ = tunnel.Close()
	}
}

func snapshotProxyEnv() map[string]*string {
	keys := []string{
		"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy",
		remote.EnvRemoteHost, remote.EnvRemoteProxy,
	}
	out := make(map[string]*string, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			val := v
			out[k] = &val
		} else {
			out[k] = nil
		}
	}
	return out
}

func restoreProxyEnv(saved map[string]*string) {
	for k, v := range saved {
		if v == nil {
			_ = os.Unsetenv(k)
		} else {
			_ = os.Setenv(k, *v)
		}
	}
}

// opener builds LoginOpts.OpenURL and a teardown hook that closes any active Tailscale SSH reverse forward.
func (m dbxLoginMode) opener(ctx context.Context, streams verb.IO) (func(string) error, func()) {
	if !m.noBrowser && !m.paste && !m.hasRemote {
		return nil, func() {}
	}
	sess := newRemoteOpenSession(m.openFwdFn)
	openFn := func(authURL string) error {
		port := cmp.Or(auth.RedirectPortFromAuthURL(authURL), dbxLoginPort(m.port))
		if m.noBrowser || m.paste {
			printDbxSignInURL(streams.Err, authURL, port)
		}
		if m.paste {
			fmt.Fprintln(streams.Err, "Or paste the redirected URL (or its code) from the browser's address bar, then Enter:")
		}
		if m.hasRemote {
			sess.start(ctx, streams, m.machine, port, authURL)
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

// resolveLoginMachine resolves --remote, active --remote env, or REMOTE_HOST onto a tailnet peer; Self returns false.
func resolveLoginMachine(
	ctx context.Context, client *remote.Client, flagHost string, otherFlow bool, vaultPath string,
) (remote.Machine, bool) {
	activeHost, _, _ := remote.ActiveRemoteEnv()
	candidate := strings.TrimSpace(flagHost)
	if candidate == "" && !otherFlow {
		candidate = cmp.Or(activeHost, strings.TrimSpace(os.Getenv(loginRemoteVar)))
		if candidate == "" {
			candidate = readVaultRemoteHost(ctx, vaultPath)
		}
	}
	if candidate == "" || remote.IsLocalHost(candidate) {
		return remote.Machine{}, false
	}
	m, err := lookupMachineFn(ctx, client, candidate)
	if err == nil {
		if m.Self {
			return remote.Machine{}, false
		}
		return m, true
	}
	if isFallbackSelfHost(candidate) {
		return remote.Machine{}, false
	}
	return remote.Machine{Name: candidate, DNSName: candidate}, true
}

func readVaultRemoteHost(ctx context.Context, vaultPath string) string {
	store, err := gateway.OpenVaultReadOnly(ctx, vaultPath)
	if err != nil || store == nil {
		return ""
	}
	defer func() { _ = store.Close() }()
	val, _, _ := store.GetEnv(loginRemoteVar)
	return strings.TrimSpace(val)
}

func isFallbackSelfHost(target string) bool {
	cand := firstDNSLabel(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(target)), "."))
	if cand == "" {
		return false
	}
	localFull, _ := localHostnameFn()
	localShort := firstDNSLabel(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(localFull)), "."))
	if localShort == "" {
		return false
	}
	return cand == localShort || (len(cand) >= 3 && strings.HasPrefix(localShort, cand))
}

func firstDNSLabel(host string) string {
	if idx := strings.IndexByte(host, '.'); idx >= 0 {
		return host[:idx]
	}
	return host
}

type remoteOpenSession struct {
	mu     sync.Mutex
	active io.Closer
	openFn remoteOpenForwardFunc
}

func newRemoteOpenSession(fn remoteOpenForwardFunc) *remoteOpenSession {
	if fn == nil {
		fn = defaultOpenURLForward
	}
	return &remoteOpenSession{openFn: fn}
}

func defaultOpenURLForward(
	ctx context.Context, m remote.Machine, port int, authURL string, stderr io.Writer,
) (io.Closer, error) {
	return remote.New(remote.Options{}).OpenURLForward(ctx, m, port, authURL, stderr)
}

func (s *remoteOpenSession) closeActive() {
	s.mu.Lock()
	cur := s.active
	s.active = nil
	s.mu.Unlock()
	if cur != nil {
		_ = cur.Close()
	}
}

func (s *remoteOpenSession) start(parentCtx context.Context, streams verb.IO, m remote.Machine, port int, authURL string) {
	s.closeActive()
	label := cmp.Or(m.Name, m.DNSName)
	fmt.Fprintf(streams.Err, "Opening the sign-in URL in %s's browser (forwarding port %d back here)...\n", label, port)
	closer, err := s.openFn(parentCtx, m, port, authURL, streams.Err)
	if err != nil {
		if parentCtx.Err() != nil {
			return
		}
		fmt.Fprintf(streams.Err, "remote open on %s failed (%v); falling back to manual URL:\n", label, err)
		printDbxSignInURL(streams.Err, authURL, port)
		return
	}
	s.mu.Lock()
	s.active = closer
	s.mu.Unlock()
}
