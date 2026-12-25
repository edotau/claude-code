package remote

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// forwardStartupWait bounds the initial check that catches ssh port-bind or connection failures (exit 255).
const forwardStartupWait = 150 * time.Millisecond

// OpenURLForward reverse-forwards port from m, opens authURL in m's native browser, and holds until Close.
func (c *Client) OpenURLForward(
	ctx context.Context, m Machine, port int, authURL string, stderr io.Writer,
) (io.Closer, error) {
	return c.OpenURLForwardProfile(ctx, m, port, authURL, "", stderr)
}

// OpenURLForwardProfile is OpenURLForward that opens authURL in Edge's named profile where m has Edge under WSL.
func (c *Client) OpenURLForwardProfile(
	ctx context.Context, m Machine, port int, authURL, profile string, stderr io.Writer,
) (io.Closer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateForwardArgs(m, port, authURL); err != nil {
		return nil, err
	}
	if profile != "" && !browserProfileName.MatchString(profile) {
		return nil, fmt.Errorf("open url forward: browser profile %q: use letters, digits, spaces, _ and - only", profile)
	}
	subCtx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	errBuf := &cappedBuffer{}
	errOut := io.Writer(errBuf)
	if stderr != nil {
		errOut = io.MultiWriter(errBuf, stderr)
	}
	spec := strconv.Itoa(port) + ":127.0.0.1:" + strconv.Itoa(port)
	args := append(append(c.batchArgs(), "-o", "ExitOnForwardFailure=yes", "-R", spec), c.destination(ctx, m)...)
	args = append(args, openURLRemoteCommand(m, authURL, profile))
	ch, err := c.spawn(subCtx, args, Streams{Stdin: pr, Stderr: errOut})
	if err != nil {
		_ = pw.Close()
		cancel()
		return nil, err
	}
	if err := c.waitForwardStart(ctx, m.DNSName, port, ch, errBuf); err != nil {
		_ = pw.Close()
		cancel()
		return nil, errors.Join(err, ch.end(c.opts.Grace))
	}
	go noteCheck(subCtx, ch, cmp.Or(m.Name, m.DNSName), stderr)
	return newURLForward(subCtx, cancel, m.DNSName, port, pw, ch, errBuf, c.opts.Grace), nil
}

// noteCheck tells the person when Tailscale SSH holds the forward for approval; ssh goes on by itself once approved.
func noteCheck(ctx context.Context, ch *child, machine string, stderr io.Writer) {
	select {
	case link := <-ch.check:
		if stderr != nil {
			fmt.Fprintf(stderr, "Tailscale SSH to %s needs your approval before the browser can open: %s\n"+
				"Approve it there and this sign-in continues by itself.\n", machine, link)
		}
	case <-ctx.Done():
	}
}

func validateForwardArgs(m Machine, port int, authURL string) error {
	if strings.TrimSpace(m.DNSName) == "" {
		return errors.New("open url forward: empty machine dns name")
	}
	if port <= 0 || port > 65535 {
		return fmt.Errorf("open url forward: invalid port %d", port)
	}
	return validateOpenURL(authURL)
}

