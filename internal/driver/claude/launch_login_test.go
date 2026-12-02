package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// Seams the fake sign-in drives: the login and the credential check (the u2m sign-in's two calls).
var (
	testLoginRow  func(context.Context, string, io.Writer) error
	testCredCheck = providers.Credential
)

// check is captured at construction so an abandoned Check never reads testCredCheck while a cleanup restores it.
type fakeSignin struct {
	p     *providers.Provider
	check func(context.Context, *providers.Provider) (string, error)
}

func (f fakeSignin) Check(ctx context.Context) (providers.AuthVerdict, string) {
	_, err := f.check(ctx, f.p)
	return providers.Verdict(err), ""
}

func (fakeSignin) Status() providers.AuthState { return providers.AuthState{} }

func (f fakeSignin) Login(ctx context.Context, _ io.Reader, out io.Writer) error {
	return testLoginRow(ctx, f.p.Name, out)
}

type loginHarness struct {
	calls  *atomic.Int32 // loginRow invocations
	mints  *atomic.Int32 // token endpoint hits
	out    *bytes.Buffer
	server string
}

// loginSetup fakes the TTY, prompt input, token endpoint and loginRow seam.
func loginSetup(t *testing.T, tty bool, input string, loginErr error) loginHarness {
	t.Helper()
	vaulttest.UseKeyring(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	h := loginHarness{calls: &atomic.Int32{}, mints: &atomic.Int32{}, out: &bytes.Buffer{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mints.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "acc", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	h.server = srv.URL
	oldRow, oldTTY, oldIn, oldOut, oldFor, oldCheck := testLoginRow, canPrompt, loginIn, loginOut, signinFor, testCredCheck
	t.Cleanup(func() {
		testLoginRow, canPrompt, loginIn, loginOut, signinFor, testCredCheck = oldRow, oldTTY, oldIn, oldOut, oldFor, oldCheck
	})
	signinFor = func(p *providers.Provider) agent.Signin { return fakeSignin{p, testCredCheck} }
	canPrompt = func() bool { return tty }
	loginIn, loginOut = strings.NewReader(input), h.out
	testLoginRow = func(_ context.Context, name string, _ io.Writer) error {
		h.calls.Add(1)
		if loginErr != nil {
			return loginErr
		}
		// A real login (providers.sealLogin) clears the dead-login mark the failed pre-login check left behind.
		_ = os.Remove(filepath.Join(paths.StateDir(), "cache", "login-state", name+".json"))
		return vault.Store(providers.AuthSecretName(&providers.Provider{Name: name, Provider: "databricks", Auth: providers.Auth{Type: providers.AuthOAuth}}), `{"refresh":"rt"}`) // oauth = one JSON value
	}
	return h
}

// rowSeq makes each row name unique per run, so -count>1 never reuses a token the providers package cached.
var rowSeq atomic.Int32

func u2mRow(name, url string) *providers.Provider {
	name = fmt.Sprintf("%s-%d", name, rowSeq.Add(1))
	return &providers.Provider{Name: name, Provider: "databricks", Protocol: providers.ProtocolAnthropic, BaseURL: url + "/serving-endpoints/anthropic",
		Auth: providers.Auth{Type: providers.AuthOAuth, TTL: 1800}}
}

// loginWant is one consent flow's outcome; zero warns/mints are checked, -1 skips the check.
type loginWant struct {
	calls, mints, warns int
	warnHas, prompt     string
}

func (w loginWant) check(t *testing.T, h loginHarness, plan agent.Plan) {
	t.Helper()
	got := [3]int{int(h.calls.Load()), int(h.mints.Load()), len(plan.Warnings)}
	for i, want := range [3]int{w.calls, w.mints, w.warns} {
		if want >= 0 && got[i] != want {
			t.Fatalf("login/mints/warnings = %v (%v), want %+v", got, plan.Warnings, w)
		}
	}
	if w.warnHas != "" && !strings.Contains(plan.Warnings[0], w.warnHas) {
		t.Errorf("warning = %q, want it to contain %q", plan.Warnings[0], w.warnHas)
	}
	if !strings.Contains(h.out.String(), w.prompt) {
		t.Errorf("prompt = %q, want it to contain %q", h.out.String(), w.prompt)
	}
}

// One consent flow per row: the typed answer decides whether loginRow runs, what warns and what the prompt printed.
func TestOfferLogin(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		loginErr error
		brokenIn bool // the input is a partial "y" then a broken tty
		rows     []string
		dup      bool // the first row listed twice, after a nil entry
		want     loginWant
	}{
		{"success retries", "\n", nil, false, []string{"lp-ok"}, false, loginWant{1, 1, 0, "", "Log in now? [Y/n]"}},
		{"failure warns", "y\n", errors.New("browser closed"), false, []string{"lp-fail"}, false, loginWant{1, -1, 1, "browser closed", ""}},
		{"declining warns", "n\n", nil, false, []string{"lp-no"}, false, loginWant{0, -1, 1, "login skipped", "Log in now?"}},
		{"read error with partial yes skips login", "", nil, true, []string{"lp-read-error"}, false, loginWant{0, -1, 1, "login skipped", "Log in now? [Y/n]"}},
		{"nil and duplicates log in once", "y\n", errors.New("x"), false, []string{"lp-dup"}, true, loginWant{1, -1, -1, "", ""}},
		{"one reader across providers", "\nn\n", nil, false, []string{"lp-a", "lp-b"}, false, loginWant{1, -1, 1, "lp-b", ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := loginSetup(t, true, c.input, c.loginErr)
			if c.brokenIn {
				loginIn = io.MultiReader(strings.NewReader("y"), iotest.ErrReader(errors.New("broken tty")))
			}
			var ps []*providers.Provider
			for _, r := range c.rows {
				ps = append(ps, u2mRow(r, h.server))
			}
			if c.dup {
				ps = []*providers.Provider{nil, ps[0], ps[0]}
			}
			var plan agent.Plan
			offerLogin(context.Background(), agent.LaunchOptions{}, nil, ps, &plan)
			c.want.check(t, h, plan)
		})
	}
}

func TestOfferLoginSkippedWhenNotInteractive(t *testing.T) {
	cases := map[string]struct {
		tty  bool
		o    agent.LaunchOptions
		args []string
	}{
		"non-tty":   {false, agent.LaunchOptions{}, nil},
		"print-env": {true, agent.LaunchOptions{PrintEnv: true}, nil},
		"headless":  {true, agent.LaunchOptions{}, []string{"-p", "hi"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := loginSetup(t, c.tty, "y\n", nil)
			var plan agent.Plan
			offerLogin(context.Background(), c.o, c.args, []*providers.Provider{u2mRow("lp-skip", h.server)}, &plan)
			if h.calls.Load() != 0 || h.out.Len() != 0 || len(plan.Warnings) != 0 {
				t.Fatalf("login=%d out=%q warnings=%v", h.calls.Load(), h.out.String(), plan.Warnings)
			}
		})
	}
}

// A hung token check gives up after credCheckTimeout: warn, never prompt, never log in, launch anyway.
func TestOfferLoginSlowTokenCheckLaunchesWithoutPrompt(t *testing.T) {
	h := loginSetup(t, true, "y\n", nil)
	release := make(chan struct{})
	oldCheck, oldTimeout := testCredCheck, credCheckTimeout
	t.Cleanup(func() { close(release); testCredCheck, credCheckTimeout = oldCheck, oldTimeout })
	testCredCheck = func(context.Context, *providers.Provider) (string, error) {
		<-release
		return "", providers.ErrNeedsLogin
	}
	credCheckTimeout = 50 * time.Millisecond
	var plan agent.Plan
	start := time.Now()
	offerLogin(context.Background(), agent.LaunchOptions{}, nil, []*providers.Provider{u2mRow("slow", h.server)}, &plan)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("offerLogin took %s, want it bounded by credCheckTimeout", d)
	}
	if h.calls.Load() != 0 || strings.Contains(h.out.String(), "Log in now?") {
		t.Fatalf("prompted or logged in on a timed-out check (logins=%d, out=%q)", h.calls.Load(), h.out.String())
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "launching anyway") {
		t.Fatalf("warnings = %q, want one 'launching anyway' warning", plan.Warnings)
	}
}

// The check after a successful login is bounded too: a hung re-check warns instead of stalling the launch.
func TestOfferLoginHungPostLoginCheckWarns(t *testing.T) {
	h := loginSetup(t, true, "y\n", nil)
	release := make(chan struct{})
	var calls atomic.Int32
	oldCheck, oldTimeout := testCredCheck, credCheckTimeout
	t.Cleanup(func() { close(release); testCredCheck, credCheckTimeout = oldCheck, oldTimeout })
	testCredCheck = func(context.Context, *providers.Provider) (string, error) {
		if calls.Add(1) == 1 {
			return "", providers.ErrNeedsLogin
		}
		<-release
		return "tok", nil
	}
	credCheckTimeout = 50 * time.Millisecond
	var plan agent.Plan
	start := time.Now()
	offerLogin(context.Background(), agent.LaunchOptions{}, nil, []*providers.Provider{u2mRow("post", h.server)}, &plan)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("offerLogin took %s, want the post-login check bounded by credCheckTimeout", d)
	}
	if h.calls.Load() != 1 || len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "timed out") {
		t.Fatalf("logins=%d warnings=%q, want one login and one timeout warning", h.calls.Load(), plan.Warnings)
	}
}

