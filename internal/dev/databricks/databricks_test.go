package databricks

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/databricks/oauth"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

type call struct {
	bin  string
	argv []string
	env  []string
}

type fakeChild struct {
	calls []call
	smoke string // stdout for the smoke prompt
	code  int
	err   error
}

func (f *fakeChild) spawn(bin string, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	f.calls = append(f.calls, call{bin: bin, argv: slices.Clone(argv), env: slices.Clone(env)})
	if f.err != nil {
		return 0, f.err
	}
	_, _ = io.WriteString(stdout, f.smoke)
	return f.code, nil
}

func useFake(t *testing.T, f *fakeChild) {
	t.Helper()
	old := spawn
	spawn = f.spawn
	oldCtx := spawnCtx
	spawnCtx = func(_ context.Context, bin string, argv, env []string, in io.Reader, out, errw io.Writer) (int, error) {
		return f.spawn(bin, argv, env, in, out, errw)
	}
	t.Cleanup(func() { spawn, spawnCtx = old, oldCtx })
}

func argValue(argv []string, flag string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag {
			return argv[i+1]
		}
	}
	return ""
}

// threeProfiles defines three opaque Databricks profiles so the plan tests never read the real vault.
const threeProfiles = `{"providers":{"databricks":{"aa":{"preset":"databricks",` + dbxHost + `},"bb":{"preset":"databricks",` +
	dbxHost + `},"cc":{"preset":"databricks",` + dbxHost + `}}}}`

// oauthRow is a Databricks u2m row; threeOAuth is threeProfiles with a login type, so seedLogins can make one usable.
const oauthRow = `{"preset":"databricks",` + dbxHost + `,"auth":{"type":"oauth"}}`

const threeOAuth = `{"providers":{"databricks":{"aa":` + oauthRow + `,"bb":` + oauthRow + `,"cc":` + oauthRow + `}}}`

// opusDefault is the default model for the seeded rows: the opus alias at 1M, as the row spells it.
func opusDefault(t *testing.T, name string) string {
	t.Helper()
	reg, err := providers.Load()
	if err != nil || reg.Providers[name] == nil {
		t.Fatalf("profile %q: %v", name, err)
	}
	return reg.Providers[name].WireModel(aliasID(models.Opus))
}

// TestPlanTable pins the default model, profile selection, passthrough order and --profile forms.
func TestPlanTable(t *testing.T) {
	seedOverlay(t, threeOAuth)
	seedLogins(t, "aa", "bb", "cc")
	stubLive(t, map[string]int{"aa": 2, "bb": 1, "cc": 0})
	t.Setenv(providers.EnvSessionProfile, "")
	def := opusDefault(t, "bb")
	tests := []struct {
		name     string
		args     []string
		wantProv string
		wantMod  string
		wantRest []string
	}{
		{"model only takes the idle cc", []string{"sonnet"}, "cc", "sonnet", nil},
		{"--profile bb", []string{"--profile", "bb"}, "bb", def, nil},
		{"--profile after flags", []string{"--print", "hi", "--profile", "cc"}, "cc", def, []string{"--print", "hi"}},
		{"--profile= form", []string{"--profile=bb"}, "bb", def, nil},
		{"model + --profile=cc", []string{"haiku", "--profile=cc"}, "cc", "haiku", nil},
		{"rest order kept", []string{"--profile", "cc", "ask", "hello world"}, "cc", def, []string{"ask", "hello world"}},
		{"flags-first keeps default model", []string{"--print", "hi", "--profile=bb"}, "bb", def, []string{"--print", "hi"}},
		{"only MODEL is taken", []string{"sonnet", "haiku", "--profile=bb"}, "bb", "sonnet", []string{"haiku"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := plan(context.Background(), tt.args)
			if err != nil {
				t.Fatalf("plan(%q) error: %v", tt.args, err)
			}
			if p.Provider != tt.wantProv || p.Model != tt.wantMod {
				t.Errorf("got profile %q model %q, want %q %q", p.Provider, p.Model, tt.wantProv, tt.wantMod)
			}
			if !slices.Equal(p.Rest, tt.wantRest) {
				t.Errorf("rest = %q, want %q", p.Rest, tt.wantRest)
			}
		})
	}
}

