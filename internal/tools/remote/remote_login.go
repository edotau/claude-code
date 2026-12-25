package remote

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenForwardFunc reverse-forwards port from m and opens authURL there; Close ends the forward.
type OpenForwardFunc func(ctx context.Context, m Machine, port int, authURL string, stderr io.Writer) (io.Closer, error)

// LoginMode describes how a sign-in URL reaches a browser besides this machine's own; nil seams use the Client.
type LoginMode struct {
	Client      *Client
	Remote      string
	DefaultHost string
	NoBrowser   bool
	Paste       bool
	Port        int
	Profile     string
	Stderr      io.Writer
	Lookup      func(ctx context.Context, c *Client, host string) (Machine, error)
	Hostname    func() (string, error)
	OpenForward OpenForwardFunc
	Egress      func(ctx context.Context, m Machine) (*Tunnel, error)
}

// ConfigureLoginOpener returns the sign-in URL hook (nil for the local browser alone) and a cleanup for its tunnels.
func ConfigureLoginOpener(ctx context.Context, mode LoginMode) (func(string) error, func()) {
	mode = mode.withDefaults()
	explicit := strings.TrimSpace(mode.Remote)
	m, hasRemote := mode.resolveMachine(ctx, explicit)
	cleanupEgress := func() {}
	if hasRemote && explicit != "" {
		if _, _, active := ActiveRemoteEnv(); !active {
			cleanupEgress = mode.attachEgress(ctx, m)
		}
	}
	if !mode.NoBrowser && !mode.Paste && !hasRemote {
		return nil, cleanupEgress
	}
	sess := &openSession{fn: mode.OpenForward}
	openFn := func(authURL string) error {
		port := cmp.Or(redirectPort(authURL), mode.Port)
		if mode.NoBrowser || mode.Paste {
			mode.printSignInURL(authURL, port)
		}
		if mode.Paste {
			fmt.Fprintln(mode.Stderr, "Or paste the redirected URL (or its code) from the browser's address bar, then Enter:")
		}
		if hasRemote {
			sess.start(ctx, mode, m, port, authURL)
		}
		return nil
	}
	var once sync.Once
	return openFn, func() {
		once.Do(func() {
			sess.closeActive()
			cleanupEgress()
		})
	}
}

func (mode LoginMode) withDefaults() LoginMode {
	mode.Client = cmp.Or(mode.Client, New(Options{}))
	if mode.Stderr == nil {
		mode.Stderr = io.Discard
	}
	if mode.Lookup == nil {
		mode.Lookup = LookupMachine
	}
	if mode.Hostname == nil {
		mode.Hostname = os.Hostname
	}
	if mode.OpenForward == nil {
		client, profile := mode.Client, mode.Profile
		mode.OpenForward = func(ctx context.Context, m Machine, port int, authURL string, stderr io.Writer) (io.Closer, error) {
			return client.OpenURLForwardProfile(ctx, m, port, authURL, profile, stderr)
		}
	}
	if mode.Egress == nil {
		mode.Egress = mode.Client.Egress
	}
	return mode
}

func redirectPort(authURL string) int {
	parsed, err := url.Parse(strings.TrimSpace(authURL))
	if err != nil {
		return 0
	}
	ru, err := url.Parse(strings.TrimSpace(parsed.Query().Get("redirect_uri")))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(ru.Port())
	if err != nil || port <= 0 || port > 65535 {
		return 0
	}
	return port
}

func (mode LoginMode) printSignInURL(authURL string, port int) {
	fmt.Fprintf(mode.Stderr, "Open this URL to sign in:\n  %s\n", authURL)
	host, err := mode.Hostname()
	if err != nil || host == "" {
		host = "<this host>"
	}
	fmt.Fprintf(mode.Stderr, "From another machine, forward the callback first: ssh -L %d:127.0.0.1:%d %s\n", port, port, host)
}