// verdictSignin drives offerLogin with a fixed verdict for any kind (not only u2m).
type verdictSignin struct {
	v      providers.AuthVerdict
	logins *atomic.Int32
}

func (s verdictSignin) Check(context.Context) (providers.AuthVerdict, string) { return s.v, "" }
func (s verdictSignin) Status() providers.AuthState                           { return providers.AuthState{} }

func (s verdictSignin) Login(context.Context, io.Reader, io.Writer) error {
	s.logins.Add(1)
	return nil
}

func TestOfferLoginUsesSigninForAllKinds(t *testing.T) {
	kinds := map[string]providers.Auth{
		"subscription": {Type: providers.AuthCLI},
		"pat":          {Type: providers.AuthPAT},
		"u2m":          {Type: providers.AuthOAuth},
	}
	for kind, auth := range kinds {
		for v, wantLogin := range map[providers.AuthVerdict]bool{
			providers.VerdictNeedsLogin: true, providers.VerdictRejected: true,
			providers.VerdictTransient: false, providers.VerdictOK: false,
		} {
			t.Run(kind+"/"+string(v), func(t *testing.T) {
				h := loginSetup(t, true, "y\n", nil)
				var n atomic.Int32
				signinFor = func(*providers.Provider) agent.Signin { return verdictSignin{v: v, logins: &n} }
				var plan agent.Plan
				offerLogin(context.Background(), agent.LaunchOptions{}, nil, []*providers.Provider{{Name: "r-" + kind, Auth: auth}}, &plan)
				if kind == "subscription" { // Claude Code shows its own login screen
					wantLogin = false
				}
				if (n.Load() == 1) != wantLogin || n.Load() > 1 {
					t.Fatalf("logins=%d want login=%v (out %q)", n.Load(), wantLogin, h.out.String())
				}
			})
		}
	}
}

