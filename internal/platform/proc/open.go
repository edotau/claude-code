package proc

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Windows programs under the WSL drive mount; absolute because ssh sessions lack the Windows PATH.
const (
	winPowerShell = "c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"
	winExplorer   = "c/Windows/explorer.exe"
)

// Seams: tests swap the OS, the WSL answer and wsl.conf to reach every opener from any host.
var (
	openGOOS = runtime.GOOS
	openWSL  = OnWSL
	wslConf  = "/etc/wsl.conf"
)

// wslMount is where WSL mounts the Windows drives: wsl.conf's automount root, else /mnt.
func wslMount() string {
	f, err := os.Open(wslConf)
	if err != nil {
		return "/mnt"
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if v = strings.Trim(strings.TrimSpace(v), `"`); ok && strings.TrimSpace(k) == "root" && v != "" {
			return v
		}
	}
	return "/mnt"
}

// OpenPurpose says why a URL opens; sign-in stays on this box's browser, since policy forbids the Mac's.
type OpenPurpose int

const (
	OpenView OpenPurpose = iota
	OpenSignIn
)

// BrowserMarker is in the install-written $BROWSER entry point, so OpenURL never runs itself through $BROWSER.
const BrowserMarker = "claude-code network browser --open"

// OpenURL opens url where the owner is: $BROWSER, VS Code's client (view only), this desktop, else print.
func OpenURL(url string, purpose OpenPurpose) error {
	b := strings.TrimSpace(os.Getenv("BROWSER"))
	if deviceHostURL(url) {
		purpose = OpenSignIn
	}
	code, sock := "", ""
	if purpose == OpenView {
		code, sock = vscodeCLI()
	}
	switch openRoute(b, purpose, sock != "", sshSession(), openWSL()) {
	case "print":
		return printURL(url)
	case "browser":
		return orPrint(url, StartDetached(b, url))
	case "vscode":
		return orPrint(url, vscodeOpen(code, sock, "--openExternal", url))
	}
	return orPrint(url, openDesktop(url))
}

// OpenFile shows an existing file in VS Code's client (code --goto), else prints its path.
func OpenFile(path string) error {
	if code, sock := vscodeCLI(); sock != "" {
		return orPrint(path, vscodeOpen(code, sock, "--goto", path))
	}
	return printURL(path)
}

// openRoute picks print, browser (a foreign $BROWSER), vscode (a live VS Code client), desktop or print.
// On WSL every URL opens on this box's Windows browser, never the VS Code client's machine (owner, 2026-12-03).
func openRoute(b string, purpose OpenPurpose, vscode, ssh, wsl bool) string {
	switch {
	case b == "none":
		return "print"
	case b != "" && !isVSCodeHelper(b) && !isOwnBrowser(b):
		return "browser"
	case purpose == OpenSignIn || wsl:
		return "desktop"
	case vscode:
		return "vscode"
	case !ssh:
		return "desktop"
	}
	return "print"
}

// orPrint prints target after a failed open, so the owner can still click it; the error stands.
func orPrint(target string, err error) error {
	if err != nil {
		_ = printURL(target)
	}
	return err
}

func printURL(url string) error {
	_, err := fmt.Fprintf(os.Stderr, "Open this URL in your browser:\n%s\n", url)
	return err
}

// isVSCodeHelper reports VS Code's $BROWSER shim, which VS Code exports in its terminals.
func isVSCodeHelper(b string) bool {
	return strings.Contains(filepath.ToSlash(b), "/helpers/browser.sh") || strings.Contains(b, ".vscode-server")
}

// isOwnBrowser reports the install-written entry point, found by its marker.
func isOwnBrowser(b string) bool {
	p, err := exec.LookPath(b)
	if err != nil {
		return false
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() > maxScript {
		return false
	}
	data, err := os.ReadFile(p)
	return err == nil && strings.Contains(string(data), BrowserMarker)
}

// maxScript bounds the marker read, so a binary $BROWSER is never read whole.
const maxScript = 4 << 10

func sshSession() bool { return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" }

// StartDetached starts name with args and returns without waiting; the program outlives this call.
func StartDetached(name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...)
	if err := cmd.Start(); err != nil { // the opener outlives this call
		return err
	}
	go func() { _ = cmd.Wait() }() // reap it, so a long-lived menu leaves no zombie
	return nil
}

// openDesktop opens url on this desktop; only WSL's PowerShell is waited for, so only it can report a failed open.
func openDesktop(url string) error {
	ps := filepath.Join(wslMount(), winPowerShell)
	if _, err := os.Stat(ps); openGOOS == "darwin" || !openWSL() || err != nil {
		return StartDetached(Opener(), url)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := powerShellOpen(ctx, ps, url).CombinedOutput(); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("powershell could not open the Windows browser: %w: %s", err, strings.TrimSpace(line))
	}
	return nil
}

// powerShellOpen starts url from the environment, so its & and ? never pass through a Windows command line.
func powerShellOpen(ctx context.Context, ps, url string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command",
		"$ErrorActionPreference='Stop'; Start-Process $env:WIN_BROWSER_URL")
	wslenv := "WIN_BROWSER_URL"
	if v := os.Getenv("WSLENV"); v != "" {
		wslenv = v + ":" + wslenv
	}
	env := ValuesFromEnv(os.Environ()).Merge(Values{"WIN_BROWSER_URL": url, "WSLENV": wslenv})
	if sock := wslInterop(); sock != "" {
		env = env.With("WSL_INTEROP", sock)
	}
	cmd.Env = env.Env()
	return cmd
}

// wslInterop is the newest WSL interop socket when the session has none (Remote-SSH, Tailscale ssh), else "".
func wslInterop() string {
	if fi, err := os.Stat(os.Getenv("WSL_INTEROP")); err == nil && fi.Mode()&os.ModeSocket != 0 {
		return ""
	}
	socks, _ := filepath.Glob("/run/WSL/*_interop")
	newest, at := "", int64(0)
	for _, s := range socks {
		if fi, err := os.Stat(s); err == nil && fi.ModTime().UnixNano() > at {
			newest, at = s, fi.ModTime().UnixNano()
		}
	}
	return newest
}

// Opener is the one-argument URL opener: open on macOS, wslview or explorer.exe on WSL, else xdg-open.
func Opener() string {
	switch {
	case openGOOS == "darwin":
		return "open"
	case openWSL():
		if p, err := exec.LookPath("wslview"); err == nil {
			return p
		}
		return filepath.Join(wslMount(), winExplorer)
	}
	return "xdg-open"
}
