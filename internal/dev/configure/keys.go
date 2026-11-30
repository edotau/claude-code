// Package configure is the `claude-code configure` dialogue: provider, keys, models, agents
// and more sections over the existing provider/secrets/agents verbs, piped or interactive.
// internal/cli installs it as agent.OfferConfigure's auto-configure callback.
package configure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/preflight"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// WarmServedOnChange warms the served cache when a pin changed or the switch flipped on since the run's snapshot.
func WarmServedOnChange(out io.Writer, skip bool, pins map[string]router.PinSpec, wasOn bool) {
	if skip || !providers.ServedRoutingOn() {
		return
	}
	ctx := context.Background()
	current, err := agent.AgentPinsContext(ctx)
	if err != nil {
		fmt.Fprintf(out, "configure: %v\n", err)
		return
	}
	if wasOn && maps.Equal(pins, current) {
		return
	}
	if reg, err := providers.Load(); err == nil {
		preflight.Warm(ctx, out, reg, time.Now())
	}
}

// CurrentProvider is the configured profile (vault pin), falling back to the registry default when unpinned.
func CurrentProvider(reg *providers.Registry) string {
	if cur := profileKey(vault.GetAgentRecord("claude").EffectiveRoute()); cur != "" {
		return cur
	}
	return reg.Default
}

// KeyTarget is one row `configure keys` reports on: a provider-level credential or an agent's own login.
type KeyTarget struct {
	Label     string
	Present   bool
	Source    string              // present: which source/login answered
	LoginArgv []string            // absent + a login CLI exists: offer/run this
	EnvVar    string              // absent + API-key based: prompt writes this var
	FixCmd    string              // piped: the exact command to run instead
	Provider  *providers.Provider // present + keyed: probed live so a stored-but-rejected key is not "present"
	MintArgv  []string            // Max plan: the CLI that mints a long-lived headless token (claude setup-token)
	Headless  bool                // Max plan: a setup-token is stored, so unattended runs survive /login expiry
}

// setupTokenRE matches the long-lived token `claude setup-token` prints once the browser flow completes.
var setupTokenRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`sk-ant-oat\d+-[A-Za-z0-9_-]{20,}`) })

// maxPlanTarget fills the claude row for the Claude Max plan: its /login session plus any stored setup-token.
func maxPlanTarget(kt KeyTarget) KeyTarget {
	kt.LoginArgv = []string{"claude", "auth", "login"}
	kt.MintArgv = []string{"claude", "setup-token"}
	kt.EnvVar = providers.OAuthTokenEnv
	kt.FixCmd = "claude auth login (interactive) · claude setup-token → claude-code vault set secrets " + providers.OAuthTokenEnv + " (headless)"
	kt.Headless = providers.HeadlessOAuthToken() != ""
	st := agent.AuthStatus("claude")
	plan := ""
	if st.PlanHint != "" {
		plan = " (" + st.PlanHint + ")"
	}
	kt.Present = st.Present || kt.Headless
	switch {
	case st.Present && kt.Headless:
		kt.Source = "claude.ai login" + plan + "; headless token set"
	case st.Present:
		kt.Source = "claude.ai login" + plan + "; no headless token"
	case kt.Headless:
		kt.Source = "headless token (" + providers.OAuthTokenEnv + "); not logged in interactively"
	}
	return kt
}

// ConsoleURLs are where each API key is minted; the key option offers to open the page before the paste.
var ConsoleURLs = map[string]string{
	"ANTHROPIC_API_KEY": "https://console.anthropic.com/settings/keys",
	"OPENAI_API_KEY":    "https://platform.openai.com/api-keys",
	"GEMINI_API_KEY":    "https://aistudio.google.com/apikey",
}