func (mode LoginMode) resolveMachine(ctx context.Context, flagHost string) (Machine, bool) {
	activeHost, _, _ := ActiveRemoteEnv()
	candidate := strings.TrimSpace(flagHost)
	if candidate == "" && !mode.NoBrowser && !mode.Paste {
		candidate = cmp.Or(activeHost, strings.TrimSpace(mode.DefaultHost))
	}
	if candidate == "" || IsLocalHost(candidate) {
		return Machine{}, false
	}
	m, err := mode.Lookup(ctx, mode.Client, candidate)
	if err == nil {
		return m, !m.Self
	}
	if mode.isSelfHost(candidate) {
		return Machine{}, false
	}
	return Machine{Name: candidate, DNSName: candidate}, true
}

func (mode LoginMode) isSelfHost(target string) bool {
	cand := firstLabel(target)
	localFull, _ := mode.Hostname()
	local := firstLabel(localFull)
	if cand == "" || local == "" {
		return false
	}
	return cand == local || (len(cand) >= 3 && strings.HasPrefix(local, cand))
}

func firstLabel(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	label, _, _ := strings.Cut(host, ".")
	return label
}

func (mode LoginMode) attachEgress(ctx context.Context, m Machine) func() {
	tunnel, err := mode.Egress(ctx, m)
	if err != nil {
		fmt.Fprintf(mode.Stderr, "warning: remote egress via %s unavailable (%v); using direct local HTTP\n", m.Name, err)
		return func() {}
	}
	saved := snapshotProxyEnv()
	if err := ProxyThroughMachine(m, tunnel); err != nil {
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
		"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", EnvRemoteHost, EnvRemoteProxy,
	}
	out := make(map[string]*string, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			out[k] = &v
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

type openSession struct {
	mu     sync.Mutex
	active io.Closer
	fn     OpenForwardFunc
}

func (s *openSession) closeActive() {
	s.mu.Lock()
	cur := s.active
	s.active = nil
	s.mu.Unlock()
	if cur != nil {
		_ = cur.Close()
	}
}

func (s *openSession) start(ctx context.Context, mode LoginMode, m Machine, port int, authURL string) {
	s.closeActive()
	label := cmp.Or(m.Name, m.DNSName)
	fmt.Fprintf(mode.Stderr, "Opening the sign-in URL in %s's browser (forwarding port %d back here)...\n", label, port)
	closer, err := s.fn(ctx, m, port, authURL, mode.Stderr)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		fmt.Fprintf(mode.Stderr, "remote open on %s failed (%v); falling back to manual URL:\n", label, err)
		mode.printSignInURL(authURL, port)
		return
	}
	s.mu.Lock()
	s.active = closer
	s.mu.Unlock()
}

// VaultEntry is one vault value to seal on a peer; Value reaches the far side only on stdin.
type VaultEntry struct {
	Name  string `json:"name"`
	Value []byte `json:"-"`
	Env   bool   `json:"env,omitempty"`
}

// PushHostResult is how one peer fared; Pushed lists entry names and never values.
type PushHostResult struct {
	Host    string        `json:"host"`
	Pushed  []string      `json:"pushed,omitempty"`
	Skipped string        `json:"skipped,omitempty"`
	Error   string        `json:"error,omitempty"`
	Elapsed time.Duration `json:"elapsed"`
}

// PushReport is the per-host outcome of one PushVaultEntries call, in the order the hosts were named.
type PushReport struct {
	Hosts []PushHostResult `json:"hosts"`
}

// Failed counts hosts that ended in error.
func (r PushReport) Failed() int {
	n := 0
	for _, h := range r.Hosts {
		if h.Error != "" {
			n++
		}
	}
	return n
}

// PushVaultEntries runs 'vault set <NAME>' per entry on each named peer, hosts in parallel, values on stdin only.
func PushVaultEntries(ctx context.Context, c *Client, hosts []string, entries []VaultEntry) (PushReport, error) {
	for _, e := range entries {
		if err := validateEntryName(e.Name); err != nil {
			return PushReport{}, err
		}
	}
	machines, err := c.Machines(ctx)
	if err != nil {
		return PushReport{}, err
	}
	rows := make([]PushHostResult, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() { rows[i] = pushHost(ctx, c, machines, strings.TrimSpace(host), entries) })
	}
	wg.Wait()
	return PushReport{Hosts: rows}, nil
}

