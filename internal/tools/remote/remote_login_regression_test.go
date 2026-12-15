//go:build regression

package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
)

const (
	fixtureSecret = "opaque-fixture-alpha-12345"
	fixtureAuth   = "https://idp.example.com/authorize?state=" + fixtureSecret +
		"&redirect_uri=http%3A%2F%2F127.0.0.1%3A41234%2Fcallback"
)

type loginStub struct {
	dir string
	ssh string
	ts  string
}

func newLoginStub(t *testing.T, expectOverlap int) loginStub {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub ssh is a POSIX shell script")
	}
	dir := t.TempDir()
	st := loginStub{dir: dir, ssh: filepath.Join(dir, "stub-ssh"), ts: filepath.Join(dir, "stub-tailscale")}
	sshScript := `#!/bin/sh
dir='` + dir + `'
host=''; alias=''; prev=''
for a in "$@"; do
  case "$a" in HostKeyAlias=*) alias=${a#HostKeyAlias=} ;; esac
  if [ "$prev" = "--" ] && [ -z "$host" ]; then host=$a; fi
  prev=$a
done
if [ -n "$alias" ]; then host=$alias; fi
case $host in *unreachable*) echo "ssh: connect to host $host port 22: Connection timed out" >&2; exit 255;; esac
for a in "$@"; do printf '%s\n' "$a" >> "$dir/$host.argv"; done
printf -- '--CALL--\n' >> "$dir/$host.argv"
case "$*" in
*" -R "*)
  trap 'touch "$dir/$host.exited"; exit 0' TERM
  cat >/dev/null
  touch "$dir/$host.exited"
  exit 0;;
esac
touch "$dir/$host.running"
sleep 0.4
n=$(ls "$dir"/*.running 2>/dev/null | wc -l)
if [ "$n" -ge ` + strconv.Itoa(expectOverlap) + ` ]; then touch "$dir/$host.overlap"; fi
cat >> "$dir/$host.stdin"
printf '\n--END--\n' >> "$dir/$host.stdin"
exit 0
`
	writeStub(t, st.ssh, sshScript)
	writeStub(t, st.ts, "#!/bin/sh\ncat '"+filepath.Join(dir, "status.json")+"'\n")
	return st
}

func writeStub(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write stub %s: %v", path, err)
	}
}

func (st loginStub) writeStatus(t *testing.T, nodes map[string]statusNode, self statusNode) {
	t.Helper()
	raw, err := json.Marshal(status{BackendState: "Running", Self: &self, Peer: nodes})
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if err := os.WriteFile(filepath.Join(st.dir, "status.json"), raw, 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}
}

func (st loginStub) client() *Client {
	return New(Options{
		Tailscale: st.ts, SSH: st.ssh, Harness: "claude-code",
		ConnectTimeout: 2 * time.Second, Grace: 500 * time.Millisecond,
	})
}

func (st loginStub) read(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(st.dir, name))
	if err != nil {
		return ""
	}
	return string(raw)
}

func (st loginStub) exists(name string) bool {
	_, err := os.Stat(filepath.Join(st.dir, name))
	return err == nil
}

func clearLoginEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", EnvRemoteHost, EnvRemoteProxy,
	} {
		t.Setenv(k, "")
	}
}

type countCloser struct {
	mu sync.Mutex
	n  int
}

func (c *countCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return nil
}

func (c *countCloser) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

type loginSeams struct {
	fwdCalls   int
	fwdPort    int
	fwdHost    string
	fwdErr     error
	forwards   []*countCloser
	egressHits int
	egressErr  error
	tunnel     *countCloser
	out        bytes.Buffer
}