// secretLoginArgvs maps known agent secret names to the browser sign-in CLI for that agent.
var secretLoginArgvs = map[string][]string{
	"ANTHROPIC_API_KEY":       {"claude", "auth", "login"},
	"OPENAI_API_KEY":          {"codex", "login"},
	providers.CopilotTokenEnv: {"copilot", "login"},
	"GEMINI_API_KEY":          {"agy"},
	"OPENCODE_API_KEY":        {"opencode", "auth", "login"},
}

// SecretLoginArgv returns a copy of the browser login command for envVar, or nil when none applies.
func SecretLoginArgv(envVar string) []string {
	return slices.Clone(secretLoginArgvs[envVar])
}

// AuthOption is one way to satisfy an absent credential: an agent's browser/device login, or a pasted key.
type AuthOption struct {
	Action string   // one or two words, the picker's first column (Paste API key)
	Desc   string   // one short line, the second column
	Argv   []string // login CLI to run attached to the terminal
	Mint   []string // CLI that prints a long-lived token; captured and stored under env
	Env    string   // name a pasted (or minted) key is stored under in the vault
}

// Label is the piped one-line form of the option.
func (o AuthOption) Label() string { return o.Action + " — " + o.Desc }

// AuthOptions lists every way kt can be satisfied, browser login first; the dialog shows them all.
func AuthOptions(kt KeyTarget) []AuthOption {
	var opts []AuthOption
	if len(kt.LoginArgv) > 0 {
		opts = append(opts, AuthOption{Action: "Browser login", Desc: strings.Join(kt.LoginArgv, " "), Argv: kt.LoginArgv})
	}
	if len(kt.MintArgv) > 0 {
		opts = append(opts, AuthOption{Action: "Mint token", Desc: strings.Join(kt.MintArgv, " ") + " (unattended runs)",
			Mint: kt.MintArgv, Env: kt.EnvVar})
	}
	if kt.EnvVar != "" {
		desc := kt.EnvVar
		if u := ConsoleURLs[kt.EnvVar]; u != "" {
			desc = "create at " + strings.TrimPrefix(u, "https://")
		}
		opts = append(opts, AuthOption{Action: "Paste API key", Desc: desc, Env: kt.EnvVar})
	}
	return opts
}

func KeyTargets(reg *providers.Registry, agentFilter string) ([]KeyTarget, error) {
	var out []KeyTarget
	if agentFilter == "" {
		sel, err := providers.Select(reg, "")
		if err != nil {
			return nil, err
		}
		p := sel.Provider
		fix := "resolve the credential for " + p.Name + " (see `claude-code vault ls providers`)"
		if p.Auth.Env != "" {
			fix = "claude-code vault set secrets " + p.Auth.Env
		}
		kt := KeyTarget{
			Label: "claude", Present: providers.CredentialPresent(p), Source: providers.Resolve(p).Source,
			EnvVar: p.Auth.Env, FixCmd: fix, Provider: p,
		}
		if p.Auth.Method() == providers.AuthCLI {
			kt = maxPlanTarget(kt)
		}
		out = append(out, kt)
	}
	for _, name := range agent.Names() {
		if agentFilter != "" && name != agentFilter {
			continue
		}
		out = append(out, AgentKeyTarget(reg, name))
	}
	return out, nil
}

func AgentKeyTarget(reg *providers.Registry, name string) KeyTarget {
	s, known := agent.LookupSchema(name)
	if st := agent.AuthStatus(name); st.Present {
		kt := KeyTarget{Label: name, Present: true, Source: st.Label()}
		if st.Method == providers.AuthCLI { // a gh account or env token has no sign-in to re-run
			kt.LoginArgv = s.CLI.LoginArgv // rotate: re-run the CLI's own sign-in
		}
		return kt
	}
	if name == "gemini" {
		if p, ok := reg.KeyPresent("google"); ok {
			return KeyTarget{Label: name, Present: true, Source: p.Name + " key", EnvVar: p.Auth.Env, Provider: p}
		}
		return KeyTarget{Label: name, Present: false, LoginArgv: s.CLI.LoginArgv, FixCmd: "run `agy acp --login` to sign in with Google"}
	}
	kt := fallbackKeyTarget(reg, name, s, known)
	if !kt.Present {
		kt.LoginArgv = s.CLI.LoginArgv
	}
	return kt
}

