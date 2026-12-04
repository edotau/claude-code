// vendors.go — per-vendor sign-in and verify: agy (gemini), gh, agent Set up verify, tailscale admin credential.
package configure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/dev/github"
	"github.com/edotau/claude-code/internal/dev/preflight"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// AgyCommand builds the agy process a sign-in launches; tests replace it with a fake binary.
var AgyCommand = func() *exec.Cmd {
	bin, err := paths.AgentBin("agy")
	if err != nil {
		return &exec.Cmd{Err: err}
	}
	return exec.Command(bin, "acp", "--login") // prints a link; the oauth-callback page's code is pasted back, SSH included
}

// AgySignInPoll is how often runAgy checks for agy's own login marker once it's running.
var AgySignInPoll = 500 * time.Millisecond

// AgySignInTimeout bounds how long AgySignIn waits for a sign-in before giving up and stopping agy.
var AgySignInTimeout = 10 * time.Minute

// AgyStopGrace is how long SIGTERM gets to land before AgySignIn escalates to SIGINT, then to SIGKILL.
var AgyStopGrace = 3 * time.Second

// agyOAuthSuccessMarker is the line agy writes to --log-file once Google OAuth succeeds.
const agyOAuthSuccessMarker = "OAuth: authenticated successfully as "

// AgySignIn runs agy on the terminal and stops it once OAuth succeeds (log line or marker), or on cancel/timeout.
func AgySignIn() (ok bool, msg string) {
	defer proc.Preserve()()
	home, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Sprintf("agy: %v", err)
	}
	snaps := agyMarkerSnapsOf(gemini.AgyLoginMarkers(home))
	cmd := AgyCommand()
	logPath := attachAgyLog(cmd)
	if logPath != "" {
		defer func() { _ = os.Remove(logPath) }()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Sprintf("agy: %v", err)
	}
	ok, msg = waitAgySignIn(cmd, snaps, logPath)
	if proc.IsTerminal(os.Stdout) {
		_, _ = os.Stdout.WriteString("\x1b[?1049l\x1b[?2004l")
	}
	return ok, msg
}

// attachAgyLog appends --log-file <tmp> for an agy command (bare or acp --login); sh test scripts stay untouched.
func attachAgyLog(cmd *exec.Cmd) string {
	if cmd == nil || cmd.Err != nil || len(cmd.Args) == 0 {
		return ""
	}
	isAgy := len(cmd.Args) == 1 || (len(cmd.Args) == 3 && cmd.Args[1] == "acp" && cmd.Args[2] == "--login")
	if !isAgy {
		return ""
	}
	f, err := os.CreateTemp("", "agy-signin-*.log")
	if err != nil {
		return ""
	}
	path := f.Name()
	_ = f.Close()
	cmd.Args = append(cmd.Args, "--log-file", path)
	return path
}

// agySignedInFromLog reads agy's --log-file for the OAuth success line and returns the authenticated email.
func agySignedInFromLog(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	_, after, found := strings.Cut(string(b), agyOAuthSuccessMarker)
	if !found {
		return "", false
	}
	email, _, _ := strings.Cut(after, "\n")
	return strings.TrimSpace(email), true
}

// agySignedInMsg formats the sign-in message, including email when agy logged one.
func agySignedInMsg(email string) string {
	if email != "" {
		return fmt.Sprintf("%-10s signed in (%s)", "agy", email)
	}
	return fmt.Sprintf("%-10s signed in", "agy")
}

// waitAgySignIn polls snaps and logPath until agy authenticates, exits, is interrupted, or times out.
func waitAgySignIn(cmd *exec.Cmd, snaps agyMarkerSnaps, logPath string) (ok bool, msg string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	deadline := time.Now().Add(AgySignInTimeout)
	ticker := time.NewTicker(AgySignInPoll)
	defer ticker.Stop()
	check := func() (string, bool) {
		if email, ok := agySignedInFromLog(logPath); ok {
			return email, true
		}
		return "", snaps.changed()
	}
	for {
		if email, signedIn := check(); signedIn {
			stopAgy(cmd, done)
			return true, agySignedInMsg(email)
		}
		select {
		case <-done:
			if email, signedIn := check(); signedIn {
				return true, agySignedInMsg(email)
			}
			return false, "agy: not signed in"
		case <-ctx.Done():
			stopAgy(cmd, done)
			return false, "agy: sign-in cancelled"
		case now := <-ticker.C:
			if now.After(deadline) {
				stopAgy(cmd, done)
				return false, "agy: not signed in (timed out)"
			}
		}
	}
}

type agyMarkerSnap struct {
	path   string
	before []byte
	info   os.FileInfo
}

type agyMarkerSnaps []agyMarkerSnap

func agyMarkerSnapsOf(markers []string) agyMarkerSnaps {
	var s agyMarkerSnaps
	for _, p := range markers {
		b, _ := os.ReadFile(p)
		fi, _ := os.Stat(p)
		s = append(s, agyMarkerSnap{p, b, fi})
	}
	return s
}