func mustLoad(t *testing.T) *providers.Registry {
	t.Helper()
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// seedLogins stores a fixture login for each named profile, so launchProfile counts it usable.
func seedLogins(t *testing.T, names ...string) {
	t.Helper()
	reg := mustLoad(t)
	for _, n := range names {
		t.Setenv(providers.AuthSecretName(reg.Providers[n]), "qwzxplmrtvbn")
	}
}

// stubLive fixes each workspace's live load for the test.
func stubLive(t *testing.T, load map[string]int) {
	prev := workspaceLive
	t.Cleanup(func() { workspaceLive = prev })
	workspaceLive = func([]*providers.Provider) map[string]int { return load }
}

// TestResolveProfileOrder pins explicit, then session, then the CLAUDE_PROFILE pin, then the first Databricks profile.
func TestResolveProfileOrder(t *testing.T) {
	seedOverlay(t, threeProfiles)
	reg := mustLoad(t)
	first := providers.DatabricksProfiles(reg)[0]
	t.Setenv(providers.EnvSessionProfile, "")
	if got := resolveProfile(context.Background(), reg, "zz"); got != "zz" {
		t.Errorf("explicit = %q, want zz", got)
	}
	if got := resolveProfile(context.Background(), reg, ""); got != first {
		t.Errorf("no pin = %q, want the first profile %q", got, first)
	}
	vaulttest.SetRecord(t, "claude", "profile", "cc")
	if got := resolveProfile(context.Background(), reg, ""); got != "cc" {
		t.Errorf("pinned = %q, want cc", got)
	}
	t.Setenv(providers.EnvSessionProfile, "bb")
	if got := resolveProfile(context.Background(), reg, ""); got != "bb" {
		t.Errorf("session = %q, want bb", got)
	}
	t.Setenv(providers.EnvSessionProfile, "not-databricks") // shadows the pin of the same name
	if got := resolveProfile(context.Background(), reg, ""); got != first {
		t.Errorf("non-Databricks session = %q, want the first profile %q", got, first)
	}
}

// TestLaunchProfileRanksUnchosenFallback moves only the unchosen launch fallback to the idlest workspace.
func TestLaunchProfileRanksUnchosenFallback(t *testing.T) {
	seedOverlay(t, threeOAuth)
	reg := mustLoad(t)
	stubLive(t, map[string]int{"aa": 2, "bb": 1, "cc": 0})
	t.Setenv(providers.EnvSessionProfile, "")
	ctx := context.Background()
	if got := launchProfile(ctx, reg, ""); got != "aa" {
		t.Errorf("no login anywhere = %q, want vault order's aa", got)
	}
	seedLogins(t, "aa", "bb")
	if got := launchProfile(ctx, reg, ""); got != "bb" {
		t.Errorf("idle cc has no login = %q, want the idlest logged-in bb", got)
	}
	seedLogins(t, "cc")
	if got := launchProfile(ctx, reg, ""); got != "cc" {
		t.Errorf("unchosen launch = %q, want the idle cc", got)
	}
	if got := resolveProfile(ctx, reg, ""); got != "aa" {
		t.Errorf("non-launch default = %q, want the first profile aa", got)
	}
	if got := launchProfile(ctx, reg, "aa"); got != "aa" {
		t.Errorf("explicit = %q, want aa", got)
	}
	vaulttest.SetRecord(t, "claude", "profile", "aa")
	if got := launchProfile(ctx, reg, ""); got != "aa" {
		t.Errorf("recorded = %q, want aa", got)
	}
	t.Setenv(providers.EnvSessionProfile, "bb")
	if got := launchProfile(ctx, reg, ""); got != "bb" {
		t.Errorf("session = %q, want bb", got)
	}
}

// TestLaunchProfileRanksTheLaunchSet ranks the databricks group: a no-preset row counts, an other-group one not.
func TestLaunchProfileRanksTheLaunchSet(t *testing.T) {
	seedOverlay(t, `{"providers":{"databricks":{"aa":`+oauthRow+`,"dd":{"protocol":"anthropic",`+
		`"base_url":"https://dd.example/serving-endpoints/anthropic","auth":{"type":"pat"}}},`+
		`"openai":{"xx":{"preset":"databricks",`+dbxHost+`}}}}`)
	reg := mustLoad(t)
	if got := providers.DatabricksProfiles(reg); !slices.Equal(got, []string{"aa", "dd"}) {
		t.Fatalf("launch set = %q, want [aa dd]", got)
	}
	seedLogins(t, "aa", "dd")
	stubLive(t, map[string]int{"aa": 2, "dd": 0, "xx": 0})
	t.Setenv(providers.EnvSessionProfile, "")
	if got := launchProfile(context.Background(), reg, ""); got != "dd" {
		t.Errorf("unchosen launch = %q, want the idle no-preset dd", got)
	}
}

// TestPlanCheck pins the leading check token: only the first arg turns check on.
func TestPlanCheck(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "bb")
	tests := []struct {
		name      string
		args      []string
		wantCheck bool
		wantProv  string
		wantRest  []string
	}{
		{"check alone", []string{"check"}, true, "bb", nil},
		{"check model profile", []string{"check", "haiku", "--profile", "cc"}, true, "cc", nil},
		{"check not first is a rest arg", []string{"sonnet", "check"}, false, "bb", []string{"check"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := plan(context.Background(), tt.args)
			if err != nil {
				t.Fatalf("plan(%q) error: %v", tt.args, err)
			}
			if p.Check != tt.wantCheck || p.Provider != tt.wantProv {
				t.Errorf("check=%v profile=%q, want %v %q", p.Check, p.Provider, tt.wantCheck, tt.wantProv)
			}
			if !slices.Equal(p.Rest, tt.wantRest) {
				t.Errorf("rest = %q, want %q", p.Rest, tt.wantRest)
			}
		})
	}
}