func (s *loginSeams) mode(machine Machine, lookupErr error) LoginMode {
	s.tunnel = &countCloser{}
	return LoginMode{
		Client: New(Options{}), Remote: "peer-a.tailnet.example", Port: 41999, Stderr: &s.out,
		Lookup:   func(context.Context, *Client, string) (Machine, error) { return machine, lookupErr },
		Hostname: func() (string, error) { return "self-node.tailnet.example", nil },
		OpenForward: func(_ context.Context, m Machine, port int, _ string, _ io.Writer) (io.Closer, error) {
			s.fwdCalls++
			s.fwdPort, s.fwdHost = port, m.DNSName
			if s.fwdErr != nil {
				return nil, s.fwdErr
			}
			c := &countCloser{}
			s.forwards = append(s.forwards, c)
			return c, nil
		},
		Egress: func(context.Context, Machine) (*Tunnel, error) {
			s.egressHits++
			if s.egressErr != nil {
				return nil, s.egressErr
			}
			return &Tunnel{
				Path: servers.EgressSSHSocks,
				Runtime: servers.ServerRuntime{
					EgressHost: "peer-a.tailnet.example",
					Endpoints:  []servers.Endpoint{{Link: servers.LinkLoopback, Addr: "127.0.0.1:1080"}},
				},
				close: s.tunnel.Close,
			}, nil
		},
	}
}

var peerA = Machine{DNSName: "peer-a.tailnet.example", Name: "peer-a", OS: "linux", Online: true}

func TestLoginOpenerReverseForwardAndTeardownRegression(t *testing.T) {
	clearLoginEnv(t)
	var s loginSeams
	openFn, cleanup := ConfigureLoginOpener(context.Background(), s.mode(peerA, nil))
	if openFn == nil {
		t.Fatal("explicit remote peer returned a nil opener")
	}
	if s.egressHits != 1 || os.Getenv("HTTPS_PROXY") != "socks5h://127.0.0.1:1080" {
		t.Fatalf("egress hits=%d HTTPS_PROXY=%q, want one tunnel exported", s.egressHits, os.Getenv("HTTPS_PROXY"))
	}
	if err := openFn(fixtureAuth); err != nil {
		t.Fatalf("openFn: %v", err)
	}
	if s.fwdCalls != 1 || s.fwdPort != 41234 || s.fwdHost != peerA.DNSName {
		t.Fatalf("forward calls=%d port=%d host=%q, want 1/41234/%s", s.fwdCalls, s.fwdPort, s.fwdHost, peerA.DNSName)
	}
	if err := openFn(fixtureAuth); err != nil {
		t.Fatalf("second openFn: %v", err)
	}
	if s.forwards[0].count() != 1 || s.forwards[1].count() != 0 {
		t.Fatalf("restart closes: first=%d second=%d, want 1/0", s.forwards[0].count(), s.forwards[1].count())
	}
	cleanup()
	cleanup()
	if s.forwards[1].count() != 1 || s.tunnel.count() != 1 {
		t.Fatalf("cleanup closes: forward=%d tunnel=%d, want 1/1", s.forwards[1].count(), s.tunnel.count())
	}
	for _, k := range []string{"HTTPS_PROXY", "ALL_PROXY", EnvRemoteHost, EnvRemoteProxy} {
		if v := os.Getenv(k); v != "" {
			t.Errorf("%s = %q after cleanup, want restored empty", k, v)
		}
	}
}

func TestLoginOpenerErrorPathsRegression(t *testing.T) {
	clearLoginEnv(t)
	var s loginSeams
	s.fwdErr = errors.New("bind 127.0.0.1:41234 refused")
	s.egressErr = errors.New("egress ssh exited: refused")
	openFn, cleanup := ConfigureLoginOpener(context.Background(), s.mode(peerA, nil))
	if err := openFn(fixtureAuth); err != nil {
		t.Fatalf("openFn must not fail the login: %v", err)
	}
	out := s.out.String()
	for _, want := range []string{"remote egress via peer-a unavailable", "falling back to manual URL", fixtureAuth, "ssh -L 41234:127.0.0.1:41234"} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr missing %q:\n%s", want, out)
		}
	}
	cleanup()
	if len(s.forwards) != 0 || s.tunnel.count() != 0 || os.Getenv("HTTPS_PROXY") != "" {
		t.Fatalf("error path left state: forwards=%d tunnel=%d proxy=%q", len(s.forwards), s.tunnel.count(), os.Getenv("HTTPS_PROXY"))
	}
}

