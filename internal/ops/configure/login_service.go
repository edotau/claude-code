package configure

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/remote"
)

// OAuthLoginFunc runs a provider OAuth PKCE login and returns its token; nil uses auth.Acquirer.LoginPaste.
type OAuthLoginFunc func(
	ctx context.Context, spec registry.ProviderSpec, prof registry.ProfileSpec,
	open func(string) error, paste io.Reader,
) (auth.Token, error)

// VaultLoginRequest describes one direct-to-vault or Tailscale cross-machine provider login.
type VaultLoginRequest struct {
	Provider     string
	Profile      string
	SecretName   string
	SecretValue  string
	Remote       string
	Peers        []string
	NoBrowser    bool
	Paste        bool
	Port         int
	VaultPath    string
	MaskSock     string
	RemoteClient *remote.Client
	OpenForward  remote.OpenForwardFunc
	Lookup       func(ctx context.Context, c *remote.Client, host string) (remote.Machine, error)
	Hostname     func() (string, error)
	Egress       func(ctx context.Context, m remote.Machine) (*remote.Tunnel, error)
	OAuthLogin   OAuthLoginFunc
}

// VaultLoginReport summarizes one RunVaultLogin outcome; it carries status metadata only, never secret bytes.
type VaultLoginReport struct {
	Provider   string             `json:"provider"`
	Profile    string             `json:"profile"`
	Mode       string             `json:"mode"`
	SecretName string             `json:"secret_name"`
	Sealed     bool               `json:"sealed"`
	Peers      *remote.PushReport `json:"peers,omitempty"`
}

// RunVaultLogin seals a provider credential directly into vault-v1.db (or mask.sock) and optionally pushes to peers.
func RunVaultLogin(
	ctx context.Context, req VaultLoginRequest, stdin io.Reader, errW io.Writer,
) (VaultLoginReport, error) {
	if errW == nil {
		errW = io.Discard
	}
	spec, prof, defaultHost, err := loadLoginTarget(ctx, req.VaultPath, req.Provider, req.Profile)
	if err != nil {
		return VaultLoginReport{}, err
	}
	if err := checkClosedVendorCLI(spec, prof); err != nil {
		return VaultLoginReport{}, err
	}
	secretName := resolveSecretName(req.SecretName, spec, prof)
	if secretName == "" {
		return VaultLoginReport{}, fmt.Errorf("configure login: %s·%s has no vault secret name", spec.ID, prof.ID)
	}
	client := cmp.Or(req.RemoteClient, remote.New(remote.Options{}))
	rep := VaultLoginReport{Provider: string(spec.ID), Profile: string(prof.ID), SecretName: secretName}
	if prof.Auth == reach.AuthOAuth && strings.TrimSpace(req.SecretValue) == "" {
		return runOAuthVaultLogin(ctx, client, req, spec, prof, defaultHost, rep, stdin, errW)
	}
	return runSecretVaultLogin(ctx, client, req, rep, stdin)
}

func loadLoginTarget(
	ctx context.Context, vaultPath, provider, profile string,
) (registry.ProviderSpec, registry.ProfileSpec, string, error) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: vaultPath})
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, "", err
	}
	defer func() { _ = store.Close() }()
	spec, prof, err := resolveLoginTarget(store, provider, profile)
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, "", err
	}
	defaultHost := ""
	if env, err := store.AllEnv(); err == nil {
		defaultHost = strings.TrimSpace(env["REMOTE_HOST"])
	}
	return spec, prof, defaultHost, nil
}

func resolveLoginTarget(store *vault.Store, provider, profile string) (registry.ProviderSpec, registry.ProfileSpec, error) {
	reg, err := registry.LoadFromVault(assets.ProviderDefaults(), store)
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	pid := route.ProviderID(strings.TrimSpace(provider))
	if pid == "" {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, errors.New("configure login: --provider is required")
	}
	profID := route.ProfileID(strings.TrimSpace(profile))
	if profID == "" {
		if profiles := reg.AllProfiles(pid); len(profiles) > 0 {
			profID = profiles[0].ID
		}
	}
	spec, prof, ok := reg.Profile(pid, profID)
	if !ok {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, fmt.Errorf("configure login: unknown profile %s·%s", pid, profID)
	}
	return spec, prof, nil
}

func checkClosedVendorCLI(spec registry.ProviderSpec, prof registry.ProfileSpec) error {
	authKind := cmp.Or(prof.Auth, spec.Auth)
	surface := cmp.Or(prof.Surface, spec.Surface)
	if authKind != reach.AuthCLI && surface != route.SurfaceCLI {
		return nil
	}
	hint := "its native vendor CLI"
	switch spec.ID {
	case route.ProviderGoogle:
		hint = "claude-code configure login gemini"
	case route.ProviderOpenAI:
		hint = "claude-code configure login codex"
	case route.ProviderAnthropic:
		hint = "claude-code configure login claude"
	case route.ProviderGitHub:
		hint = "claude-code configure login copilot"
	}
	return fmt.Errorf("configure login: %s·%s uses a vendor CLI login (auth=%s, surface=%s); run %s",
		spec.ID, prof.ID, authKind, surface, hint)
}

