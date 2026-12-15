package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	maskSockRequestTimeout = 3 * time.Second
	maskSockKickstartWait  = 2 * time.Second
	maskSockMetaTimeout    = 500 * time.Millisecond
)

var inProxyDaemon atomic.Bool

// enterProxyDaemon marks this process as the proxy daemon so vault opens never dial its own mask.sock.
func enterProxyDaemon() func() {
	inProxyDaemon.Store(true)
	return func() { inProxyDaemon.Store(false) }
}

// vaultMetaCache remembers the daemon's active vault_id and kid so /vault/key answers without taking a bbolt lock.
type vaultMetaCache struct {
	mu        sync.Mutex
	vaultPath string
	meta      vault.Meta
}

func newVaultMetaCache() *vaultMetaCache {
	return &vaultMetaCache{}
}

func (c *vaultMetaCache) seed(vaultPath string, meta vault.Meta) {
	c.mu.Lock()
	c.vaultPath = vaultPath
	c.meta = meta
	c.mu.Unlock()
}

func (c *vaultMetaCache) matches(ctx context.Context, req daemon.KeyRequest) (bool, error) {
	c.mu.Lock()
	if c.meta.VaultID != "" && c.meta.VaultID == req.VaultID && c.meta.KID == req.KID {
		c.mu.Unlock()
		return true, nil
	}
	path := cmp.Or(c.vaultPath, paths.VaultPath())
	c.mu.Unlock()
	ro, err := vault.OpenReadOnly(ctx, vault.Options{
		Path: path, Timeout: maskSockMetaTimeout, KeyProvider: vault.DefaultKeyProvider(""),
	})
	if err != nil {
		return false, err
	}
	meta := ro.Meta()
	_ = ro.Close()
	c.mu.Lock()
	c.meta = meta
	c.mu.Unlock()
	return meta.VaultID == req.VaultID && meta.KID == req.KID, nil
}

// RootKey serves POST /vault/key from the daemon's unlocked login-session keyring for its active vault generation.
func (g *gatewayVaultAuth) RootKey(ctx context.Context, req daemon.KeyRequest) ([]byte, error) {
	ok, err := g.meta.matches(ctx, req)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, daemon.ErrVaultKeyMismatch
	}
	key, _, err := vault.DefaultKeyProvider("").Get(ctx, req.VaultID, req.KID)
	return key, err
}

// sockKeyProvider falls back to the login-session daemon's mask.sock when local keyring access is locked over ssh.
type sockKeyProvider struct {
	inner       vault.KeyProvider
	useMaskSock bool
}

func gatewayKeyProvider(flagPath string) vault.KeyProvider {
	return &sockKeyProvider{
		inner:       vault.DefaultKeyProvider(""),
		useMaskSock: isDefaultVaultPath(flagPath),
	}
}

func isDefaultVaultPath(flagPath string) bool {
	return filepath.Clean(DefaultVaultPath(flagPath)) == filepath.Clean(paths.VaultPath())
}

func (p *sockKeyProvider) Get(ctx context.Context, vaultID, kid string) ([]byte, vault.KeySource, error) {
	key, src, err := p.inner.Get(ctx, vaultID, kid)
	if err == nil || !p.useMaskSock || inProxyDaemon.Load() || ctx.Err() != nil || errors.Is(err, vault.ErrKeyNotFound) {
		return key, src, err
	}
	if sockKey, sockErr := fetchRootKeyViaMaskSock(ctx, vaultID, kid); sockErr == nil {
		return sockKey, vault.KeyKeyring, nil
	}
	return nil, "", err
}

func (p *sockKeyProvider) Put(ctx context.Context, vaultID, kid string, key []byte) error {
	return p.inner.Put(ctx, vaultID, kid, key)
}

func fetchRootKeyViaMaskSock(ctx context.Context, vaultID, kid string) ([]byte, error) {
	body, status, err := postMaskSockJSON(ctx, "/vault/key", daemon.KeyRequest{VaultID: vaultID, KID: kid})
	defer clear(body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("mask.sock /vault/key status %d", status)
	}
	var reply daemon.KeyReply
	if json.Unmarshal(body, &reply) != nil || !reply.OK || reply.Key == "" {
		return nil, errors.New("mask.sock /vault/key invalid reply")
	}
	key, err := base64.StdEncoding.DecodeString(reply.Key)
	if err != nil || len(key) != vault.RootKeySize {
		clear(key)
		return nil, errors.New("mask.sock /vault/key invalid key")
	}
	return key, nil
}

func sealViaMaskSock(ctx context.Context, name, val string) error {
	body, status, err := postMaskSockJSON(ctx, "/vault/seal", daemon.SealRequest{Name: name, Value: val})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("mask.sock /vault/seal status %d", status)
	}
	var reply struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(body, &reply) != nil || !reply.OK {
		return errors.New("mask.sock /vault/seal rejected")
	}
	return nil
}

func postMaskSockJSON(ctx context.Context, path string, payload any) ([]byte, int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	defer clear(raw)
	sock := MaskSockPath()
	body, status, err := doMaskSockPost(ctx, sock, path, raw)
	if err == nil || ctx.Err() != nil || os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		return body, status, err
	}
	if !kickstartProxyAgent(ctx) || !waitMaskSock(ctx, sock, maskSockKickstartWait) {
		return nil, 0, err
	}
	return doMaskSockPost(ctx, sock, path, raw)
}

func waitMaskSock(ctx context.Context, sock string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		conn, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "unix", sock)
		if err == nil {
			_ = conn.Close()
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(proxyStartPoll):
		}
	}
	return false
}

func doMaskSockPost(ctx context.Context, sock, path string, raw []byte) ([]byte, int, error) {
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(dctx, "unix", sock)
		},
	}
	client := &http.Client{Timeout: maskSockRequestTimeout, Transport: tr}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mask"+path, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// setVaultSecret seals name directly or, when the local keychain is locked over ssh, releases bbolt and uses mask.sock.
func setVaultSecret(ctx context.Context, dbPath, name, val string) error {
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		return err
	}
	setErr := store.SetSecret(ctx, name, val)
	_ = store.Close()
	if setErr == nil {
		return nil
	}
	if !inProxyDaemon.Load() && isDefaultVaultPath(dbPath) && sealViaMaskSock(ctx, name, val) == nil {
		return nil
	}
	return setErr
}
