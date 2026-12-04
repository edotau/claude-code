package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/tools/browser"
)

// dbxLoginMode is how the sign-in URL reaches a browser besides this machine's own.
type dbxLoginMode struct {
	noBrowser bool
	paste     bool
	remote    string
	port      int
}

// opener builds LoginOpts.OpenURL, or nil when this machine's browser should open the URL.
func (m dbxLoginMode) opener(ctx context.Context, streams IO) func(string) error {
	if !m.noBrowser && !m.paste && m.remote == "" {
		return nil
	}
	return func(authURL string) error {
		if m.noBrowser || m.paste {
			printDbxSignInURL(streams.Err, authURL, m.port)
		}
		if m.paste {
			fmt.Fprintln(streams.Err, "Or paste the redirected URL (or its code) from the browser's address bar, then Enter:")
		}
		if m.remote != "" {
			startRemoteOpen(ctx, streams, m.remote, m.port, authURL)
		}
		return nil
	}
}

// printDbxSignInURL prints the URL and the ssh -L line that carries the browser's redirect back to this machine.
func printDbxSignInURL(w io.Writer, authURL string, port int) {
	fmt.Fprintf(w, "Open this URL to sign in:\n  %s\n", authURL)
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "<this host>"
	}
	fmt.Fprintf(w, "From another machine, forward the callback first: ssh -L %d:127.0.0.1:%d %s\n", port, port, host)
}

// loginRemoteVar names the ssh host whose browser sign-ins open on by default (env, else vault env).
const loginRemoteVar = "REMOTE_HOST"

// loginRemote is --remote, else REMOTE_HOST (env, then vault env) unless --no-browser or --paste; "" opens locally.
func loginRemote(ctx context.Context, flagHost string, otherFlow bool, vaultPath string) string {
	if host := strings.TrimSpace(flagHost); host != "" || otherFlow {
		return host
	}
	if host := strings.TrimSpace(os.Getenv(loginRemoteVar)); host != "" {
		return host
	}
	store, err := openVaultStore(ctx, vaultPath)
	if err != nil {
		return ""
	}
	defer func() { _ = store.Close() }()
	host, _, _ := store.GetEnv(loginRemoteVar) // a vault read error leaves the local browser, the old default
	return strings.TrimSpace(host)
}

// startRemoteOpen opens authURL in host's browser while a reverse forward carries the callback port back here.
// The ssh session stays up until ctx ends so the forward outlives the browser launch.
func startRemoteOpen(ctx context.Context, streams IO, host string, port int, authURL string) {
	fmt.Fprintf(streams.Err, "Opening the sign-in URL in %s's browser (forwarding port %d back here)...\n", host, port)
	// ssh runs a non-login shell, so the install dirs that login profiles add to PATH are added here.
	far := []string{"sh", "-c", `PATH="$HOME/.local/bin:$HOME/.claude/bin:$PATH" claude-code databricks open-url "$1"; exec sleep 900`,
		"sh", authURL}
	go func() {
		client := remote.New(remote.Options{})
		res, err := client.RunForward(ctx, remote.Machine{DNSName: host, Name: host}, port, far,
			remote.Streams{Stderr: streams.Err})
		if ctx.Err() != nil {
			return
		}
		if err != nil || res.SSHFailed {
			fmt.Fprintf(streams.Err, "remote open on %s failed (ssh/forward); use --paste or --no-browser instead\n", host)
		}
	}()
}

// runDbxOpenURL opens an https sign-in URL in this machine's browser; it is what login --remote runs on the host.
func runDbxOpenURL(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks open-url", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := parseFlags(fs, args, streams,
		usageLine("claude-code databricks open-url <https-url>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks open-url: want exactly one https URL")
		return ExitUsage
	}
	if !strings.HasPrefix(strings.ToLower(pos[0]), "https://") {
		return failRuntime(streams, "databricks open-url", errors.New("only https:// URLs are opened"))
	}
	if err := browser.OpenURL(ctx, pos[0], ""); err != nil {
		return failRuntime(streams, "databricks open-url", err)
	}
	return ExitOK
}

// dbxLoginPort is the callback port the browser will be sent to: the flag, else the vendor client's fixed port.
func dbxLoginPort(flagPort int) int {
	if flagPort > 0 {
		return flagPort
	}
	return auth.DatabricksCLIPort
}
