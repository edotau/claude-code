// vendors.go — per-vendor sign-in and verify: agy (gemini), gh, agent Set up verify, tailscale admin credential.
package configure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// AgyStopGrace is how long SIGINT gets to land before AgySignIn escalates to SIGTERM, then to SIGKILL.
var AgyStopGrace = 3 * time.Second

// AgySignIn runs agy on the real terminal and stops it once its login marker appears, on timeout, or when it exits.
func AgySignIn() (ok bool, msg string) {
	defer proc.Preserve()()
	home, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Sprintf("agy: %v", err)
	}
	snaps := agyMarkerSnapsOf(gemini.AgyLoginMarkers(home)) // agy has written its token to either path across versions
	cmd := AgyCommand()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Sprintf("agy: %v", err)
	}
	done := make(chan struct{}) // closed on exit; the login marker, not agy's exit status, decides sign-in
	go func() { _ = cmd.Wait(); close(done) }()
	deadline := time.Now().Add(AgySignInTimeout)
	ticker := time.NewTicker(AgySignInPoll)
	defer ticker.Stop()
	for {
		if snaps.changed() {
			stopAgy(cmd, done)
			return true, fmt.Sprintf("%-10s signed in", "agy")
		}
		select {
		case <-done:
			if snaps.changed() { // agy may have written the marker right before exiting
				return true, fmt.Sprintf("%-10s signed in", "agy")
			}
			return false, "agy: not signed in"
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

// stopAgy stops a still-running agy and its descendants: SIGINT, then SIGTERM, then SIGKILL, each after AgyStopGrace.
func stopAgy(cmd *exec.Cmd, done <-chan struct{}) {
	desc := proc.Descendants(cmd.Process.Pid)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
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

// VerifyAgent asks the agent for "pong" through `claude-code agents ask`, the same request preflight sends.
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