func validateOpenURL(raw string) error {
	if raw == "" || strings.HasPrefix(raw, "-") {
		return fmt.Errorf("open url forward: invalid url %q", raw)
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`"'`+"`$\\", r) {
			return fmt.Errorf("open url forward: unsafe character in url %q", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return fmt.Errorf("open url forward: url must be http or https with a host, got %q", raw)
	}
	return nil
}

// browserProfileName is a browser profile directory name that needs no quoting beyond single quotes.
var browserProfileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _-]{0,63}$`)

// wslEdgeOpen opens the URL in Edge's named profile when Edge is installed, and reports failure for the fallback.
const wslEdgeOpen = `{ for e in '/mnt/c/Program Files (x86)/Microsoft/Edge/Application/msedge.exe' ` +
	`'/mnt/c/Program Files/Microsoft/Edge/Application/msedge.exe'; do ` +
	`if [ -x "$e" ]; then ("$e" --profile-directory='%s' '%s' </dev/null >/dev/null 2>&1 &); exit 0; fi; done; exit 1; }`

// openURLRemoteCommand builds an OS-native browser launch command that waits on stdin EOF without claude-code.
func openURLRemoteCommand(m Machine, authURL, profile string) string {
	if m.IsWindows() {
		escaped := strings.ReplaceAll(authURL, "'", "''")
		psCmd := fmt.Sprintf("Start-Process -FilePath '%s'; [Console]::In.ReadLine() | Out-Null", escaped)
		return powershellEncodedCommand(psCmd)
	}
	var script string
	if m.IsDarwin() {
		script = fmt.Sprintf("open '%s' >/dev/null 2>&1; IFS= read -r _ || true", authURL)
	} else {
		wslCmd := `/mnt/c/Windows/System32/cmd.exe`
		wslRundll := `/mnt/c/Windows/System32/rundll32.exe`
		wslPS := `/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe`
		psArg := fmt.Sprintf("Start-Process '%s'", authURL)
		inProfile := "false"
		if profile != "" {
			inProfile = "(" + fmt.Sprintf(wslEdgeOpen, profile, authURL) + ")"
		}
		script = fmt.Sprintf(
			`if [ -x %s ]; then `+
				`(%s || %s url.dll,FileProtocolHandler '%s' >/dev/null 2>&1 || `+
				`%s -NoProfile -NonInteractive -Command "%s" >/dev/null 2>&1 || `+
				`powershell.exe -NoProfile -NonInteractive -Command "%s" >/dev/null 2>&1); `+
				`else xdg-open '%s' >/dev/null 2>&1; fi; IFS= read -r _ || true`,
			wslCmd, inProfile, wslRundll, authURL, wslPS, psArg, psArg, authURL,
		)
	}
	return shell.Join([]string{"sh", "-c", orphanGuard, "sh", "sh", "-c", script})
}

func (c *Client) waitForwardStart(
	ctx context.Context, host string, port int, ch *child, errBuf *cappedBuffer,
) error {
	timer := time.NewTimer(min(forwardStartupWait, c.opts.ConnectTimeout))
	defer timer.Stop()
	select {
	case waitErr := <-ch.done:
		ch.done <- waitErr
		return fmt.Errorf("open url forward %s:%d: %s", host, port, lastLine(errBuf.String(), fmt.Sprint(waitErr)))
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type urlForward struct {
	once     sync.Once
	mu       sync.Mutex
	closed   bool
	exitErr  error
	closeErr error
	host     string
	port     int
	ch       *child
	errBuf   *cappedBuffer
	closeFn  func() error
}

func newURLForward(
	subCtx context.Context,
	cancel context.CancelFunc,
	host string,
	port int,
	stdin io.Closer,
	ch *child,
	errBuf *cappedBuffer,
	grace time.Duration,
) *urlForward {
	done := make(chan struct{})
	fwd := &urlForward{host: host, port: port, ch: ch, errBuf: errBuf}
	fwd.closeFn = func() error {
		close(done)
		_ = stdin.Close()
		cancel()
		return ch.end(grace)
	}
	go func() {
		select {
		case <-subCtx.Done():
			_ = fwd.Close()
		case <-done:
		}
	}()
	return fwd
}

// Err reports an unexpected ssh exit before Close, or nil while the reverse forward remains active.
func (f *urlForward) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.exitErr != nil {
		return f.exitErr
	}
	select {
	case waitErr := <-f.ch.done:
		f.ch.done <- waitErr
		f.exitErr = fmt.Errorf("open url forward %s:%d: %s",
			f.host, f.port, lastLine(f.errBuf.String(), fmt.Sprint(waitErr)))
		return f.exitErr
	default:
		return nil
	}
}

// Close drops stdin, cancels the forward context, and reaps the ssh process group to free the remote port.
func (f *urlForward) Close() error {
	f.once.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		f.closeErr = f.closeFn()
	})
	return f.closeErr
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const limit = 4096
	if rem := limit - b.buf.Len(); rem > 0 {
		_, _ = b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