// TestPlanProfileErrors pins that a name outside the Databricks profiles is refused, including no value.
func TestPlanProfileErrors(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "")
	tests := map[string][]string{
		"unknown":              {"--profile", "staging"},
		"= unknown":            {"--profile=staging"},
		"no value":             {"--profile"},
		"= (empty)":            {"--profile="},
		"eats a flag":          {"--profile", "--print"},
		"after model, unknown": {"sonnet", "--profile", "stage"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			p, err := plan(context.Background(), args)
			if name == "no value" || name == "= (empty)" {
				if !errors.Is(err, errEmptyProfile) { // an empty name is refused, never defaulted
					t.Fatalf("plan(%q) error = %v; want errEmptyProfile", args, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "not a Databricks profile") {
				t.Fatalf("plan(%q) = %+v, %v; want a profile error", args, p, err)
			}
		})
	}
}

// TestRunHelpOnlyFirstOrAfterCheck pins that -h is help only as the first arg or right after check.
func TestRunHelpOnlyFirstOrAfterCheck(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for _, args := range [][]string{{"-h"}, {"--help"}, {"check", "-h"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := &fakeChild{}
			useFake(t, f)
			code, _, _ := hosttest.CaptureOutput(t, func() int { return Run(args) })
			if code != 0 {
				t.Errorf("exit = %d, want 0", code)
			}
			if len(f.calls) != 0 {
				t.Errorf("help launched the child %d time(s)", len(f.calls))
			}
		})
	}
}