// A passthrough row with no Auth.Login (the default subscription) is never checked: Claude Code has its own login.
func TestOfferLoginSubscriptionRunsNoCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		auth      providers.Auth
		wantCheck bool
	}{
		"subscription": {providers.Auth{Type: providers.AuthCLI}, false},
		"codex":        {providers.Auth{Type: providers.AuthCLI, Login: "codex"}, true},
		"pat":          {providers.Auth{Type: providers.AuthPAT}, true},
	} {
		t.Run(name, func(t *testing.T) {
			loginSetup(t, true, "y\n", nil)
			var checks atomic.Int32
			signinFor = func(*providers.Provider) agent.Signin { return countSignin{&checks} }
			offerLogin(context.Background(), agent.LaunchOptions{}, nil, []*providers.Provider{{Name: "r-" + name, Auth: tc.auth}}, &agent.Plan{})
			if (checks.Load() > 0) != tc.wantCheck {
				t.Fatalf("checks=%d, want check=%v", checks.Load(), tc.wantCheck)
			}
		})
	}
}

type countSignin struct{ n *atomic.Int32 }

func (c countSignin) Check(context.Context) (providers.AuthVerdict, string) {
	c.n.Add(1)
	return providers.VerdictOK, ""
}
func (countSignin) Status() providers.AuthState { return providers.AuthState{} }