// fallbackKeyTarget is the key target for an agent whose own sign-in is absent.
func fallbackKeyTarget(reg *providers.Registry, name string, s agent.Schema, known bool) KeyTarget {
	if sel, err := providers.Select(reg, ""); err == nil { // only when the agent's own sign-in is absent
		target, note, rerr := s.ResolveTarget(context.Background(), agent.RunOptions{}, reg, sel, false)
		// The agent's own stored config/login is a working setup, not a missing key.
		if errors.Is(rerr, agent.ErrOwnLogin) {
			return KeyTarget{Label: name, Present: true, Source: AfterUsing(note)}
		}
		// A passthrough provider carries another agent's login, never a key this agent can use.
		if rerr == nil && target.Provider.Auth.Method() != providers.AuthCLI && providers.CredentialPresent(target.Provider) {
			return KeyTarget{Label: name, Present: true, Source: target.Provider.Name + " key",
				EnvVar: target.Provider.Auth.Env, Provider: target.Provider}
		}
	}
	hint := "run `claude-code configure agents`"
	if known {
		hint = s.CLI.ConfigureHint
	}
	return KeyTarget{Label: name, Present: false, FixCmd: hint}
}

// Probe live-checks a present keyed credential (4s cap); "" when there is nothing to Probe.
func Probe(kt KeyTarget) (status, detail string) {
	return probeWith(context.Background(), kt.Provider)
}

// probeWith is Probe over a caller-built ctx, bounded by the same 4s cap.
func probeWith(ctx context.Context, p *providers.Provider) (status, detail string) {
	if p == nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return providers.ProbeCredential(ctx, p)
}

// probeTTL is how long a verified/rejected probe result is trusted before re-probing; "unreachable" is never cached.
const probeTTL = 6 * time.Hour

// ProbeCached reuses fresh vault probe results; env overrides and uncached values always probe live.
func ProbeCached(kt KeyTarget) (status, detail string, age time.Duration) {
	var env, src string
	var meta map[string]vault.SecretMeta
	if kt.Provider != nil && kt.Provider.Auth.Env != "" {
		env = kt.Provider.Auth.Env
		meta, src = probeSource(env)
	}
	if src == "vault" {
		if cached, cachedAge, ok := vault.CachedProbe(meta[env], probeTTL, time.Now()); ok {
			return cached, "", cachedAge
		}
	}
	status, detail = Probe(kt)
	if src == "vault" && (status == providers.ProbeVerified || status == providers.ProbeRejected) {
		_ = vault.RecordProbe(env, status, time.Now(), meta[env].SetAt) // a failed cache write leaves the live result intact
	}
	return status, detail, 0
}

// probeSource resolves env's launch source; unreadable vault metadata yields nil, forcing a live probe.
func probeSource(env string) (meta map[string]vault.SecretMeta, src string) {
	meta, err := vault.LoadMeta()
	if err != nil {
		_, src, _, _ = vault.Effective(env) // meta unreadable: fall back to the live-lookup ladder
		return nil, src
	}
	src, _ = vault.Locate(env, meta)
	return meta, src
}

// AfterUsing extracts the fallback description from a ResolveTarget note ("…; using <this>").
func AfterUsing(note string) string {
	if _, after, ok := strings.Cut(note, "using "); ok {
		return after
	}
	return "its own login"
}

// RunMint tees stdout from the token-minting CLI and returns its token only when the command succeeds.
func RunMint(argv []string) (string, error) {
	var token string
	err := withInterrupt(func(ctx context.Context) (err error) {
		token, err = runMintContext(ctx, argv)
		return err
	})
	return token, err
}