// TestRunLaterHelpPassesThrough pins that -h after a model reaches claude, as the shell wrapper does.
func TestRunLaterHelpPassesThrough(t *testing.T) {
	seedOverlay(t, threeProfiles)
	tests := [][]string{{"sonnet", "--print", "-h"}, {"--profile", "bb", "-h"}}
	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := &fakeChild{}
			useFake(t, f)
			if code := Run(args); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
			if len(f.calls) != 1 || !slices.Contains(f.calls[0].argv, "-h") {
				t.Fatalf("calls = %+v, want one launch carrying -h", f.calls)
			}
		})
	}
}

// TestRunProfileErrorExit2 pins exit 2 and no child start for an unknown profile.
func TestRunProfileErrorExit2(t *testing.T) {
	seedOverlay(t, threeProfiles)
	f := &fakeChild{}
	useFake(t, f)
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Run([]string{"--profile", "staging"}) })
	if code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr, "not a Databricks profile") {
		t.Errorf("stderr = %q, want profile error", stderr)
	}
	if len(f.calls) != 0 {
		t.Errorf("bad profile launched the child")
	}
}

// TestLaunchArgvNoShellAndBetaEnv pins the list-argv launch; the beta opt-out is covered below.
func TestLaunchArgvNoShellAndBetaEnv(t *testing.T) {
	seedOverlay(t, threeProfiles)
	f := &fakeChild{}
	useFake(t, f)
	if code := Run([]string{"sonnet", "--profile", "cc", "--print", "hi"}); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if len(f.calls) != 1 {
		t.Fatalf("spawns = %d, want 1", len(f.calls))
	}
	c := f.calls[0]
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if c.bin != self {
		t.Errorf("bin = %q, want this binary %q", c.bin, self)
	}
	want := []string{"--profile", "cc", "--model", "sonnet", "--print", "hi"}
	if !slices.Equal(c.argv, want) {
		t.Errorf("argv = %q, want %q", c.argv, want)
	}
	for _, shell := range []string{"sh", "bash", "-c"} {
		if slices.Contains(c.argv, shell) || strings.HasSuffix(c.bin, shell) {
			t.Errorf("launch looks shell-wrapped via %q", shell)
		}
	}
}

// TestLaunchPropagatesExitAndStartError pins the child's exit code and exit 2 on a start failure.
func TestLaunchPropagatesExitAndStartError(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Run("child exit 7", func(t *testing.T) {
		useFake(t, &fakeChild{code: 7})
		if code := Run([]string{"sonnet"}); code != 7 {
			t.Errorf("exit = %d, want 7", code)
		}
	})
	t.Run("start failure", func(t *testing.T) {
		useFake(t, &fakeChild{err: os.ErrNotExist})
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return Run([]string{"sonnet"}) })
		if code != 2 {
			t.Errorf("exit = %d, want 2", code)
		}
		if !strings.Contains(stderr, "exec failed") {
			t.Errorf("stderr = %q, want exec failed", stderr)
		}
	})
}

// TestCheckSmokeVerdict pins that the smoke PASS needs the last line to be exactly OK.
func TestCheckSmokeVerdict(t *testing.T) {
	seedOverlay(t, threeProfiles)
	tests := []struct {
		name   string
		out    string
		wantOK bool
	}{
		{"bare OK", "OK\n", true},
		{"OK no newline", "OK", true},
		{"OK after noise", "thinking...\nOK\n", true},
		{"OK then more text", "OK\nmore\n", false},
		{"substring only", "NOT OK\n", false},
		{"empty output", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useFake(t, &fakeChild{smoke: tt.out})
			code, stdout, _ := hosttest.CaptureOutput(t, func() int { return Run([]string{"check"}) })
			if tt.wantOK {
				if code != 0 || !strings.Contains(stdout, "PASS smoke") {
					t.Errorf("exit %d, stdout %q; want PASS smoke and exit 0", code, stdout)
				}
				return
			}
			if code != 1 || !strings.Contains(stdout, "FAIL smoke") {
				t.Errorf("exit %d, stdout %q; want FAIL smoke and exit 1", code, stdout)
			}
		})
	}
}

