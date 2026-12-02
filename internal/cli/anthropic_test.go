package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const cliFakeToken = "qzplmoknij"

func TestCmdAnthropicRefusalsDoNotEchoSecrets(t *testing.T) {
	vaulttest.UseFreshKey(t)
	cases := [][]string{
		{"--oauth=" + cliFakeToken},
		{"--x-api-key=" + cliFakeToken},
		{"--oauth", "--x-api-key"},
		{"--x-api-key", "--profile", "anthropic"},
		{"--oauth=MISSING_KEY_FOR_TEST", "--print-env"},
	}
	for _, args := range cases {
		code, out, errOut := hosttest.CaptureOutput(t, func() int { return cmdAnthropic(args) })
		if code == 0 {
			t.Errorf("%q: exit 0", args)
		}
		if strings.Contains(out+errOut, cliFakeToken) {
			t.Errorf("%q echoed the secret: %q", args, out+errOut)
		}
	}
}

// Invariant: every launcher refuses a typed `<profile>:<model>` (exit 2, naming the row's overlay); a plain model launches.
func TestShorthandNeverLeavesTheHarness(t *testing.T) {
	seedAltRows(t)
	want := `use --overlay '{"provider":"anthropic","profile":"alt2"}' --model opus`
	for _, agent := range []string{"claude", "copilot", "opencode", "pi"} {
		code, _, errOut := hosttest.CaptureOutput(t, func() int {
			return Run([]string{"claude-code", agent, "--model", "alt2:opus", "--print-env"})
		})
		if code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("%s --model alt2:opus: exit %d, stderr %q; want 2 naming %s", agent, code, errOut, want)
		}
	}
	code, out, errOut := hosttest.CaptureOutput(t, func() int {
		return Run([]string{"claude-code", "claude", "--profile", "alt2", "--model", "sonnet", "--print-env"})
	})
	if code != 0 || !strings.Contains(out+errOut, "alt") || strings.Contains(out, "alt2:") || strings.Contains(out, "alt:") {
		t.Fatalf("plain model: exit %d, output %q %q; want a launch plan with no prefix", code, out, errOut)
	}
}

// seedAltRows registers anthropic rows alt (default) and alt2, a cross-provider haiku pin and stub agent binaries.
func seedAltRows(t *testing.T) {
	t.Helper()
	vaulttest.UseFreshKey(t)
	dir := cfgDir(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALT_KEY", "test-key")
	t.Setenv(providers.EnvSessionProfile, "")
	stubs, native := filepath.Join(dir, "bin"), t.TempDir() // the harness's agent bin; native claude lives outside it
	if err := os.MkdirAll(stubs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(stubs, "copilot"), filepath.Join(stubs, "opencode"), filepath.Join(stubs, "pi"),
		filepath.Join(native, "claude")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", native+string(os.PathListSeparator)+os.Getenv("PATH"))
	row := func(url string) string {
		return `{"protocol":"anthropic","base_url":"` + url + `","auth":{"type":"key","header":"x-api-key","env":"ALT_KEY"},` +
			`"models":{"opus":"claude-opus-5-5","sonnet":"claude-sonnet-5-5","haiku":"claude-haiku-5-5"}}`
	}
	vaulttest.Put(t, vault.Overlay, "providers", `{"default":"alt","providers":{"anthropic":{"alt":`+
		row("https://alt.example.com")+`,"alt2":`+row("https://alt2.example.com")+`}}}`)
	vaulttest.SetRecord(t, "claude", "aliases.haiku", "alt2:claude-haiku-5-5") // a stored cross-provider pin (D5)
}