// withInterrupt runs fn under a context cancelled by SIGINT or SIGTERM.
func withInterrupt(fn func(ctx context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return fn(ctx)
}

// attachedCommand is argv under ctx; cancel sends SIGINT first, and Go kills it after WaitDelay.
func attachedCommand(ctx context.Context, argv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// runMintContext is RunMint under ctx; the caller asks first, a stray Enter must never start a mint.
func runMintContext(ctx context.Context, argv []string) (string, error) {
	if err := ctxErr(ctx, "mint token"); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := runAttached(ctx, "mint token", argv, io.MultiWriter(os.Stdout, &buf)); err != nil {
		return "", err
	}
	return setupTokenRE().FindString(buf.String()), nil
}

// runAttached runs argv on the real terminal with stdout redirected, then refreshes model lists on success.
func runAttached(ctx context.Context, verb string, argv []string, stdout io.Writer) error {
	argv, err := cliArgv(argv)
	if err != nil {
		return err
	}
	defer proc.Preserve()()
	cmd := attachedCommand(ctx, argv)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, os.Stderr
	err = cmd.Run()
	if cerr := ctxErr(ctx, verb); cerr != nil {
		return cerr
	}
	if err != nil {
		return err
	}
	DiscoverAfterSignin()
	return nil
}

// DiscoverAfterSignin refreshes copilot's and opencode's model lists in the background after a successful sign-in.
func DiscoverAfterSignin() {
	if reg, err := providers.Load(); err == nil {
		preflight.DiscoverAfterAuth(reg)
	}
}

// ctxErr wraps ctx's error under verb when ctx is already done, else nil.
func ctxErr(ctx context.Context, verb string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", verb, err)
	}
	return nil
}

// RunLogin execs an agent's own login CLI on the real terminal, without a second [y/N] confirmation.
func RunLogin(argv []string) error {
	return withInterrupt(func(ctx context.Context) error { return runAttached(ctx, "login", argv, os.Stdout) })
}

// cliArgv resolves a known agent CLI in argv[0] to its installed binary path; other commands pass through.
func cliArgv(argv []string) ([]string, error) {
	name, ok := paths.AgentName(argv[0])
	if !ok {
		return argv, nil
	}
	bin, err := paths.AgentBin(name)
	if err != nil {
		return nil, err
	}
	resolved := slices.Clone(argv)
	resolved[0] = bin
	return resolved, nil
}

// ProbeValue live-checks a candidate for p without storing it; it rides the probe's ctx, never the process env.
func ProbeValue(p *providers.Provider, envVar, candidate string) (status, detail string) {
	return probeWith(providers.WithCredentialOverride(context.Background(), envVar, candidate), p)
}

// RotateOptions lists how an already-present kt can be rotated: its own CLI first, else a plain paste.
func RotateOptions(kt KeyTarget) []AuthOption {
	var opts []AuthOption
	if len(kt.LoginArgv) > 0 {
		opts = append(opts, AuthOption{Action: "Login", Desc: strings.Join(kt.LoginArgv, " ") + " · browser sign-in, refreshes the session", Argv: kt.LoginArgv})
	}
	if len(kt.MintArgv) > 0 {
		opts = append(opts, AuthOption{Action: "OAuth token", Desc: strings.Join(kt.MintArgv, " ") + " · mints a new token, rotates " + kt.EnvVar,
			Mint: kt.MintArgv, Env: kt.EnvVar})
	}
	if len(opts) == 0 && kt.EnvVar != "" && kt.Provider != nil {
		opts = append(opts, AuthOption{Action: "API key", Desc: "paste a new " + kt.EnvVar + " · rotates the stored key", Env: kt.EnvVar})
	}
	return opts
}

// TrackedSecret is one row of the secrets dialog: a name the harness knows of and where it resolves today.
type TrackedSecret struct {
	Name     string
	Source   string // vault|env|"" (missing)
	Shadowed string // vault|"" — a stored value an env var is shadowing
	Users    string // providers that read it, or a short role
}

// TrackedSecrets combines provider auth.env names, the setup-token, and every secret stored in the vault.
func TrackedSecrets(reg *providers.Registry) []TrackedSecret {
	users := map[string][]string{
		providers.OAuthTokenEnv: {"claude -p (setup-token)"},
	}
	for _, n := range reg.Names() {
		if env := reg.Providers[n].Auth.Env; env != "" {
			users[env] = append(users[env], n)
		}
	}
	meta, metaErr := vault.LoadMeta()
	addCustomUsers(users, meta, metaErr)
	out := make([]TrackedSecret, 0, len(users))
	for name, u := range users {
		src, shadowed := locateSecret(name, meta, metaErr)
		out = append(out, TrackedSecret{Name: name, Source: src, Shadowed: shadowed, Users: strings.Join(u, ", ")})
	}
	slices.SortFunc(out, func(a, b TrackedSecret) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// addCustomUsers marks every stored secret no provider reads as "custom".
func addCustomUsers(users map[string][]string, meta map[string]vault.SecretMeta, metaErr error) {
	var names []string
	if metaErr != nil {
		// Names reads vault names without decoding records, which may still work when metadata is unreadable.
		names = vault.Names()
	} else {
		for env := range meta {
			names = append(names, env)
		}
	}
	for _, env := range names {
		if _, ok := users[env]; !ok {
			users[env] = []string{"custom"}
		}
	}
}

// locateSecret resolves where name comes from today and any vault value an env var shadows.
func locateSecret(name string, meta map[string]vault.SecretMeta, metaErr error) (src, shadowed string) {
	if metaErr == nil {
		return vault.Locate(name, meta)
	}
	var err error
	if _, src, err = vault.EffectiveSecret(name); err != nil {
		src = "unreadable"
	} else if src == "env" {
		_, _, shadowed, _ = vault.Effective(name)
	}
	return src, shadowed
}

// ParseAssignment splits a pasted `export NAME="value"`, `NAME=value` or bare value (name "") and strips quotes.
func ParseAssignment(raw string) (name, value string) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSpace(strings.TrimPrefix(s, "export "))
	if k, v, ok := strings.Cut(s, "="); ok && strings.Trim(v, "=") != "" && vault.EnvName().MatchString(k) && strings.ToUpper(k) == k {
		name, s = k, strings.TrimSpace(v)
	}
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	return name, s
}

// StoreSecret seals a value (the vault's own checks only) and clears the auth marks of the providers that read it.
func StoreSecret(name, value string) error {
	if err := vault.Store(name, value); err != nil {
		return err
	}
	router.ClearSecretAuth(name)
	return nil
}

// SaveEnvEdit saves the secret before the env reference; the menu separately confirms and reports old-secret deletion.
func SaveEnvEdit(name, raw, secret string) error {
	if secret == "" {
		return providers.SetCustomEnv(name, raw)
	}
	if err := StoreSecret(name, secret); err != nil {
		return err
	}
	if err := providers.SetCustomEnv(name, raw); err != nil {
		return fmt.Errorf("secret %s already sealed, env reference not saved: %w", name, err)
	}
	return nil
}

// ImportablePairs keeps the pairs that validate; each one that does not joins problems by name, never by value.
func ImportablePairs(pairs []vault.Pair, problems []string) ([]vault.Pair, []string) {
	var ok []vault.Pair
	out := slices.Clone(problems)
	for _, p := range pairs {
		if err := agent.ValidateVaultSecret(p.Name, p.Value); err != nil {
			out = append(out, fmt.Sprintf("%s: %v", p.Name, err))
			continue
		}
		ok = append(ok, p)
	}
	return ok, out
}

// StoreImport stores each pair in order, calling stored after each success; an error names the failing pair.
func StoreImport(pairs []vault.Pair, stored func(name string)) error {
	for _, p := range pairs {
		err := agent.ValidateVaultSecret(p.Name, p.Value)
		if err == nil {
			err = StoreSecret(p.Name, p.Value)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", p.Name, err)
		}
		stored(p.Name)
	}
	return nil
}