// A removed flag exits 2 with its hint before any subverb, probe or child launch.
func TestRunRemovedFlagsExit2NoLaunch(t *testing.T) {
	for _, args := range [][]string{
		{"--env", "qa"}, {"check", "--env", "qa"}, {"check", "--provider=x"}, {"--tier", "opus"}, {"check", "--1m"},
	} {
		f := &fakeChild{smoke: "OK\n"}
		useFake(t, f)
		code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return Run(args) })
		if code != 2 || !strings.Contains(stderr, "--") || strings.Contains(stdout, "PASS") {
			t.Errorf("Run(%q) = %d, stdout %q, stderr %q; want exit 2 with a hint", args, code, stdout, stderr)
		}
		if len(f.calls) != 0 {
			t.Errorf("Run(%q) launched the child: %v", args, f.calls)
		}
	}
}

func TestCheckHelpShowsCheckPageNotTopLevel(t *testing.T) {
	code, out, errs := hosttest.CaptureOutput(t, func() int { return Run([]string{"check", "--help"}) })
	all := out + errs
	if code != 0 || !strings.Contains(all, "databricks check [MODEL]") {
		t.Fatalf("check --help: exit %d, want check's own page:\n%s", code, all)
	}
	// Negative control: the plain page is the launcher's.
	_, out, errs = hosttest.CaptureOutput(t, func() int { return Run([]string{"--help"}) })
	if strings.Contains(out+errs, "databricks check [MODEL]") {
		t.Errorf("top-level help shows check's usage:\n%s", out+errs)
	}
}

// -p NAME selects the same profile as --profile NAME through bind() (config, rescue).
func TestProfileShorthandMatchesLongFlag(t *testing.T) {
	for _, args := range [][]string{{"-p", "bb"}, {"-p=bb"}, {"--profile", "bb"}} {
		var f cfgFlags
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		bind(fs, &f, "harness", true)
		if err := fs.Parse(args); err != nil || f.profile != "bb" {
			t.Errorf("bind %v: profile=%q err=%v, want bb", args, f.profile, err)
		}
	}
}

