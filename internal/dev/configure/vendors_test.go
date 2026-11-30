package configure

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// An agy that ignores SIGINT and SIGTERM is SIGKILLed after the grace, so stopAgy returns instead of hanging.
func TestStopAgyEscalatesToKill(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh")
	orig := AgyStopGrace
	AgyStopGrace = 100 * time.Millisecond
	t.Cleanup(func() { AgyStopGrace = orig })
	cmd := exec.Command("sh", "-c", `trap "" INT TERM; echo ready; while :; do sleep 0.05; done`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 6)); err != nil { // "ready\n": the traps are installed
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stopped := make(chan struct{})
	go func() { stopAgy(cmd, done); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("stopAgy did not return for an agy that ignores SIGINT and SIGTERM")
	}
}

// A descendant that ignores SIGINT and SIGTERM and outlives its parent shell is killed too.
func TestStopAgyKillsStubbornDescendant(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh")
	orig := AgyStopGrace
	AgyStopGrace = 100 * time.Millisecond
	t.Cleanup(func() { AgyStopGrace = orig })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	// The exec'd sleep keeps the shell's pid and its ignored signals: one stubborn process holding stdout.
	cmd := exec.Command("sh", "-c", `trap 'exit 0' INT TERM; sh -c 'trap "" INT TERM; echo $$; exec sleep 3600' & wait`)
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	_ = w.Close()
	var pid int
	if _, err := fmt.Fscanln(r, &pid); err != nil {
		t.Fatal(err)
	}
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Kill() })
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	exited := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, r); close(exited) }()
	stopAgy(cmd, done)
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("descendant still holds stdout open after its parent exited and stopAgy returned")
	}
}

func TestHasAdminCredentialRequiresCompleteCredential(t *testing.T) {
	for _, tc := range []struct {
		name, id, secret, key string
		present               bool
	}{
		{"none", "", "", "", false},
		{"id only", "client-id", "", "", false},
		{"secret only", "", "client-secret", "", false},
		{"oauth pair", "client-id", "client-secret", "", true},
		{"api key", "", "", "api-key", true},
		{"api key with incomplete oauth", "client-id", "", "api-key", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vaulttest.Use(t)
			for name, value := range map[string]string{
				"TAILSCALE_OAUTH_CLIENT_ID":     tc.id,
				"TAILSCALE_OAUTH_CLIENT_SECRET": tc.secret,
				"TAILSCALE_API_KEY":             tc.key,
			} {
				t.Setenv(name, "")
				if value != "" {
					vaulttest.Secret(t, name, value)
				}
			}
			if got := HasAdminCredential(); got != tc.present {
				t.Fatalf("HasAdminCredential = %v, want %v", got, tc.present)
			}
		})
	}
}

func TestAgyCommandMissingVendorStartFails(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("PATH", t.TempDir())
	cmd := AgyCommand()
	if cmd == nil {
		t.Fatal("agyCommand returned nil")
	}
	if err := cmd.Start(); err == nil {
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		t.Fatal("Start succeeded without bin/gemini")
	} else if !strings.Contains(err.Error(), filepath.Join(cfg, "bin", "gemini")) ||
		!strings.Contains(err.Error(), "not installed") {
		t.Errorf("Start error = %v, want missing bin/gemini error", err)
	}
}