func resolveSecretName(explicit string, spec registry.ProviderSpec, prof registry.ProfileSpec) string {
	return cmp.Or(
		strings.TrimSpace(explicit),
		prof.SecretName,
		prof.AuthSpec.SecretRef,
		prof.ClientSecretName,
		prof.AuthSpec.ClientSecretRef,
		spec.AuthSpec.SecretRef,
		spec.EnvKey,
	)
}

func runOAuthVaultLogin(
	ctx context.Context, client *remote.Client, req VaultLoginRequest,
	spec registry.ProviderSpec, prof registry.ProfileSpec, defaultHost string,
	rep VaultLoginReport, stdin io.Reader, errW io.Writer,
) (VaultLoginReport, error) {
	openFn, cleanup := remote.ConfigureLoginOpener(ctx, remote.LoginMode{
		Client: client, Remote: req.Remote, DefaultHost: defaultHost, NoBrowser: req.NoBrowser,
		Paste: req.Paste, Port: req.Port, Stderr: errW, Lookup: req.Lookup,
		Hostname: req.Hostname, OpenForward: req.OpenForward, Egress: req.Egress,
	})
	defer cleanup()
	if err := executeOAuthLogin(ctx, req, spec, prof, openFn, stdin); err != nil {
		return rep, err
	}
	rep.Mode, rep.Sealed = "oauth", true
	if len(req.Peers) > 0 {
		val, err := readSealedSecret(ctx, req.VaultPath, rep.SecretName)
		if err != nil {
			return rep, err
		}
		if val != "" {
			pushRep, err := remote.PushVaultEntries(ctx, client, req.Peers, []remote.VaultEntry{{Name: rep.SecretName, Value: []byte(val)}})
			if err != nil {
				return rep, err
			}
			rep.Peers = &pushRep
		}
	}
	return rep, nil
}

func executeOAuthLogin(
	ctx context.Context, req VaultLoginRequest, spec registry.ProviderSpec, prof registry.ProfileSpec,
	openFn func(string) error, stdin io.Reader,
) error {
	var pasteR io.Reader
	if req.Paste {
		pasteR = stdin
	}
	if req.OAuthLogin != nil {
		_, err := req.OAuthLogin(ctx, spec, prof, openFn, pasteR)
		return err
	}
	store, err := vault.Open(ctx, vault.Options{Path: req.VaultPath})
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	_, err = auth.NewAcquirer(store, nil).LoginPaste(ctx, spec, prof, openFn, pasteR)
	return err
}

func readSealedSecret(ctx context.Context, vaultPath, name string) (string, error) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: vaultPath})
	if err != nil {
		return "", err
	}
	defer func() { _ = store.Close() }()
	return store.GetSecret(ctx, name)
}

func runSecretVaultLogin(
	ctx context.Context, client *remote.Client,
	req VaultLoginRequest, rep VaultLoginReport, stdin io.Reader,
) (VaultLoginReport, error) {
	secret, err := readSecretInput(req.SecretValue, stdin)
	if err != nil {
		return rep, err
	}
	sock := cmp.Or(strings.TrimSpace(req.MaskSock), filepath.Join(paths.StateDir(), "mask.sock"))
	if postMaskSeal(ctx, sock, daemon.SealRequest{Name: rep.SecretName, Value: secret}) == nil {
		rep.Mode, rep.Sealed = "mask_sock", true
	} else {
		store, err := vault.Open(ctx, vault.Options{Path: req.VaultPath})
		if err != nil {
			return rep, err
		}
		setErr := store.SetSecret(ctx, rep.SecretName, secret)
		closeErr := store.Close()
		if err := errors.Join(setErr, closeErr); err != nil {
			return rep, err
		}
		rep.Mode, rep.Sealed = "vault", true
	}
	if len(req.Peers) > 0 {
		pushRep, err := remote.PushVaultEntries(ctx, client, req.Peers, []remote.VaultEntry{{Name: rep.SecretName, Value: []byte(secret)}})
		if err != nil {
			return rep, err
		}
		rep.Peers = &pushRep
	}
	return rep, nil
}

func readSecretInput(explicit string, stdin io.Reader) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		return s, nil
	}
	if stdin == nil {
		return "", errors.New("configure login: secret input is required on stdin")
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	secret := strings.TrimSpace(line)
	if secret == "" {
		return "", errors.New("configure login: empty secret")
	}
	return secret, nil
}

func postMaskSeal(ctx context.Context, sockPath string, req daemon.SealRequest) error {
	if _, err := os.Stat(sockPath); err != nil {
		return err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(dctx, "unix", sockPath)
		},
	}
	defer tr.CloseIdleConnections()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mask.sock/vault/seal", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(hreq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mask.sock /vault/seal status %d", resp.StatusCode)
	}
	return nil
}