// -p names the profile on check and on the bare launch verb; claude's print mode passes through as --print.
func TestPlanShorthandProfile(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "")
	c, err := plan(context.Background(), []string{"check", "-p", "cc"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := plan(context.Background(), []string{"-p", "aa", "--print", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != "cc" || len(c.Rest) != 0 {
		t.Errorf("check -p cc: provider %q rest %v", c.Provider, c.Rest)
	}
	if l.Provider != "aa" || len(l.Rest) != 2 || l.Rest[0] != "--print" {
		t.Errorf("launch -p aa: provider %q rest %v", l.Provider, l.Rest)
	}
}

const dbxHost = `"host":"https://adb-1.azuredatabricks.net"`

// seedOverlay isolates the vault in a temp config dir and writes doc as the providers overlay ("" = none).
func seedOverlay(t *testing.T, doc string) {
	t.Helper()
	vaulttest.Use(t)
	if doc == "" {
		return
	}
	if err := vault.Update(func(tx *vault.Tx) error { return tx.Put(vault.Overlay, "providers", doc) }); err != nil {
		t.Fatalf("seed overlay: %v", err)
	}
}

// presetOnly defines one preset profile (which injects the beta opt-out into its Env).
const presetOnly = `{"providers":{"databricks":{"aa":{"preset":"databricks",` + dbxHost + `}}}}`

func TestPlanNoBetaOnlyWhenProviderEnvHasKey(t *testing.T) {
	seedOverlay(t, presetOnly)
	p, err := plan(context.Background(), []string{"sonnet", "--profile", "aa"})
	if err != nil || !p.NoBeta {
		t.Errorf("preset provider Env carries the beta key: NoBeta should be true (err %v)", err)
	}
	if providerHasBetaOff(nil, "aa") || providerHasBetaOff(mustLoad(t), "missing") {
		t.Error("unknown profile: NoBeta should be false")
	}
}

func TestChildEnvBeta(t *testing.T) {
	t.Setenv(betaKey, "")
	os.Unsetenv(betaKey)
	if slices.Contains(childEnv(launchPlan{NoBeta: true}), betaOff) {
		t.Error("NoBeta plan must not inject the opt-out")
	}
	if !slices.Contains(childEnv(launchPlan{}), betaOff) {
		t.Error("plan without NoBeta must inject the opt-out")
	}
}

func TestLaunchBetaInjectionFollowsProvider(t *testing.T) {
	t.Setenv(betaKey, "")
	os.Unsetenv(betaKey)
	seedOverlay(t, presetOnly)
	f := &fakeChild{}
	useFake(t, f)
	if code := Run([]string{"sonnet", "--profile", "aa"}); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if slices.Contains(f.calls[0].env, betaOff) {
		t.Error("preset provider owns the opt-out: launch must not inject it")
	}
}

// TestPlanFailsClosedOnProviderLoadError pins that an unreadable registry is an error, not a skipped profile check.
func TestPlanFailsClosedOnProviderLoadError(t *testing.T) {
	seedOverlay(t, "{not json")
	t.Setenv(providers.EnvSessionProfile, "")
	if p, err := plan(context.Background(), []string{"--profile", "anything"}); err == nil || !strings.Contains(err.Error(), "load providers") {
		t.Fatalf("plan = %+v, %v; want a load providers error", p, err)
	}
}

func TestRunPreservesChildProfileAfterSeparator(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "bb")
	for _, flag := range []string{"--profile", "-p", "--profile=other", "-p=other"} {
		t.Run(flag, func(t *testing.T) {
			rest := []string{"--", flag}
			if !strings.Contains(flag, "=") {
				rest = append(rest, "other")
			}
			f := &fakeChild{}
			useFake(t, f)
			if code := Run(rest); code != 0 {
				t.Fatalf("exit = %d, want child launch", code)
			}
			want := append([]string{"--profile", "bb"}, rest...)
			if len(f.calls) != 1 || !slices.Equal(f.calls[0].argv, want) {
				t.Fatalf("calls = %+v, want argv %q", f.calls, want)
			}
		})
	}
}

func TestCheckForwardsModelFlag(t *testing.T) {
	seedOverlay(t, threeProfiles)
	f := &fakeChild{smoke: "OK\n"}
	useFake(t, f)
	code, out, stderr := hosttest.CaptureOutput(t, func() int {
		return Run([]string{"check", "--profile", "bb", "--model", "sonnet"})
	})
	if code != 0 || !strings.Contains(out, "PASS smoke") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, stderr)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %+v, want one smoke call", f.calls)
	}
	argv := f.calls[0].argv
	if !slices.Equal(argv[len(argv)-2:], []string{"--model", "sonnet"}) {
		t.Errorf("smoke argv = %q, want forwarded --model sonnet", argv)
	}
}

func TestCutFlagFindsFlagAnywhere(t *testing.T) {
	rest, ok := cutFlag([]string{"--profile", "x", "--all", "--model", "m"}, "--all")
	if !ok || !slices.Equal(rest, []string{"--profile", "x", "--model", "m"}) {
		t.Errorf("cutFlag = %v, %v", rest, ok)
	}
	if _, ok := cutFlag([]string{"opus"}, "--all"); ok {
		t.Error("reported --all when absent")
	}
}

func TestSubverbCheckAllAfterOtherArgs(t *testing.T) {
	if _, ok := subverbExit([]string{"check", "--profile", "nope", "--all"}); !ok {
		t.Error("check ... --all not routed to the sweep")
	}
}