func TestAgySignInDetectsLogAuthAndStopsAgy(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh")
	t.Setenv("HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "fake-agy")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--log-file\" ] && [ -n \"$2\" ]; then\n" +
		"  printf 'I1130 13:57:58 server_oauth.go:226] OAuth: authenticated successfully as user@example.com\\n' > \"$2\"\n" +
		"fi\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origCmd, origPoll, origGrace := AgyCommand, AgySignInPoll, AgyStopGrace
	t.Cleanup(func() { AgyCommand, AgySignInPoll, AgyStopGrace = origCmd, origPoll, origGrace })
	AgySignInPoll, AgyStopGrace = 20*time.Millisecond, 50*time.Millisecond
	AgyCommand = func() *exec.Cmd { return exec.Command(bin) }

	ok, msg := AgySignIn()
	if !ok || !strings.Contains(msg, "signed in (user@example.com)") {
		t.Fatalf("AgySignIn = (%v, %q), want signed in (user@example.com)", ok, msg)
	}
}

func TestAgySignInLogMissingAuthExitsNotSignedIn(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh")
	t.Setenv("HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	origCmd, origPoll := AgyCommand, AgySignInPoll
	t.Cleanup(func() { AgyCommand, AgySignInPoll = origCmd, origPoll })
	AgySignInPoll = 20 * time.Millisecond
	AgyCommand = func() *exec.Cmd { return exec.Command(bin) }

	if ok, msg := AgySignIn(); ok || !strings.Contains(msg, "not signed in") {
		t.Fatalf("AgySignIn = (%v, %q), want false / not signed in", ok, msg)
	}
}

// flatOverlayRows flattens the stored nested overlay {provider:{profile:row}} to {profile:row}.
func flatOverlayRows(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var nested map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &nested); err != nil {
		t.Fatal(err)
	}
	flat := map[string]json.RawMessage{}
	for _, rows := range nested {
		maps.Copy(flat, rows)
	}
	return flat
}

func readOverlay(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw, err := providers.OverlayDoc()
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// WriteGithubCopilotModels merges opus/sonnet/haiku into the overlay, preserving every other entry and root key.
func TestWriteGithubCopilotModelsMergesIntoOverlay(t *testing.T) {
	hosttest.GithubScratch(t)
	existing := `{"default":"gw","providers":{"anthropic":{"gw":{"protocol":"anthropic","base_url":"https://gw.example.com","auth":{"type":"none"}}},"github":{"copilot":{"protocol":"openai","base_url":"https://api.githubcopilot.com","auth":{"type":"cli","login":"copilot"}}}}}`
	vaulttest.Put(t, vault.Overlay, "providers", existing)
	picks := map[string]string{models.Opus: "gpt-6.1-sol", models.Sonnet: "claude-sonnet-5.5", models.Haiku: "claude-haiku-4.5"}
	if err := WriteGithubCopilotModels(picks, ""); err != nil {
		t.Fatalf("WriteGithubCopilotModels: %v", err)
	}
	doc := readOverlay(t)
	if string(doc["default"]) != `"gw"` {
		t.Errorf("default = %s, want it preserved", doc["default"])
	}
	provs := flatOverlayRows(t, doc["providers"])
	if _, ok := provs["gw"]; !ok {
		t.Error("the unrelated gw provider entry was dropped")
	}
	var copilotEntry struct {
		Auth   json.RawMessage   `json:"auth"`
		Models map[string]string `json:"models"`
	}
	if err := json.Unmarshal(provs["copilot"], &copilotEntry); err != nil {
		t.Fatal(err)
	}
	if copilotEntry.Auth == nil {
		t.Error("copilot's pre-existing auth block was dropped")
	}
	if copilotEntry.Models[models.Opus] != "gpt-6.1-sol" || copilotEntry.Models[models.Sonnet] != "claude-sonnet-5.5" || copilotEntry.Models[models.Haiku] != "claude-haiku-4.5" {
		t.Errorf("models = %+v, want the three picks written", copilotEntry.Models)
	}
}

// The overlay's prior bytes are retained in the vault when the new overlay replaces it.
func TestWriteGithubCopilotModelsKeepsPreviousOverlay(t *testing.T) {
	hosttest.GithubScratch(t)
	original := `{"providers":{"github":{"personal":{"protocol":"openai","base_url":"https://api.githubcopilot.com","auth":{"type":"cli","login":"copilot"},"models":{"opus":"old-opus"}}}}}`
	vaulttest.Put(t, vault.Overlay, "providers", original)
	picks := map[string]string{models.Opus: "new-opus", models.Sonnet: "new-sonnet", models.Haiku: "new-haiku"}
	if err := WriteGithubCopilotModels(picks, ""); err != nil {
		t.Fatalf("WriteGithubCopilotModels: %v", err)
	}
	if err := vault.View(func(tx *vault.Tx) error {
		got, ok := tx.Get(vault.Overlay, "providers.prev")
		if !ok {
			t.Error("no previous overlay retained in vault overlay/providers.prev")
		}
		if got != original {
			t.Errorf("previous overlay = %q, want the original overlay %q", got, original)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// WriteGithubCopilotModels (the "GitHub (opencode fallback)" section's pick) changes only the
// github-copilot provider overlay; it must never touch the COPILOT_MODEL pin that copilot's own
// launch and configure page read, even when a pin is already set to something else.
func TestWriteGithubCopilotModelsLeavesCopilotModelPinUntouched(t *testing.T) {
	hosttest.GithubScratch(t)
	vaulttest.SetRecord(t, "copilot", "model", "claude-opus-5.5")
	picks := map[string]string{models.Opus: "gpt-6.1-sol", models.Sonnet: "claude-sonnet-5.5", models.Haiku: "claude-haiku-4.5"}
	if err := WriteGithubCopilotModels(picks, ""); err != nil {
		t.Fatalf("WriteGithubCopilotModels: %v", err)
	}
	if got := vault.GetAgentRecord("copilot").Model; got != "claude-opus-5.5" {
		t.Errorf("COPILOT_MODEL pin = %q, want unchanged claude-opus-5.5: the fallback section must not touch it", got)
	}
}

// fallback="auto" is rejected outright: opencode's own catalog has no "auto" alias, so substituting
// it right back in would defeat the whole point of opencode_fallback. The overlay must stay untouched.
func TestWriteGithubCopilotModelsRejectsAutoFallback(t *testing.T) {
	hosttest.GithubScratch(t)
	picks := map[string]string{models.Opus: "gpt-6.1-sol", models.Sonnet: "claude-sonnet-5.5", models.Haiku: "auto"}
	err := WriteGithubCopilotModels(picks, "auto")
	if err == nil {
		t.Fatal("WriteGithubCopilotModels: want an error rejecting fallback=\"auto\"")
	}
	if !strings.Contains(err.Error(), "auto") {
		t.Errorf("error = %v, want it to name \"auto\"", err)
	}
	if _, err := providers.OverlayDoc(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a rejected fallback must not write the overlay at all: got %v, want fs.ErrNotExist", err)
	}
}

// fallback="" (no alias resolved to "auto") leaves any opencode_fallback the overlay already set alone.
func TestWriteGithubCopilotModelsEmptyFallbackLeavesExistingUnchanged(t *testing.T) {
	hosttest.GithubScratch(t)
	original := `{"providers":{"github":{"personal":{"protocol":"openai","base_url":"https://api.githubcopilot.com","auth":{"type":"cli","login":"copilot"},"opencode_fallback":"mai-code-1.1-flash","models":{"opus":"old-opus"}}}}}`
	vaulttest.Put(t, vault.Overlay, "providers", original)
	picks := map[string]string{models.Opus: "claude-opus-5.5", models.Sonnet: "claude-sonnet-5.5", models.Haiku: "claude-haiku-4.5"}
	if err := WriteGithubCopilotModels(picks, ""); err != nil {
		t.Fatalf("WriteGithubCopilotModels: %v", err)
	}
	doc := readOverlay(t)
	provs := flatOverlayRows(t, doc["providers"])
	var entry struct {
		OpencodeFallback string `json:"opencode_fallback"`
	}
	if err := json.Unmarshal(provs["personal"], &entry); err != nil {
		t.Fatal(err)
	}
	if entry.OpencodeFallback != "mai-code-1.1-flash" {
		t.Errorf("opencode_fallback = %q, want the pre-existing value left untouched", entry.OpencodeFallback)
	}
}

// Every opus/sonnet/haiku alias must be a non-empty id; a missing one is rejected before anything is written.
func TestWriteGithubCopilotModelsRejectsEmptySlot(t *testing.T) {
	hosttest.GithubScratch(t)
	picks := map[string]string{models.Opus: "gpt-6.1-sol", models.Sonnet: "", models.Haiku: "claude-haiku-4.5"}
	if err := WriteGithubCopilotModels(picks, ""); err == nil {
		t.Fatal("WriteGithubCopilotModels: want an error for an empty sonnet alias")
	}
	if _, err := providers.OverlayDoc(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a rejected pick set must not write the overlay at all: got %v, want fs.ErrNotExist", err)
	}
}

func TestHasAdminCredential(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAILSCALE_OAUTH_CLIENT_ID", "")
	t.Setenv("TAILSCALE_OAUTH_CLIENT_SECRET", "")
	t.Setenv("TAILSCALE_API_KEY", "")
	t.Setenv("PATH", t.TempDir()) // no secret-tool: the host keyring must not answer
	if HasAdminCredential() {
		t.Error("hasAdminCredential() = true with nothing set, want false")
	}
	t.Setenv("TAILSCALE_API_KEY", "qZpdfmjkgeoi")
	if !HasAdminCredential() {
		t.Error("hasAdminCredential() = false with TAILSCALE_API_KEY set, want true")
	}
}

func TestAgyMarkerSnapsChangedOnlyOnNewWrite(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "stale")
	fresh := filepath.Join(dir, "fresh")
	if err := os.WriteFile(stale, []byte("old-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	snaps := agyMarkerSnapsOf([]string{stale, fresh})
	if snaps.changed() {
		t.Fatal("a stale legacy token must not report sign-in complete")
	}
	if err := os.WriteFile(fresh, []byte("new-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !snaps.changed() {
		t.Fatal("a newly written marker must report sign-in complete")
	}
}