func TestLoginOpenerSelfAndLocalNegativeRegression(t *testing.T) {
	clearLoginEnv(t)
	selfNode := Machine{DNSName: "self-node.tailnet.example", Name: "self-node", Self: true, Online: true}
	cases := map[string]struct {
		remote    string
		machine   Machine
		lookupErr error
	}{
		"lookup reports self":              {"self-node", selfNode, nil},
		"loopback name":                    {"localhost", peerA, nil},
		"unreachable but nickname of self": {"self", Machine{}, errors.New("tailscale status: exit 1")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var s loginSeams
			mode := s.mode(tc.machine, tc.lookupErr)
			mode.Remote = tc.remote
			openFn, cleanup := ConfigureLoginOpener(context.Background(), mode)
			cleanup()
			if openFn != nil || s.egressHits != 0 || s.fwdCalls != 0 {
				t.Fatalf("opener=%v egress=%d forwards=%d, want local browser only", openFn != nil, s.egressHits, s.fwdCalls)
			}
		})
	}
	var s loginSeams
	mode := s.mode(Machine{}, errors.New("tailscale status: exit 1"))
	mode.Remote = "peer-down.example.net"
	openFn, cleanup := ConfigureLoginOpener(context.Background(), mode)
	defer cleanup()
	if openFn == nil || s.egressHits != 1 {
		t.Fatalf("unresolved non-self host: opener=%v egress=%d, want remote path", openFn != nil, s.egressHits)
	}
}

func TestLoginOpenerRealForwardThroughStubSSHRegression(t *testing.T) {
	clearLoginEnv(t)
	st := newLoginStub(t, 1)
	mode := LoginMode{
		Client: st.client(), Remote: "peer-a.tailnet.example", Stderr: io.Discard,
		Lookup:   func(context.Context, *Client, string) (Machine, error) { return peerA, nil },
		Egress:   func(context.Context, Machine) (*Tunnel, error) { return nil, errors.New("skipped") },
		Hostname: func() (string, error) { return "self-node.tailnet.example", nil },
	}
	openFn, cleanup := ConfigureLoginOpener(context.Background(), mode)
	if err := openFn(fixtureAuth); err != nil {
		t.Fatalf("openFn: %v", err)
	}
	argv := st.read(t, "peer-a.tailnet.example.argv")
	if !strings.Contains(argv, "-R\n41234:127.0.0.1:41234\n") || !strings.Contains(argv, "ExitOnForwardFailure=yes") {
		t.Fatalf("ssh argv lacks reverse forward of the callback port:\n%s", argv)
	}
	if st.exists("peer-a.tailnet.example.exited") {
		t.Fatal("forward ended before cleanup")
	}
	cleanup()
	if !st.exists("peer-a.tailnet.example.exited") {
		t.Fatal("cleanup returned before the ssh forward ended")
	}
}

func fixtureTailnet(t *testing.T, st loginStub) {
	t.Helper()
	node := func(dns, ip string, online bool) statusNode {
		return statusNode{DNSName: dns + ".tailnet.example.", TailscaleIP: []string{ip}, OS: "linux", Online: online}
	}
	self := node("self-node", "192.0.2.1", true)
	self.OS = "macOS"
	st.writeStatus(t, map[string]statusNode{
		"a": node("peer-a", "192.0.2.10", true), "b": node("peer-b", "198.51.100.11", true),
		"c": node("peer-c", "203.0.113.12", true), "off": node("peer-off", "192.0.2.13", false),
		"down": node("peer-unreachable", "198.51.100.14", true),
	}, self)
}

