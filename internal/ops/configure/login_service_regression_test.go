//go:build regression

package configure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/remote"
)

const (
	loginTestVaultKeyHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	loginFixtureSecret   = "opaque-fixture-alpha-12345"
)

type stubVaultAuth struct {
	vpath  string
	sealed []string
}

func (s *stubVaultAuth) Seal(ctx context.Context, req daemon.SealRequest) error {
	s.sealed = append(s.sealed, req.Name)
	st, err := vault.Open(ctx, vault.Options{Path: s.vpath})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return st.SetSecret(ctx, req.Name, req.Value)
}

func (s *stubVaultAuth) Login(_ context.Context, req daemon.LoginRequest) (daemon.LoginReply, error) {
	return daemon.LoginReply{OK: true, Status: "ok", Provider: req.Provider, Profile: req.Profile}, nil
}

type noopCloser struct{ closed bool }

func (c *noopCloser) Close() error { c.closed = true; return nil }

func initTestVaultPath(t *testing.T) string {
	t.Helper()
	t.Setenv(vault.EnvKeyVar, loginTestVaultKeyHex)
	vpath := filepath.Join(t.TempDir(), "vault-v1.db")
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: vpath})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("vault.Close: %v", err)
	}
	return vpath
}

func writeRemotePeerStubs(t *testing.T, dir string) (*remote.Client, string, string) {
	t.Helper()
	tsBin := filepath.Join(dir, "stub-tailscale")
	sshBin := filepath.Join(dir, "stub-ssh")
	argvLog := filepath.Join(dir, "ssh.argv")
	stdinLog := filepath.Join(dir, "ssh.stdin")
	tsScript := "#!/bin/sh\nprintf '%s' '{\"BackendState\":\"Running\",\"Self\":{\"HostName\":\"localbox\",\"DNSName\":\"localbox.ts.net.\",\"TailscaleIPs\":[\"198.51.100.1\"],\"Online\":true},\"Peer\":{\"k1\":{\"HostName\":\"devhost\",\"DNSName\":\"devhost.ts.net.\",\"TailscaleIPs\":[\"198.51.100.10\"],\"Online\":true}}}'\n"
	sshScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '" + argvLog + "'\ncat >> '" + stdinLog + "'\nprintf 'ok\\n'\n"
	if err := os.WriteFile(tsBin, []byte(tsScript), 0o700); err != nil {
		t.Fatalf("write stub tailscale: %v", err)
	}
	if err := os.WriteFile(sshBin, []byte(sshScript), 0o700); err != nil {
		t.Fatalf("write stub ssh: %v", err)
	}
	return remote.New(remote.Options{Tailscale: tsBin, SSH: sshBin, Harness: "claude-code"}), argvLog, stdinLog
}

func TestRunVaultLoginMaskAndDirectRegression(t *testing.T) {
	vpath := initTestVaultPath(t)
	sockDir, err := os.MkdirTemp("/tmp", "cfg-mask-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")
	srv, err := daemon.NewMaskServer(sock, nil)
	if err != nil {
		t.Fatalf("new mask server: %v", err)
	}
	stub := &stubVaultAuth{vpath: vpath}
	srv.SetVaultAuth(stub)
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen mask server: %v", err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })

	rep, err := RunVaultLogin(context.Background(), VaultLoginRequest{
		Provider: "anthropic", Profile: "api", VaultPath: vpath, MaskSock: sock,
	}, strings.NewReader(loginFixtureSecret+"\n"), io.Discard)
	if err != nil {
		t.Fatalf("RunVaultLogin via mask.sock: %v", err)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), loginFixtureSecret) {
		t.Fatalf("report echoed secret bytes: %s", raw)
	}
	if rep.Mode != "mask_sock" || !rep.Sealed || len(stub.sealed) != 1 {
		t.Fatalf("unexpected mask_sock report: %+v sealed=%v", rep, stub.sealed)
	}
	if got, err := readSealedSecret(context.Background(), vpath, rep.SecretName); err != nil || got != loginFixtureSecret {
		t.Fatalf("vault secret mismatch: got=%q err=%v", got, err)
	}
	rep2, err := RunVaultLogin(context.Background(), VaultLoginRequest{
		Provider: "openai", Profile: "openai-api", VaultPath: vpath, MaskSock: filepath.Join(sockDir, "absent.sock"),
	}, strings.NewReader(loginFixtureSecret+"\n"), io.Discard)
	if err != nil || rep2.Mode != "vault" || !rep2.Sealed {
		t.Fatalf("unexpected direct vault report: %+v err=%v", rep2, err)
	}
}

