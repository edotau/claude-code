package dbx

import (
	"cmp"
	"context"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/gateway"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// loginRemoteVar names the tailnet host whose browser sign-ins open on by default (env, else vault env).
const loginRemoteVar = "REMOTE_HOST"

// loginSeams overrides the Lookup, Hostname, OpenForward and Egress hooks of the login mode; zero uses the Client.
var loginSeams remote.LoginMode

// configureDbxLoginOpener wires opts.OpenURL/Paste and optional Tailscale egress when --remote is explicit.
func configureDbxLoginOpener(
	ctx context.Context, opts *provdbx.LoginOpts, paste bool, remoteFlag, vaultPath, profile string, streams verb.IO,
) func() {
	explicit := strings.TrimSpace(remoteFlag)
	mode := loginSeams
	mode.Remote = explicit
	mode.NoBrowser = opts.NoBrowser
	mode.Paste = paste
	mode.Port = dbxLoginPort(opts.Port)
	mode.Profile = profile
	mode.Stderr = streams.Err
	if explicit == "" && !opts.NoBrowser && !paste {
		mode.DefaultHost = defaultLoginHost(ctx, vaultPath)
	}
	openFn, cleanup := remote.ConfigureLoginOpener(ctx, mode)
	if opts.OpenURL = openFn; opts.OpenURL == nil && !opts.NoBrowser {
		opts.OpenURL = func(authURL string) error { return browser.OpenURLProfile(ctx, authURL, profile) }
	}
	if paste {
		opts.Paste = streams.In
	}
	return cleanup
}

func defaultLoginHost(ctx context.Context, vaultPath string) string {
	return cmp.Or(strings.TrimSpace(os.Getenv(loginRemoteVar)), readVaultRemoteHost(ctx, vaultPath))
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

// signInBrowserProfile is the browser profile the Databricks provider's user sign-in opens in; "" is the default one.
func signInBrowserProfile(reg *registry.Registry) string {
	prov, ok := reg.Provider(route.ProviderDatabricks)
	if !ok || prov.AuthSpec.U2M == nil {
		return ""
	}
	return strings.TrimSpace(prov.AuthSpec.U2M.BrowserProfile)
}