func TestPushVaultEntriesStdinOnlyFanOutRegression(t *testing.T) {
	st := newLoginStub(t, 3)
	fixtureTailnet(t, st)
	entries := []VaultEntry{
		{Name: "FIXTURE_ONE", Value: []byte(fixtureSecret)},
		{Name: "FIXTURE_TWO", Value: []byte(fixtureSecret + "-env"), Env: true},
	}
	hosts := []string{"peer-a", "peer-b", "peer-c", "self-node", "localhost", "peer-off", "peer-unreachable", "no-such-peer"}
	report, err := PushVaultEntries(context.Background(), st.client(), hosts, entries)
	if err != nil {
		t.Fatalf("PushVaultEntries: %v", err)
	}
	if len(report.Hosts) != len(hosts) {
		t.Fatalf("report rows = %d, want %d", len(report.Hosts), len(hosts))
	}
	for i, h := range []string{"peer-a", "peer-b", "peer-c"} {
		row := report.Hosts[i]
		if row.Host != h || row.Error != "" || len(row.Pushed) != 2 || row.Pushed[0] != "FIXTURE_ONE" {
			t.Fatalf("row %s = %+v, want two entries pushed", h, row)
		}
		dns := h + ".tailnet.example"
		if !st.exists(dns + ".overlap") {
			t.Errorf("%s ran alone: hosts were not pushed concurrently", h)
		}
		wantStdin := fixtureSecret + "\n--END--\n" + fixtureSecret + "-env\n--END--\n"
		if got := st.read(t, dns+".stdin"); got != wantStdin {
			t.Errorf("%s stdin = %q, want %q", h, got, wantStdin)
		}
		argv := st.read(t, dns+".argv")
		if strings.Contains(argv, fixtureSecret) {
			t.Errorf("%s: secret value reached ssh argv:\n%s", h, argv)
		}
		for _, want := range []string{"vault", "set", "FIXTURE_ONE", "FIXTURE_TWO", "--env"} {
			if !strings.Contains(argv, want) {
				t.Errorf("%s argv missing %q:\n%s", h, want, argv)
			}
		}
	}
	if raw, _ := json.Marshal(report); strings.Contains(string(raw), fixtureSecret) {
		t.Fatalf("report leaks a secret value: %s", raw)
	}
}

func TestPushVaultEntriesNegativeControlsRegression(t *testing.T) {
	st := newLoginStub(t, 99)
	fixtureTailnet(t, st)
	entries := []VaultEntry{{Name: "FIXTURE_ONE", Value: []byte(fixtureSecret)}}
	hosts := []string{"self-node", "localhost", "peer-off", "peer-unreachable", "no-such-peer"}
	report, err := PushVaultEntries(context.Background(), st.client(), hosts, entries)
	if err != nil {
		t.Fatalf("PushVaultEntries: %v", err)
	}
	rows := report.Hosts
	if rows[0].Skipped != "self" || rows[1].Skipped != "self" || rows[2].Skipped != "offline" {
		t.Fatalf("self/offline rows = %+v %+v %+v", rows[0], rows[1], rows[2])
	}
	if !strings.Contains(rows[3].Error, "vault set FIXTURE_ONE") || !strings.Contains(rows[3].Error, "Connection timed out") || len(rows[3].Pushed) != 0 {
		t.Fatalf("unreachable row = %+v, want ssh failure reason and nothing pushed", rows[3])
	}
	if !strings.Contains(rows[4].Error, "no tailnet machine") {
		t.Fatalf("unknown row = %+v", rows[4])
	}
	if report.Failed() != 2 {
		t.Fatalf("Failed() = %d, want 2", report.Failed())
	}
	for _, name := range []string{"self-node.tailnet.example.argv", "peer-off.tailnet.example.argv", "localhost.argv"} {
		if st.exists(name) {
			t.Errorf("ssh was invoked for %s", name)
		}
	}
	_, err = PushVaultEntries(context.Background(), st.client(), []string{"peer-a"}, []VaultEntry{{Name: "--env", Value: []byte(fixtureSecret)}})
	if err == nil || st.exists("peer-a.tailnet.example.argv") {
		t.Fatalf("flag-like entry name: err=%v, want rejection before any ssh call", err)
	}
}