// With no session profile, the claude record's profile is the one a Databricks lookup uses.
func TestResolveProfileUsesRecordWithoutSession(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "")
	vaulttest.SetRecord(t, "claude", "profile", "cc")
	if got := resolveProfile(context.Background(), mustLoad(t), ""); got != "cc" {
		t.Errorf("resolveProfile = %q, want the record's cc", got)
	}
}

// A run snapshot on ctx picks the profile; an empty snapshot suppresses the ambient session profile.
func TestResolveProfileFollowsTheRunSnapshot(t *testing.T) {
	seedOverlay(t, threeProfiles)
	t.Setenv(providers.EnvSessionProfile, "bb")
	reg := mustLoad(t)
	snap := proc.WithValues(context.Background(), proc.Values{providers.EnvSessionProfile: "cc"})
	if got := resolveProfile(snap, reg, ""); got != "cc" {
		t.Errorf("snapshot cc: resolveProfile = %q, want cc", got)
	}
	if got := resolveProfile(proc.WithValues(context.Background(), proc.Values{}), reg, ""); got == "bb" {
		t.Errorf("empty snapshot: resolveProfile = %q, the ambient bb leaked", got)
	}
}

func TestMain(m *testing.M) {
	oauth.RetryBackoff = time.Millisecond // a token endpoint answering 429/5xx must not cost 500ms per retry in any test
	os.Exit(hosttest.Main(m))
}

func TestCheckAllAcceptsPositionalModel(t *testing.T) {
	seedOverlay(t, "")
	t.Setenv("DATABRICKS_TEST_PROBE_TOKEN", "test-token")
	seen := make(chan string, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode probe: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seen <- body.Model
		_, _ = w.Write([]byte(anthropicStream))
	}))
	t.Cleanup(srv.Close)
	old := probeClient
	probeClient = srv.Client()
	t.Cleanup(func() { probeClient = old })
	if err := providers.SetProviderFields("test-probe", map[string]any{
		"preset": "databricks", "host": srv.URL,
		"auth": map[string]any{"type": "key", "env": "DATABRICKS_TEST_PROBE_TOKEN"},
	}); err != nil {
		t.Fatal(err)
	}
	model := "claude-opus-5-5"
	code, out, stderr := hosttest.CaptureOutput(t, func() int {
		return Run([]string{"check", model, "--all", "--profile", "test-probe", "--model", "claude-haiku-4-5"})
	})
	if code != 0 || len(seen) != 1 {
		t.Fatalf("exit = %d, probes = %d, stdout = %q, stderr = %q", code, len(seen), out, stderr)
	}
	if got, want := <-seen, "databricks-"+model; got != want {
		t.Errorf("probe model = %q, want positional model %q", got, want)
	}
}

func TestProbeReportsCutOffBody(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(status)
				if _, err := w.Write([]byte("partial")); err != nil {
					t.Errorf("write partial response: %v", err)
				}
			}))
			t.Cleanup(srv.Close)
			p := &providers.Provider{Name: "p", Protocol: providers.ProtocolAnthropic, BaseURL: srv.URL}
			want := "stream broken: stream ended without message_stop after 0 events, 7 bytes"
			if status != http.StatusOK { // a non-2xx status stands on a cut body, labelled transient when it is one
				want = "transient HTTP 502: partial"
			}
			if got := probe(context.Background(), p, "test-token", "m"); got != want {
				t.Errorf("probe = %q, want %q", got, want)
			}
		})
	}
}

// probeServer is a TLS probe endpoint that counts requests and holds each reply until barrier requests are in flight.
func probeServer(t *testing.T, barrier int32) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		for end := time.Now().Add(5 * time.Second); n.Load() < barrier && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		_, _ = w.Write([]byte(anthropicStream))
	}))
	t.Cleanup(srv.Close)
	old := probeClient
	probeClient = srv.Client()
	t.Cleanup(func() { probeClient = old })
	t.Setenv("DATABRICKS_TEST_PROBE_TOKEN", "test-token")
	for _, name := range []string{"p1", "p2", "p3"} {
		if err := providers.SetProviderFields(name, map[string]any{"preset": "databricks", "host": srv.URL,
			"auth": map[string]any{"type": "key", "env": "DATABRICKS_TEST_PROBE_TOKEN"}}); err != nil {
			t.Fatal(err)
		}
	}
	return &n
}