func seedDatabricksOAuthProfile(t *testing.T, vpath string) {
	t.Helper()
	st, err := vault.Open(context.Background(), vault.Options{Path: vpath})
	if err != nil {
		t.Fatalf("open test vault: %v", err)
	}
	defer func() { _ = st.Close() }()
	overlay := `{"schema":1,"providers":{"databricks":{"profiles":{"dev":{"auth":"oauth","secret_name":"DATABRICKS_DEV_OAUTH","workspace_host":"https://dbx.example.com"}}}}}`
	if err := st.SetOverlay("providers", []byte(overlay)); err != nil {
		t.Fatalf("set providers overlay: %v", err)
	}
}

func TestRunVaultLoginOAuthRemotePeersRegression(t *testing.T) {
	vpath := initTestVaultPath(t)
	seedDatabricksOAuthProfile(t, vpath)
	dir := filepath.Dir(vpath)
	client, argvLog, stdinLog := writeRemotePeerStubs(t, dir)
	var openedURL string
	closer := &noopCloser{}
	var errBuf bytes.Buffer
	rep, err := RunVaultLogin(context.Background(), VaultLoginRequest{
		Provider: "databricks", Profile: "dev", Remote: "devhost", Peers: []string{"devhost"},
		VaultPath: vpath, MaskSock: filepath.Join(dir, "absent.sock"), RemoteClient: client,
		Hostname: func() (string, error) { return "localbox", nil },
		Lookup: func(_ context.Context, _ *remote.Client, host string) (remote.Machine, error) {
			return remote.Machine{Name: host, DNSName: host + ".ts.net", Online: true}, nil
		},
		OpenForward: func(_ context.Context, _ remote.Machine, _ int, authURL string, _ io.Writer) (io.Closer, error) {
			openedURL = authURL
			return closer, nil
		},
		Egress: func(context.Context, remote.Machine) (*remote.Tunnel, error) { return nil, errors.New("stub egress") },
		OAuthLogin: func(ctx context.Context, _ registry.ProviderSpec, prof registry.ProfileSpec, open func(string) error, _ io.Reader) (auth.Token, error) {
			if err := open("https://example.invalid/oauth?redirect_uri=http://127.0.0.1:8020/callback"); err != nil {
				return auth.Token{}, err
			}
			st, err := vault.Open(ctx, vault.Options{Path: vpath})
			if err != nil {
				return auth.Token{}, err
			}
			defer func() { _ = st.Close() }()
			payload, _ := json.Marshal(auth.SealedOAuth{Access: loginFixtureSecret})
			return auth.Token{Value: loginFixtureSecret}, st.SetSecret(ctx, prof.SecretName, string(payload))
		},
	}, nil, &errBuf)
	if err != nil {
		t.Fatalf("RunVaultLogin oauth: %v", err)
	}
	pushedStdin, _ := os.ReadFile(stdinLog)
	pushedArgv, _ := os.ReadFile(argvLog)
	if rep.Mode != "oauth" || !rep.Sealed || openedURL == "" || !closer.closed {
		t.Fatalf("unexpected oauth state: rep=%+v opened=%q closed=%t", rep, openedURL, closer.closed)
	}
	if rep.Peers == nil || rep.Peers.Failed() != 0 || !strings.Contains(string(pushedStdin), loginFixtureSecret) {
		t.Fatalf("peer stdin push failed: peers=%+v stdin=%q", rep.Peers, string(pushedStdin))
	}
	if strings.Contains(string(pushedArgv), loginFixtureSecret) {
		t.Fatalf("secret leaked into ssh argv: %s", string(pushedArgv))
	}
}

func TestRunVaultLoginClosedVendorCLIRegression(t *testing.T) {
	vpath := initTestVaultPath(t)
	dir := filepath.Dir(vpath)
	for _, tc := range [][2]string{{"google", "agy"}, {"openai", "chatgpt"}} {
		_, err := RunVaultLogin(context.Background(), VaultLoginRequest{
			Provider: tc[0], Profile: tc[1], VaultPath: vpath, MaskSock: filepath.Join(dir, "absent.sock"),
		}, strings.NewReader(loginFixtureSecret+"\n"), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "configure login") {
			t.Fatalf("expected vendor CLI guidance for %s·%s, got err=%v", tc[0], tc[1], err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected intermediate auth.json written")
	}
}