func validateEntryName(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n=") {
		return fmt.Errorf("push vault entries: invalid entry name %q", name)
	}
	return nil
}

func pushHost(ctx context.Context, c *Client, machines []Machine, host string, entries []VaultEntry) PushHostResult {
	res := PushHostResult{Host: host}
	started := time.Now()
	defer func() { res.Elapsed = time.Since(started) }()
	m, err := findPushTarget(machines, host)
	switch {
	case err != nil:
		res.Error = err.Error()
	case m.Self:
		res.Skipped = "self"
	case !m.Online:
		res.Skipped = "offline"
	default:
		res.Pushed, err = pushEntries(ctx, c, m, entries)
		if err != nil {
			res.Error = err.Error()
		}
	}
	return res
}

func findPushTarget(machines []Machine, host string) (Machine, error) {
	if IsLocalHost(host) || strings.EqualFold(host, "self") {
		for _, m := range machines {
			if m.Self {
				return m, nil
			}
		}
	}
	return findMachine(machines, host)
}

func pushEntries(ctx context.Context, c *Client, m Machine, entries []VaultEntry) ([]string, error) {
	var pushed []string
	for _, e := range entries {
		args := []string{"vault", "set", e.Name}
		if e.Env {
			args = append(args, "--env")
		}
		var stderr cappedBuffer
		res, err := c.Harness(ctx, m, Streams{Stdin: strings.NewReader(string(e.Value)), Stderr: &stderr}, args...)
		if err != nil {
			return pushed, fmt.Errorf("vault set %s on %s: %w", e.Name, m.DNSName, err)
		}
		if !e.Env && !res.SSHFailed && res.ExitCode != 0 && strings.Contains(stderr.String(), "security exited 36") {
			if err := pushEntryViaRemoteMaskSock(ctx, c, m, e); err != nil {
				return pushed, err
			}
			pushed = append(pushed, e.Name)
			continue
		}
		if res.SSHFailed || res.ExitCode != 0 {
			reason := lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
			return pushed, errors.New("vault set " + e.Name + " on " + m.DNSName + ": " + reason)
		}
		pushed = append(pushed, e.Name)
	}
	return pushed, nil
}

const remoteMaskSealCmd = `curl -fsS --max-time 5 --unix-socket "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/state/mask.sock" -H "Content-Type: application/json" -X POST http://localhost/vault/seal --data-binary @- >/dev/null`

func pushEntryViaRemoteMaskSock(ctx context.Context, c *Client, m Machine, e VaultEntry) error {
	payload, err := json.Marshal(struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}{Name: e.Name, Value: string(e.Value)})
	if err != nil {
		return fmt.Errorf("vault set %s on %s via mask.sock: %w", e.Name, m.DNSName, err)
	}
	defer clear(payload)
	var stderr cappedBuffer
	res, err := c.Run(ctx, m, []string{"sh", "-c", remoteMaskSealCmd}, Streams{Stdin: bytes.NewReader(payload), Stderr: &stderr})
	if err != nil {
		return fmt.Errorf("vault set %s on %s via mask.sock: %w", e.Name, m.DNSName, err)
	}
	if res.SSHFailed || res.ExitCode != 0 {
		reason := lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
		return errors.New("vault set " + e.Name + " on " + m.DNSName + " via mask.sock: " + reason)
	}
	return nil
}

// PullHostResult is how one peer pull fared; Pulled lists entry names and never values.
type PullHostResult struct {
	Host    string        `json:"host"`
	Pulled  []string      `json:"pulled,omitempty"`
	Skipped string        `json:"skipped,omitempty"`
	Error   string        `json:"error,omitempty"`
	Elapsed time.Duration `json:"elapsed"`
}