// Profiles probe concurrently, and rows keep the requested order.
func TestCheckProfilesConcurrentInOrder(t *testing.T) {
	seedOverlay(t, "")
	n := probeServer(t, 3) // serial probing never gets a third request in flight, so rows fail after the 5s hold
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"p3", "p1", "p2"}
	start := time.Now()
	rows := checkProfiles(reg, names, "claude-haiku-5-5")
	if took := time.Since(start); took >= 4*time.Second || n.Load() != 3 {
		t.Fatalf("3 profiles took %s with %d probes; serial probing waits out the 5s barrier", took, n.Load())
	}
	for i, r := range rows {
		if r.cell != "ok" {
			t.Errorf("row %d (%s) = %+v", i, names[i], r)
		}
	}
}

// Only the serving wire is probed and the header names only it.
func TestCheckAllDefaultsToServing(t *testing.T) {
	seedOverlay(t, "")
	n := probeServer(t, 0)
	code, out, _ := hosttest.CaptureOutput(t, func() int { return Run([]string{"check", "--all", "--profile", "p1"}) })
	if code != 0 || n.Load() != 1 || !strings.Contains(out, "SERVING") {
		t.Fatalf("exit = %d, probes = %d, stdout = %q", code, n.Load(), out)
	}
}

// A check's token request reports a 429 after one attempt; it never waits out the dispatch retries.
func TestCheckProfileTokenNoRetry(t *testing.T) {
	seedOverlay(t, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	oldBackoff := oauth.RetryBackoff
	oauth.RetryBackoff = time.Millisecond
	t.Cleanup(func() { oauth.RetryBackoff = oldBackoff })
	t.Setenv("DATABRICKS_NORETRY_M2M", "client-secret")
	row := &providers.Provider{Name: "noretry", Provider: providers.GroupDatabricks, Protocol: providers.ProtocolAnthropic,
		BaseURL: srv.URL + "/serving-endpoints/anthropic", Auth: providers.Auth{Type: providers.AuthM2M, ClientID: "c"}}
	r := checkProfile(row, "noretry", "m")
	if r.cell != "no token" || calls.Load() != 1 {
		t.Fatalf("cell = %q, token calls = %d, want no token after 1 call", r.cell, calls.Load())
	}
	if _, err := oauth.MintM2M(context.Background(), srv.URL, "c", "client-secret"); err == nil || calls.Load() != 4 {
		t.Fatalf("a dispatch mint must keep its retries: calls = %d", calls.Load())
	}
}

const anthropicStream = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func TestProbeStreamsAndNamesBrokenStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			t.Errorf("stream = %v, want true", body["stream"])
		}
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_delta\"}\n\n"))
	}))
	t.Cleanup(srv.Close)
	p := &providers.Provider{Name: "p", Protocol: providers.ProtocolAnthropic, BaseURL: srv.URL}
	if got := probe(context.Background(), p, "test-token", "m"); !strings.Contains(got, "stream broken") || !strings.Contains(got, "1 events") {
		t.Errorf("probe = %q, want a stream broken verdict with the event count", got)
	}
}

// `databricks check` refuses a gateway base without sending a request.
func TestProbeRefusesGatewayBase(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	p := &providers.Provider{Name: "p", Protocol: providers.ProtocolAnthropic, BaseURL: srv.URL + "/ai-gateway/anthropic"}
	if got := probe(context.Background(), p, "test-token", "m"); !strings.Contains(got, "Unity AI Gateway") || hits.Load() != 0 {
		t.Errorf("probe = %q with %d requests, want a gateway refusal and none sent", got, hits.Load())
	}
}