// changed reports whether any marker was written or rewritten since the snapshot.
func (s agyMarkerSnaps) changed() bool {
	return slices.ContainsFunc(s, func(m agyMarkerSnap) bool { return agySignedInSince(m.path, m.before, m.info) })
}

func agySignedInSince(marker string, before []byte, beforeInfo os.FileInfo) bool {
	after, err := os.ReadFile(marker)
	if err != nil || len(after) == 0 {
		return false
	}
	if !bytes.Equal(after, before) {
		return true
	}
	afterInfo, err := os.Stat(marker)
	return err == nil && (beforeInfo == nil || !afterInfo.ModTime().Equal(beforeInfo.ModTime()))
}

// stopAgy stops a still-running agy and its descendants: SIGTERM, then SIGINT, then SIGKILL, each after AgyStopGrace.
func stopAgy(cmd *exec.Cmd, done <-chan struct{}) {
	desc := proc.Descendants(cmd.Process.Pid)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		_ = cmd.Process.Signal(sig)
		signalAliveDescendants(desc, sig)
		if waitAgy(done, desc) {
			return
		}
	}
	_ = cmd.Process.Kill()
	signalAliveDescendants(desc, syscall.SIGKILL)
	<-done
}

func waitAgy(done <-chan struct{}, pids []int) bool {
	deadline := time.NewTimer(AgyStopGrace)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			if !slices.ContainsFunc(pids, proc.Alive) {
				return true
			}
		default:
		}
		select {
		case <-deadline.C:
			return false
		case <-ticker.C:
		}
	}
}

func signalAliveDescendants(pids []int, sig syscall.Signal) {
	self := os.Getpid()
	for _, pid := range pids {
		if pid <= 1 || pid == self || !proc.Alive(pid) {
			continue
		}
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(sig)
		}
	}
}

// ghStatus is what `gh auth status` reports: binary present, logged in, account name — never a token.
type ghStatus struct {
	Found    bool
	LoggedIn bool
	Account  string
}

// GHAuthCheck runs `gh auth status` (8s cap); logged in is a zero exit or an active account in hosts.yml, naming it.
func GHAuthCheck() ghStatus {
	bin, err := exec.LookPath("gh")
	if err != nil {
		return ghStatus{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err = exec.CommandContext(ctx, bin, "auth", "status").Run()
	account := github.GHActiveAccount() // `gh auth status` lists the first account, not the active one
	return ghStatus{Found: true, LoggedIn: err == nil || account != "", Account: account}
}

// WriteGithubCopilotModels validates and merges picks and fallback into vault overlay/providers.
func WriteGithubCopilotModels(picks map[string]string, fallback string) error {
	for _, alias := range []string{models.Opus, models.Sonnet, models.Haiku} {
		if strings.TrimSpace(picks[alias]) == "" {
			return fmt.Errorf("github-copilot models: %s model is empty", alias)
		}
	}
	if fallback == "auto" {
		return errors.New(`github-copilot opencode_fallback: "auto" is not a valid fallback (opencode's own catalog has no alias by that name)`)
	}
	fields := map[string]any{"models": picks}
	if fallback != "" {
		fields["opencode_fallback"] = fallback
	}
	reg, err := providers.Load()
	if err != nil {
		return err
	}
	p := reg.ProfileBy("github", providers.AuthCLI)
	if p == nil {
		return errors.New("github models: no github profile in the registry")
	}
	return providers.SetProviderFields(p.Name, fields)
}

// setupVerifyTimeout caps the one small real request the verify step sends.
const setupVerifyTimeout = 2 * time.Minute

// QuotaFailure reports a verify error that means exhausted credits or a rate limit, not bad credentials.
func QuotaFailure(err error) bool {
	k := retry.Classify("", err, false).Kind
	return k == retry.KindQuota || k == retry.KindRateLimit
}

// VerifyAgent asks the agent for "pong" through `claude-code agents dispatch`, the same request preflight sends.
func VerifyAgent(ctx context.Context, agent string) error {
	bin, err := paths.SelfBinary()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, setupVerifyTimeout)
	defer cancel()
	pin := preflight.Pin{Agent: agent, Status: preflight.StatusOK, Served: "n/a"}
	for _, p := range preflight.LivePongs(ctx, bin, []preflight.Pin{pin}) {
		if !p.OK {
			return errors.New(p.Err)
		}
	}
	return nil
}

// HasAdminCredential reports, by name only, whether a tailscale admin credential (OAuth pair or API key) is set.
func HasAdminCredential() bool {
	return hasSecretPresent("TAILSCALE_API_KEY") ||
		(hasSecretPresent("TAILSCALE_OAUTH_CLIENT_ID") && hasSecretPresent("TAILSCALE_OAUTH_CLIENT_SECRET"))
}

// hasSecretPresent checks presence only; an unreadable vault counts as present so no credential is re-requested.
func hasSecretPresent(name string) bool {
	src, err := vault.HasSecretErr(name)
	return err != nil || src != ""
}