// PullVaultEntries fetches only the explicitly named entries from host over ssh stdout; values stay in memory only.
func PullVaultEntries(ctx context.Context, c *Client, host string, names []string) (PullHostResult, []VaultEntry, error) {
	for _, name := range names {
		if err := validateEntryName(name); err != nil {
			return PullHostResult{}, nil, err
		}
	}
	machines, err := c.Machines(ctx)
	if err != nil {
		return PullHostResult{}, nil, err
	}
	started := time.Now()
	res := PullHostResult{Host: strings.TrimSpace(host)}
	defer func() { res.Elapsed = time.Since(started) }()
	m, err := findPushTarget(machines, res.Host)
	switch {
	case err != nil:
		res.Error = err.Error()
		return res, nil, nil
	case m.Self:
		res.Skipped = "self"
		return res, nil, nil
	case !m.Online:
		res.Skipped = "offline"
		return res, nil, nil
	}
	entries, err := pullEntries(ctx, c, m, names)
	if err != nil {
		for i := range entries {
			clear(entries[i].Value)
		}
		res.Error = err.Error()
		return res, nil, nil
	}
	for _, e := range entries {
		res.Pulled = append(res.Pulled, e.Name)
	}
	return res, entries, nil
}

func pullEntries(ctx context.Context, c *Client, m Machine, names []string) ([]VaultEntry, error) {
	entries := make([]VaultEntry, 0, len(names))
	for _, name := range names {
		entry, err := pullOneEntry(ctx, c, m, name)
		if err != nil {
			return entries, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func pullOneEntry(ctx context.Context, c *Client, m Machine, name string) (VaultEntry, error) {
	var stdout bytes.Buffer
	defer clear(stdout.Bytes())
	var stderr cappedBuffer
	res, err := c.Harness(ctx, m, Streams{Stdout: &stdout, Stderr: &stderr}, "vault", "get", name, "--export")
	if err != nil {
		return VaultEntry{}, fmt.Errorf("vault get %s on %s: %w", name, m.DNSName, err)
	}
	if !res.SSHFailed && res.ExitCode == 0 {
		raw := strings.TrimRight(stdout.String(), "\r\n")
		val, ok := strings.CutPrefix(raw, name+"=")
		if !ok {
			return VaultEntry{}, fmt.Errorf("vault get %s on %s: unexpected export output", name, m.DNSName)
		}
		return VaultEntry{Name: name, Value: []byte(val)}, nil
	}
	if !res.SSHFailed && strings.Contains(strings.ToLower(stderr.String()), "not found") {
		return pullEnvEntry(ctx, c, m, name)
	}
	reason := lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
	return VaultEntry{}, errors.New("vault get " + name + " on " + m.DNSName + ": " + reason)
}

func pullEnvEntry(ctx context.Context, c *Client, m Machine, name string) (VaultEntry, error) {
	var stdout bytes.Buffer
	defer clear(stdout.Bytes())
	var stderr cappedBuffer
	res, err := c.Harness(ctx, m, Streams{Stdout: &stdout, Stderr: &stderr}, "vault", "get", name, "--env")
	if err != nil {
		return VaultEntry{}, fmt.Errorf("vault get %s --env on %s: %w", name, m.DNSName, err)
	}
	if !res.SSHFailed && res.ExitCode == 0 {
		return VaultEntry{Name: name, Value: []byte(strings.TrimRight(stdout.String(), "\r\n")), Env: true}, nil
	}
	if !res.SSHFailed && strings.Contains(strings.ToLower(stderr.String()), "not found") {
		return VaultEntry{}, fmt.Errorf("%q is in neither the secrets nor the env bucket on %s", name, m.DNSName)
	}
	reason := lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
	return VaultEntry{}, errors.New("vault get " + name + " --env on " + m.DNSName + ": " + reason)
}