func (countSignin) Login(context.Context, io.Reader, io.Writer) error { return nil }

func TestOfferLoginSkippedHintNamesConfigureProviderAll(t *testing.T) {
	loginSetup(t, true, "n\n", nil)
	signinFor = func(*providers.Provider) agent.Signin {
		return verdictSignin{v: providers.VerdictNeedsLogin, logins: &atomic.Int32{}}
	}
	var plan agent.Plan
	offerLogin(context.Background(), agent.LaunchOptions{}, nil, []*providers.Provider{{Name: "qa-row", Auth: providers.Auth{Type: providers.AuthPAT}}}, &plan)
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "configure provider --all qa-row") {
		t.Fatalf("warnings = %v", plan.Warnings)
	}
}

// barrierSignin's first Check blocks until every sibling's first Check has started (or 3s pass)
type barrierSignin struct {
	name    string
	arrived *atomic.Int32
	want    int32
	met     *atomic.Int32
	first   *atomic.Bool
	order   *[]string
	mu      *sync.Mutex
}

func (b barrierSignin) Check(context.Context) (providers.AuthVerdict, string) {
	if !b.first.CompareAndSwap(false, true) {
		return providers.VerdictOK, ""
	}
	b.arrived.Add(1)
	deadline := time.Now().Add(3 * time.Second)
	for b.arrived.Load() < b.want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if b.arrived.Load() >= b.want {
		b.met.Add(1)
	}
	return providers.VerdictNeedsLogin, ""
}

func (b barrierSignin) Status() providers.AuthState { return providers.AuthState{} }

func (b barrierSignin) Login(context.Context, io.Reader, io.Writer) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	*b.order = append(*b.order, b.name)
	return nil
}

func TestOfferLoginChecksConcurrentlyPromptsInOrder(t *testing.T) {
	h := loginSetup(t, true, "y\ny\ny\n", nil)
	names := []string{"c-a", "c-b", "c-c"}
	var arrived atomic.Int32
	var met atomic.Int32
	var mu sync.Mutex
	var order []string
	stubs := map[string]barrierSignin{}
	for _, n := range names {
		stubs[n] = barrierSignin{n, &arrived, int32(len(names)), &met, &atomic.Bool{}, &order, &mu}
	}
	signinFor = func(p *providers.Provider) agent.Signin { return stubs[p.Name] }
	var ps []*providers.Provider
	for _, n := range names {
		ps = append(ps, &providers.Provider{Name: n, Auth: providers.Auth{Type: providers.AuthPAT}})
	}
	ps = append(ps, ps[0], nil) // duplicate and nil are skipped
	var plan agent.Plan
	offerLogin(context.Background(), agent.LaunchOptions{}, nil, ps, &plan)
	if met.Load() != int32(len(names)) {
		t.Fatalf("checks did not run concurrently: only %d of %d saw their siblings running", met.Load(), len(names))
	}
	if strings.Join(order, ",") != "c-a,c-b,c-c" {
		t.Errorf("logins ran in order %v, want original order", order)
	}
	if got := strings.Count(h.out.String(), "Log in now?"); got != 3 {
		t.Errorf("prompts = %d, want 3 (dedupe): %q", got, h.out.String())
	}
	if a, b := strings.Index(h.out.String(), "c-a:"), strings.Index(h.out.String(), "c-b:"); a > b {
		t.Errorf("prompts out of order: %q", h.out.String())
	}
}
