package ask

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// confine sets this process's confinement to provider[:profile] as ApplyRouteOverlay exports it; "" is none.
func confine(t *testing.T, v string) {
	provider, profile, _ := strings.Cut(v, ":")
	t.Setenv(route.OverlayVar, agentconfig.Overlay{Provider: provider, Profile: profile}.Doc())
}

// ConfineLead fills an untyped lead from a non-Databricks confinement; a typed profile:model passes through untouched.
func TestConfineLeadFillsNonDatabricksLead(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{`+acmeProvider+`}`)
	cases := []struct {
		coworker, agent, provider string
		wantProfile, wantProvider string
	}{
		{"openai:acme", "codex", "", "acme", ""},
		{"openai:acme", "codex", "openai", "acme", ""}, // a typed --provider means the pinned profile
		{"openai", "codex", "", "", "openai"},
		{"anthropic", "claude", "", "ultra", ""}, // claude reads a profile: its own CLI-login row
	}
	for _, c := range cases {
		confine(t, c.coworker)
		profile, provider := router.ConfineLeadContext(t.Context(), c.agent, "", c.provider)
		if profile != c.wantProfile || provider != c.wantProvider {
			t.Errorf("%s %s --provider %q: ConfineLead = (%q, %q), want (%q, %q)",
				c.coworker, c.agent, c.provider, profile, provider, c.wantProfile, c.wantProvider)
		}
	}
}

// confineLine is a batch line's only fence: an off-route profile or an agent with no account is refused.
func TestConfineLineRefusesOffRouteBatchLine(t *testing.T) {
	vaulttest.Use(t)
	confine(t, "databricks:dev")
	if _, err := confineLine(t.Context(), "claude", agent.RunOptions{Provider: "qa"}); err == nil ||
		!strings.Contains(err.Error(), "--profile qa: outside overlay databricks·dev") {
		t.Errorf("off-workspace line: err = %v, want --profile qa: outside overlay databricks·dev", err)
	}
	confine(t, "openai")
	if _, err := confineLine(t.Context(), "copilot", agent.RunOptions{}); err == nil || !strings.Contains(err.Error(), "copilot has no openai account") {
		t.Errorf("copilot line under openai: err = %v, want copilot has no openai account", err)
	}
	got, err := confineLine(t.Context(), "codex", agent.RunOptions{Prompt: "p"})
	reg, lerr := providers.Load()
	if err != nil || lerr != nil || got.Provider != "" || !slices.Contains(router.OwnProfiles(reg, "codex", "openai"), got.Lead) {
		t.Errorf("clean codex line under openai = lead %q provider %q, %v (%v); want codex's openai row as lead",
			got.Lead, got.Provider, err, lerr)
	}
}

// The fences read the run's values, not the process env: a snapshot's confinement binds and an empty one frees.
func TestConfinementFencesReadTheRunSnapshot(t *testing.T) {
	vaulttest.Use(t)
	bound := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: agentconfig.Overlay{Provider: "openai"}.Doc()})
	free := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: ""})
	t.Setenv(route.OverlayVar, "")
	if err := checkNative(bound, true); err == nil || !strings.Contains(err.Error(), "--native: outside overlay openai") {
		t.Errorf("--native under a snapshot confinement: err = %v, want refusal though the env is free", err)
	}
	if _, err := confineLine(bound, "copilot", agent.RunOptions{}); err == nil || !strings.Contains(err.Error(), "copilot has no openai account") {
		t.Errorf("copilot line under a snapshot confinement: err = %v, want no openai account", err)
	}
	if got := liveRequest(proc.WithValues(t.Context(), proc.Values{route.OverlayVar: agentconfig.Overlay{Provider: "databricks", Profile: "qa"}.Doc()}),
		&askRun{f: &askFlags{}}, "claude").Provider; got != "qa" {
		t.Errorf("live holder under a snapshot workspace: Provider = %q, want qa", got)
	}
	confine(t, "openai")
	if err := checkNative(free, true); err != nil {
		t.Errorf("--native under an empty snapshot: err = %v, want none though the env is confined", err)
	}
	if _, err := confineLine(free, "copilot", agent.RunOptions{}); err != nil {
		t.Errorf("copilot line under an empty snapshot: err = %v, want none though the env is confined", err)
	}
}

// saveCarrierRecords saves the parents TestCarrierLevelIsNotCountedInDepth judges, on live pids.
func saveCarrierRecords(t *testing.T) {
	up, self := os.Getppid(), os.Getpid() // the parent is an ancestor; this process is alive but not its own ancestor
	gp := proc.Parent(up)
	upStart, err := proc.StartTime(up)
	if err != nil {
		t.Fatal(err)
	}
	selfStart, err := proc.StartTime(self)
	if err != nil {
		t.Fatal(err)
	}
	gpStart, err := proc.StartTime(gp)
	if err != nil {
		t.Fatal(err)
	}
	prod := route.Route{Provider: "databricks", Profile: "prod"}
	carry := agent.RunOptions{Carry: true}
	for _, r := range []agent.Record{
		{ID: "20261122T000000.010-gemini", Agent: "gemini", Request: carry, Status: "running", PID: gp, PIDStart: gpStart},
		{ID: "20261122T000000.011-codex", Agent: "codex", Status: "running", PID: up, PIDStart: upStart}, // sits between the carrier above and this test
		{ID: "20261122T000000.012-gemini", Agent: "gemini", Request: carry, Status: "running", PID: gp, PIDStart: gpStart},
		{ID: "20261122T000000.001-gemini", Agent: "gemini", Request: carry, Status: "running", PID: up, PIDStart: upStart, Route: prod},
		{ID: "20261122T000000.002-codex", Agent: "codex", Status: "running", PID: up, PIDStart: upStart},
		{ID: "20261122T000000.003-gemini", Agent: "gemini", Request: carry, Status: "ok", PID: up, PIDStart: upStart},
		{ID: "20261122T000000.004-gemini", Agent: "gemini", Request: carry, Status: "running", PID: self, PIDStart: selfStart},
		{ID: "20261122T000000.005-gemini", Agent: "gemini", Request: carry, Status: "running", PID: up, PIDStart: "Mon Jan  1 00:00:00 2001"},
		{ID: "20261122T000000.006-gemini", Agent: "gemini", Request: carry, Status: "running", PID: up, PIDStart: upStart, Depth: 1, Parent: "20261122T000000.001-gemini"},
		{ID: "20261122T000000.008-pi", Agent: "pi", Status: "running", PID: up, PIDStart: upStart, Route: prod},
	} {
		if err := r.Save(); err != nil {
			t.Fatal(err)
		}
	}
}

// A run's confinement, egress host and carried overlay live on its ctx: the process env is never written.
func TestExportsLiveOnTheRunNotTheProcess(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv(route.OverlayVar, "")
	t.Setenv(providers.EnvSessionProfile, "qa")
	t.Setenv(egress.EnvHost, "")
	ctx, err := ApplyRouteOverlay(t.Context(), route.Route{Provider: "openai"}, "", "", "", route.FallbackNone)
	if err == nil {
		ctx, err = overlayEgress(ctx, "syn-host")
	}
	if err == nil {
		ctx, err = carryOverlay(ctx, agentconfig.Overlay{Provider: "openai", Remote: "syn-host"})
	}
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := router.ConfinedContext(ctx); p != "openai" || egress.HostContext(ctx) != "syn-host" {
		t.Errorf("run values hold confinement %q and egress %q, want openai and syn-host", p, egress.HostContext(ctx))
	}
	for name, want := range map[string]string{route.OverlayVar: "", providers.EnvSessionProfile: "qa", egress.EnvHost: ""} {
		if got := os.Getenv(name); got != want {
			t.Errorf("process env %s = %q, want %q: a run's exports belong on its ctx", name, got, want)
		}
	}
}

// noCredential is an armFindings stub failing the credential check of each workspace in unusable.
func noCredential(unusable []string) func(*providers.Provider, string, string, time.Time) []agent.Finding {
	return func(p *providers.Provider, _, _ string, _ time.Time) []agent.Finding {
		if slices.Contains(unusable, p.Name) {
			return []agent.Finding{{Check: "credential", Profile: p.Name, Detail: "no stored credential for " + p.Name}}
		}
		return nil
	}
}

// TestArmFlagRefusals: each flag that would take a dispatch off overlay databricks:<p> exits 2 naming the flag.
func TestArmFlagRefusals(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"key","env":"DEV_WS_TOKEN"}},`+
		`"gw":{"preset":"databricks","host":"https://gw.cloud.databricks.com","auth":{"type":"pat"}}}}}`)
	t.Setenv("DEV_WS_TOKEN", "SENTINEL-dev") // dev passes the workspace preflight, so each row reaches its flag fence
	if err := served.Save(served.Served{Profile: "dev", FetchedAt: time.Now(), Models: []served.ServedModel{
		{ID: "databricks-claude-sonnet-5-5", Ready: "READY"}}}); err != nil { // claude's model fence reads the listing
		t.Fatal(err)
	}
	cases := []struct {
		inherited, want string
		args            []string
	}{
		{"", "overlay profile: no such profile", []string{"--overlay", `{"provider":"databricks","profile":"nope"}`}},
		{"", "overlay profile: not a Databricks profile", []string{"--overlay", `{"provider":"databricks","profile":"chatgpt"}`}},
		{"", "profile: required with provider", []string{"--overlay", `{"provider":"databricks"}`}},
		{"", "--profile chatgpt conflicts with overlay provider databricks", []string{"--overlay", `{"provider":"databricks","profile":"dev"}`, "--profile", "chatgpt"}},
		{"", "--provider openai conflicts with overlay provider databricks", []string{"--overlay", `{"provider":"databricks","profile":"dev"}`, "--provider", "openai"}},
		{"", "--direct: refused", []string{"--overlay", `{"provider":"databricks","profile":"dev"}`, "--direct"}},
		{"", "--model: not served to claude", // external agents' models are the chain's preflight
			[]string{"--overlay", `{"provider":"databricks","profile":"dev"}`, "--agent", "claude", "--model", "gpt-nonexistent-9"}},
		{"databricks:dev", "cannot leave databricks·dev", []string{"--overlay", `{"provider":"openai","profile":"chatgpt"}`}},
		{"openai:chatgpt", "cannot leave openai", []string{"--overlay", `{"provider":"databricks","profile":"dev"}`}},
		{"openai:chatgpt", "--profile dev: outside overlay openai", []string{"--profile", "dev"}},
		{"anthropic:ultra", "codex may not use the Anthropic account", nil},
		{"", "overlay profile: not a profile of openai", []string{"--overlay", `{"provider":"openai","profile":"dev"}`}},
		{"", "provider: unknown (anthropic|databricks|github|google|magnitude|openai)", []string{"--overlay", `{"provider":"first-party"}`}},
		{"databricks:dev", "--profile chatgpt: outside", []string{"--profile", "chatgpt"}},
	}
	for _, tc := range cases {
		confine(t, tc.inherited) // ApplyRouteOverlay exports into this process: restore after each case
		t.Setenv(providers.EnvSessionProfile, "")
		args := append([]string{"--agent", "codex", "--fallback", "none"}, append(tc.args, "go")...)
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd(args) })
		if code != 2 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v (inherited %q): exit %d stderr %q, want 2 with %q", tc.args, tc.inherited, code, stderr, tc.want)
		}
		if line := strings.TrimPrefix(strings.TrimSpace(stderr), "claude-code: ask: "); len(line) > 80 &&
			!strings.Contains(line, "use --overlay '") { // the overlay object it names is the one long part
			t.Errorf("%v: message is %d columns, want at most 80: %q", tc.args, len(line), line)
		}
	}
}

// armPlanted are parent-env credentials no Databricks hop's child may hold (GH_TOKEN is kept for git and gh: I10).
var armPlanted = map[string]string{"ANTHROPIC_API_KEY": "SENTINEL-anthropic", "OPENAI_API_KEY": "SENTINEL-openai",
	"QA_WS_TOKEN": "SENTINEL-qa-ws", "DEV_WS_TOKEN": "SENTINEL-dev-ws", "COPILOT_GITHUB_TOKEN": "SENTINEL-gh"}

// armLogins are own-login credentials planted in the parent: a Databricks hop holds none, a first-party hop its own.
var armLogins = map[string]string{"OPENCODE_API_KEY": "opencode", "COPILOT_SDK_AUTH_TOKEN": "copilot",
	"GITHUB_TOKEN": "copilot", "CLAUDE_CODE_OAUTH_TOKEN": "claude"}

// armDevHop is what each agent's databricks:dev child must hold: its key variable and where its /p/dev route shows.
var armDevHop = map[string]struct{ bin, key, route string }{
	"claude":   {"claude", "HARNESS_PROXY_API_KEY", "ANTHROPIC_BASE_URL=http://127.0.0.1:9999/p/dev"},
	"codex":    {"codex", "HARNESS_CODEX_API_KEY", `base_url = "http://127.0.0.1:9999/p/dev/responses"`},
	"gemini":   {"agy", "AGY_LLM_GATEWAY_API_KEY", "AGY_LLM_GATEWAY_URL=http://127.0.0.1:9999/p/dev/gemini"},
	"opencode": {"opencode", "HARNESS_OPENCODE_API_KEY", `"baseURL":"http://127.0.0.1:9999/p/dev`},
	"copilot":  {"copilot", "COPILOT_PROVIDER_BEARER_TOKEN", "COPILOT_PROVIDER_BASE_URL=http://127.0.0.1:9999/p/dev"},
}

// armChildEnvFixture: dev/qa rows, planted env, a stubbed mint, fakes that dump argv+env to <dir>/<seq>-<bin> and 402.
func armChildEnvFixture(t *testing.T) string { return armFixture(t, false) }

// armVendorBody is a fake vendor that dumps argv+env to the dir dumpAt names and answers 402.
func armVendorBody(dumpAt, bin string) string {
	return `case "$1 $2" in login*) echo "Logged in using ChatGPT"; exit 0;; ` +
		`--version*|*--help*|debug*) echo 1.0.0; exit 0;; esac` + "\n" + `dump=` + dumpAt + "\n" +
		`n=0; for f in "$dump"/*; do [ ! -f "$f" ] || n=$((n+1)); done` + "\n" + `{ echo "ARGV $*"; env; } > "$dump/$n-` + bin + `"` + "\n" +
		`echo '402 Payment Required: monthly quota exceeded' >&2; exit 1`
}

var cliSharedBin struct {
	once sync.Once
	dir  string
	err  error
}

var armSharedBin struct {
	once sync.Once
	dir  string
	err  error
}

// armDumpBody is armVendorBody reading its dump dir from the config dir, so one script serves every test.
func armDumpBody(bin string) string {
	return "IFS= read -r dump < \"$CLAUDE_CONFIG_DIR/arm-dump-path\" || exit 1\n" + armVendorBody(`"$dump"`, bin)
}

// linkedFakes caches one read-only script per distinct fake body for the test binary; linkFake hard-links it.
var linkedFakes struct {
	mu    sync.Mutex
	dir   string
	files map[string]string
}

// linkFake hard-links a cached read-only fake script: a fresh script's first macOS exec costs 40-400 ms, a link none.
func linkFake(t *testing.T, name, body string) string {
	t.Helper()
	file, ok := paths.AgentName(name)
	if !ok {
		t.Fatalf("unknown vendor %q", name)
	}
	if err := os.Remove(filepath.Join(paths.BinDir(), file)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	p := pathstest.FakeVendor(t, name, body) // its guards against the real ~/.claude, then the link replaces it
	src, err := linkedFake("#!/bin/sh\n" + body + "\n")
	if err == nil {
		err = os.Remove(p)
	}
	if err == nil {
		err = os.Link(src, p)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func linkedFake(content string) (string, error) {
	linkedFakes.mu.Lock()
	defer linkedFakes.mu.Unlock()
	if p, ok := linkedFakes.files[content]; ok {
		return p, nil
	}
	if linkedFakes.dir == "" {
		dir, err := os.MkdirTemp("", "linked-fakes")
		if err != nil {
			return "", err
		}
		linkedFakes.dir, linkedFakes.files = dir, map[string]string{}
	}
	f, err := os.CreateTemp(linkedFakes.dir, "fake-")
	if err != nil {
		return "", err
	}
	p := f.Name()
	if err := errors.Join(f.Close(), os.WriteFile(p, []byte(content), 0o555), os.Chmod(p, 0o555)); err != nil {
		return "", err
	}
	linkedFakes.files[content] = p
	return p, nil
}

// armSharedFakes writes each fake once per test binary, since a fresh script's first exec costs 60-400 ms on macOS.
func armSharedFakes(t *testing.T) string {
	t.Helper()
	armSharedBin.once.Do(func() {
		armSharedBin.dir, armSharedBin.err = os.MkdirTemp("", "arm-fakes")
		if armSharedBin.err != nil {
			return
		}
		for _, h := range armDevHop {
			body := "#!/bin/sh\n" + armDumpBody(h.bin) + "\n"
			file, _ := paths.AgentName(h.bin)
			if armSharedBin.err = os.WriteFile(filepath.Join(armSharedBin.dir, file), []byte(body), 0o755); armSharedBin.err != nil {
				return
			}
		}
		bin := filepath.Join(armSharedBin.dir, "gh-bin")
		if armSharedBin.err = os.Mkdir(bin, 0o755); armSharedBin.err != nil {
			return
		}
		armSharedBin.err = os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho gho-own-login\n"), 0o755)
	})
	if armSharedBin.err != nil {
		t.Fatal(armSharedBin.err)
	}
	return armSharedBin.dir
}

// armFixture shares one fakes dir only when callers do not replace a vendor; else it links them into the bin dir.
func armFixture(t *testing.T, shared bool) string {
	t.Helper()
	skipWithoutSh(t)
	cliEnv(t)
	dump := t.TempDir()
	if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "arm-dump-path"), []byte(dump+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if shared {
		t.Setenv(paths.AgentBinDirEnv, armSharedFakes(t))
	} else {
		for _, h := range armDevHop {
			linkFake(t, h.bin, armDumpBody(h.bin))
		}
	}
	row := func(name string) string {
		return `"` + name + `":{"preset":"databricks","host":"https://` + name + `.cloud.databricks.com",` +
			`"auth":{"type":"key","env":"` + strings.ToUpper(name) + `_WS_TOKEN"}}`
	}
	gh := `"github":{"personal":{"protocol":"openai","base_url":"https://api.githubcopilot.com","login":"octo",` +
		`"auth":{"type":"cli","login":"copilot"},"models":{"sonnet":"auto"}}}`
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+row("dev")+`,`+row("qa")+`},`+gh+`}}`)
	for k, v := range armPlanted {
		t.Setenv(k, v)
	}
	for k := range armLogins {
		t.Setenv(k, "SENTINEL-login")
	}
	t.Setenv("GH_TOKEN", "SENTINEL-gh")
	t.Setenv(providers.EnvSessionProfile, "qa")
	t.Setenv(route.OverlayVar, "") // ApplyRouteOverlay and carryOverlay export into this process: restore after the run
	armCopilotLogin(t)
	orig := agent.MintSession
	agent.MintSession = func(_ context.Context, p []string, _ int) (string, error) {
		return "cct_ARM_" + strings.Join(p, ","), nil
	}
	t.Cleanup(func() { agent.MintSession = orig })
	return dump
}

// armCopilotLogin pins copilot to a gh login "octo" with verified credits, gh itself a fake that prints a token.
func armCopilotLogin(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	skipWithoutSh(t)
	if err := vault.SetAgentRecord("copilot", vault.AgentRecord{Route: route.Route{Profile: "personal"}}); err != nil {
		t.Fatal(err)
	}
	gh := t.TempDir()
	hosts := "github.com:\n    users:\n        octo:\n    user: octo\n"
	if err := os.WriteFile(filepath.Join(gh, "hosts.yml"), []byte(hosts), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_CONFIG_DIR", gh)
	t.Setenv("PATH", filepath.Join(armSharedFakes(t), "gh-bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := copilot.CopilotUsedPct
	copilot.CopilotUsedPct = func(context.Context, string) (float64, bool) { return 10, true }
	t.Cleanup(func() { copilot.CopilotUsedPct = orig })
}

// armDumps reads the fake vendors' dumps in launch order: the binary and its argv line plus env entries.
func armDumps(t *testing.T, dir string) (bins []string, envs [][]string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(ents, func(a, b os.DirEntry) int { return seqOf(a.Name()) - seqOf(b.Name()) })
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		_, bin, _ := strings.Cut(e.Name(), "-")
		bins, envs = append(bins, bin), append(envs, strings.Split(string(b), "\n"))
	}
	return bins, envs
}

func seqOf(name string) (n int) {
	digits, _, _ := strings.Cut(name, "-")
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// envValue is name's value in a dump; ok is false when name is absent.
func envValue(dump []string, name string) (string, bool) {
	for _, kv := range dump {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// armDevDocOK reports the one-hop $COWORKER_OVERLAY a databricks:dev hop's child inherits: the dev unit, no env layer.
func armDevDocOK(doc string) bool {
	o, err := agentconfig.LoadOverlayContext(context.Background(), doc, nil)
	return err == nil && o.Provider == "databricks" && o.Profile == "dev" && o.Model == "" && len(o.Set)+len(o.Unset)+len(o.Keep) == 0
}

// assertArmDevHop: the child is on dev's route, its key the dev session token, inside the coworker, leaking nothing.
func assertArmDevHop(t *testing.T, name, goos string, dump []string) {
	t.Helper()
	h := armDevHop[name]
	if name == "copilot" && goos != "darwin" {
		assertArmCopilotRegistryHop(t, dump)
		return
	}
	if !slices.ContainsFunc(dump, func(l string) bool { return strings.Contains(l, h.route) }) {
		t.Errorf("%s dev hop: no %s route", name, h.route)
	}
	if v, _ := envValue(dump, h.key); h.key != "" && v != "cct_ARM_dev" {
		t.Errorf("%s dev hop: %s is not the dev session token", name, h.key)
	}
	if v, _ := envValue(dump, route.OverlayVar); !armDevDocOK(v) {
		t.Errorf("%s dev hop: %s is not the dev unit alone: %s", name, route.OverlayVar, v)
	}
	assertArmNoLeak(t, name, dump)
}

// assertArmCopilotRegistryHop: off macOS the hop runs from the private home; route and token ride the SDK, not env.
func assertArmCopilotRegistryHop(t *testing.T, dump []string) {
	t.Helper()
	if v, _ := envValue(dump, "COPILOT_HOME"); !strings.HasSuffix(v, filepath.Join("copilot", "registry-home")) {
		t.Errorf("copilot dev hop: COPILOT_HOME = %q, want the private registry home", v)
	}
	for _, kv := range dump {
		if strings.HasPrefix(kv, "COPILOT_PROVIDER_") {
			t.Errorf("copilot dev hop: registry child inherited the BYOK block %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	if v, _ := envValue(dump, route.OverlayVar); !armDevDocOK(v) {
		t.Errorf("copilot dev hop: %s is not the dev unit alone: %s", route.OverlayVar, v)
	}
	assertArmNoLeak(t, "copilot", dump)
}

// assertArmNoLeak: no planted credential or router secret.
func assertArmNoLeak(t *testing.T, name string, dump []string) {
	t.Helper()
	for k := range armPlanted {
		if _, ok := envValue(dump, k); ok {
			t.Errorf("%s dev hop: inherited %s", name, k)
		}
	}
	assertArmNoLogin(t, name, dump)
	if _, ok := envValue(dump, "GH_TOKEN"); !ok && name != "copilot" {
		t.Errorf("%s dev hop: lost GH_TOKEN, which git and gh need", name)
	}
	assertArmNoSecret(t, name, dump)
}

// assertArmNoSecret: no entry holds the router secret or names another profile.
func assertArmNoSecret(t *testing.T, name string, dump []string) {
	t.Helper()
	for _, kv := range dump {
		if k, v, _ := strings.Cut(kv, "="); v == "rtr-secret-test" || (k == providers.EnvSessionProfile && v != "dev") {
			t.Errorf("%s dev hop: %s holds the router secret or another profile", name, k)
		}
	}
}

// assertArmNoLogin: a dev hop inherits no agent's own login.
func assertArmNoLogin(t *testing.T, name string, dump []string) {
	t.Helper()
	for k := range armLogins {
		if _, ok := envValue(dump, k); ok {
			t.Errorf("%s dev hop: inherited own-login %s", name, k)
		}
	}
}

// armDatabricksEntry reports an env entry that carries a Databricks credential, session token or route.
func armDatabricksEntry(k, v, kv string) bool {
	return k == "DEV_WS_TOKEN" || k == "QA_WS_TOKEN" || strings.HasPrefix(k, "DATABRICKS_") ||
		strings.Contains(v, "cct_ARM") || strings.Contains(kv, "/p/dev") || strings.Contains(kv, "databricks.com")
}

// assertArmOwnLogin: an own-login hop holds no Databricks credential, session token or /p/ route.
func assertArmOwnLogin(t *testing.T, label string, dump []string) {
	t.Helper()
	for _, kv := range dump {
		k, v, _ := strings.Cut(kv, "=")
		if armDatabricksEntry(k, v, kv) {
			t.Errorf("%s own-login hop: %s carries a Databricks credential or route", label, k)
		}
		if owner, ok := armLogins[k]; ok && owner != label {
			t.Errorf("%s own-login hop: inherited %s's own login %s", label, owner, k)
		}
	}
	if _, ok := envValue(dump, "OPENCODE_API_KEY"); label == "opencode" && !ok {
		t.Errorf("opencode own-login hop: lost its own login OPENCODE_API_KEY")
	}
}

// In databricks:dev each dev hop holds only dev's route and session token; after a dev 402 first-party hops hold none.
func TestArmChildEnvPerAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("pre-ship tier: fake vendor spawns")
	}
	for name := range armDevHop {
		for _, goos := range []string{"linux", "darwin"} { // copilot's hop differs per OS; the rest ignore it
			if name != "copilot" && goos == "darwin" {
				continue
			}
			t.Run(name+"/"+goos, func(t *testing.T) { checkArmChildEnv(t, name, goos) })
		}
	}
}

// checkArmChildEnv runs one agent's databricks:dev ask with copilot's OS pinned to goos and checks every hop's env.
func checkArmChildEnv(t *testing.T, name, goos string) {
	t.Helper()
	dump := armFixture(t, true)
	t.Cleanup(copilot.StubGOOS(goos))
	t.Cleanup(copilot.StubRegistry("cct_ARM_dev", "databricks-claude-sonnet-5-5", "databricks-gpt-6-1-sol")) // no live discovery
	code, _, stderr := runCLI(t, "ask", "--agent", name, "--overlay", `{"provider":"databricks","profile":"dev"}`, "--fallback", "all", "go")
	bins, envs := armDumps(t, dump)
	if code == 0 || len(bins) == 0 || bins[0] != armDevHop[name].bin {
		t.Fatalf("exit %d launches %v, want %s's dev hop first\n%s", code, bins, name, stderr)
	}
	assertArmDevHop(t, name, goos, envs[0])
	for i := 1; i < len(bins); i++ {
		assertArmOwnLogin(t, bins[i], envs[i])
	}
	want := []string{armDevHop[name].bin, "claude"} // the agent's own-login pin, then claude
	if name == "claude" || name == "opencode" {     // claude has no pin hop; the fixture pins opencode outside dev
		want = []string{"claude"}
	}
	if !slices.Equal(bins[1:], want) {
		t.Errorf("launches after the dev hop %v, want the pin then claude %v\n%s", bins[1:], want, stderr)
	}
}

// Under --fallback none a databricks:dev ask is exactly one launch: no own-login hop runs inside the arm env.
func TestArmChildEnvFallbackNoneOneHop(t *testing.T) {
	dump := armChildEnvFixture(t)
	code, _, stderr := runCLI(t, "ask", "--agent", "codex", "--overlay", `{"provider":"databricks","profile":"dev"}`, "--fallback", "none", "go")
	bins, envs := armDumps(t, dump)
	if code == 0 || !slices.Equal(bins, []string{"codex"}) {
		t.Fatalf("exit %d launches %v, want only codex's dev hop\n%s", code, bins, stderr)
	}
	assertArmDevHop(t, "codex", "linux", envs[0])
}

// --native is refused under any confinement: opencode's own default login is outside every overlay provider.
func TestCheckNativeRefusedUnderConfinement(t *testing.T) {
	dump := armChildEnvFixture(t)
	for _, c := range []struct{ agent, overlay, want string }{
		{"opencode", `{"provider":"databricks","profile":"dev"}`, "--native: outside overlay databricks·dev"},
		{"codex", `{"provider":"openai","profile":"chatgpt"}`, "--native: outside overlay openai"}, // opencode has no openai account to pass canUse
	} {
		t.Setenv(route.OverlayVar, "")
		t.Setenv(providers.EnvSessionProfile, "qa")
		code, _, stderr := runCLI(t, "ask", "--agent", c.agent, "--native", "--overlay", c.overlay, "go")
		if code != 2 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d stderr %q, want 2 with %q", c.overlay, code, stderr, c.want)
		}
	}
	if bins, _ := armDumps(t, dump); len(bins) != 0 || len(agent.RecentRecords(1)) != 0 {
		t.Fatalf("refused --native launched %v or saved a record", bins)
	}
}

// A --profile naming the armed workspace passes in every spelling the launcher and the registry print.
func TestArmFlagsAcceptsQualifiedArm(t *testing.T) {
	for _, profile := range []string{"dev", "databricks:dev", "databricks·dev"} {
		if err := armFlags("dev", profile, "", false); err != nil {
			t.Errorf("armFlags(dev, %q) = %v, want nil", profile, err)
		}
	}
	for _, profile := range []string{"qa", "databricks·qa", "github·dev"} {
		if err := armFlags("dev", profile, "", false); err == nil {
			t.Errorf("armFlags(dev, %q) = nil, want refusal", profile)
		}
	}
}

// The shared pool and every spelling of the armed workspace pass; another workspace is refused naming both.
func TestArmFlagsPoolInsideConfinement(t *testing.T) {
	for _, profile := range []string{"databricks:", "auto", "databricks:auto"} {
		if err := armFlags("dev", profile, "", false); err != nil {
			t.Errorf("armFlags(dev, %q) = %v, want nil", profile, err)
		}
	}
}

// servesOnly is an armFindings stub: a workspace outside serving fails a typed model with its nearest served ids.
func servesOnly(serving ...string) func(*providers.Provider, string, string, time.Time) []agent.Finding {
	return func(p *providers.Provider, _, model string, _ time.Time) []agent.Finding {
		if model == "" || slices.Contains(serving, p.Name) {
			return nil
		}
		return []agent.Finding{{Check: "served", Profile: p.Name, Model: model, Detail: "no " + model, Served: []string{"near-" + p.Name}}}
	}
}

func poolFixture(t *testing.T, live map[string]int) *providers.Registry {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	origFindings, origCooling, origLive := armFindings, armCooling, armLive
	t.Cleanup(func() { armFindings, armCooling, armLive = origFindings, origCooling, origLive })
	armFindings = noCredential(nil)
	armCooling = func(*providers.Provider, time.Time) bool { return false }
	armLive = func([]*providers.Provider) map[string]int { return live }
	reg := &providers.Registry{Providers: map[string]*providers.Provider{}}
	for _, n := range []string{"dev", "prod", "qa"} {
		reg.Providers[n] = &providers.Provider{Name: n, Preset: providers.PresetDatabricks}
	}
	return reg
}

// Three picks in a row spread over three workspaces, least busy first; a workspace without the model is never picked.
func TestPickWithSpreadsAndFiltersByModel(t *testing.T) {
	cooling := armCooling
	live := map[string]int{"dev": 3, "prod": 0, "qa": 1}
	reg := poolFixture(t, live)
	armCooling = cooling
	var got []string
	for _, c := range []struct {
		want      string
		exhausted bool
	}{
		{"prod", false}, {"qa", false}, {"dev", false},
		{"qa", true},
	} {
		if c.exhausted {
			now := time.Now()
			if err := router.MarkExhausted("databricks·prod", now.Add(time.Minute), now, "dispatch stalled (no output in 5m0s)"); err != nil {
				t.Fatal(err)
			}
		}
		name, _, _, err := pickWith(reg, armQuery{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
		if name != c.want {
			t.Fatalf("picks = %v, want next pick %q (prod exhausted: %v)", got, c.want, c.exhausted)
		}
		live[name] += 3 // the launched run's marker: each next pick sees it
	}
	armFindings = servesOnly("dev", "prod")
	for range 4 {
		if name, _, _, err := pickWith(reg, armQuery{Model: "kimi-k3"}, time.Now()); err != nil || name == "qa" {
			t.Fatalf("pick = %q, %v: qa does not serve the model", name, err)
		}
	}
}

// A typed model no workspace serves fails naming it and the nearest ids; untyped or allowed swaps fall back as before.
func TestPickWithUnservedModel(t *testing.T) {
	reg := poolFixture(t, nil)
	armFindings = servesOnly()
	_, _, _, err := pickWith(reg, armQuery{Model: "kimi-k3-1-pro", Strict: true}, time.Now())
	assertUnacceptedPick(t, err)
	if name, _, _, err := pickWith(reg, armQuery{Model: "kimi-k3-1-pro"}, time.Now()); err != nil || name == "" {
		t.Errorf("a swap-allowed pick = %q, %v, want the fallback pick", name, err)
	}
	if name, _, _, err := pickWith(reg, armQuery{Strict: true}, time.Now()); err != nil || name == "" {
		t.Errorf("an untyped pick = %q, %v, want a pick", name, err)
	}
}

func assertUnacceptedPick(t *testing.T, err error) {
	t.Helper()
	var unaccepted *agent.UnacceptedError
	if !errors.As(err, &unaccepted) || unaccepted.Kind != agent.UnacceptedUnserved ||
		!strings.Contains(err.Error(), "kimi-k3-1-pro") || !strings.Contains(err.Error(), "no signed-in Databricks workspace serves it") ||
		!strings.Contains(err.Error(), "near-dev, near-prod, near-qa") {
		t.Fatalf("strict pick error = %v, want the model, the refusal and the nearest ids", err)
	}
	if code := ApplyCode(err); code != 2 {
		t.Errorf("ApplyCode = %d, want 2", code)
	}
}

// hostFixture installs a fake ssh on PATH and a fake remote bin ($HARNESS_REMOTE_BIN) printing banner, then NDJSON.
func hostFixture(t *testing.T, banner string, lines []string, exit int) string {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	skipWithoutSh(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	sshBody := "#!/bin/sh\nwhile [ \"$1\" != \"--\" ]; do shift; done\nshift; shift\nexec sh -c \"$1\"\n"
	if exit == 255 {
		sshBody = "#!/bin/sh\necho 'ssh: connect to host fakehost port 22: Connection refused' >&2\nexit 255\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(sshBody), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "events.ndjson")
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "remote-cc")
	body := "#!/bin/sh\n"
	if banner != "" {
		body += "echo '" + banner + "'\n"
	}
	body += "cat '" + data + "'\n"
	if exit != 0 && exit != 255 {
		body += "exit " + string(rune('0'+exit)) + "\n"
	}
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(remote.BinEnv, bin)
	return bin
}

// A child of a live --carry dispatch has the depth a direct call has; any other parent, plain Pi too, adds its level.
func TestCarrierLevelIsNotCountedInDepth(t *testing.T) {
	if proc.Parent(proc.Parent(os.Getpid())) <= 1 {
		t.Skip("no parent-process table here (windows), or no grandparent to carry from")
	}
	saveCarrierRecords(t)
	depth := func(parent string) int {
		values := proc.Values{proc.DispatchIDEnv: parent, proc.DispatchDepthEnv: "0"}
		return agent.NewRecord("claude", agent.RunOptions{Values: values}, time.Now()).Depth
	}
	for parent, want := range map[string]int{
		"20261122T000000.001-gemini": 0, "20261122T000000.002-codex": 1, "20261122T000000.008-pi": 1,
		"20261122T000000.003-gemini":             1, // a finished carrier id reused
		"20261122T000000.004-gemini":             1, // live but not an ancestor
		"20261122T000000.005-gemini":             1, // dead: its pid now names another process
		"20261122T000000.006-gemini":             2, // a nested carrier
		"20261122T000000.009-gemini":             1, // forged: no record
		"20261122T000000.00":                     1, // a prefix of the carrier record
		"../dispatch/20261122T000000.001-gemini": 1,
		"20261122T000000.010-gemini":             1, // a running dispatch sits between: a forged carrier id
		"20261122T000000.012-gemini":             0, // a grandparent carrier with no dispatch between
	} {
		if got := depth(parent); got != want {
			t.Errorf("child of %s: depth = %d, want %d", parent, got, want)
		}
	}
}

// A typed --profile workspace exports the fence the --overlay form does, and still cannot leave an inherited one.
func TestTypedArmExportsFence(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+
		`"dev":{"preset":"databricks","host":"https://dev.example.com","auth":{"type":"none"}},`+
		`"qa":{"preset":"databricks","host":"https://qa.example.com","auth":{"type":"none"}}}}}`)
	fs, f := askFlagSet()
	if err := fs.Parse([]string{"--profile", "qa", "--fallback", "all"}); err != nil {
		t.Fatal(err)
	}
	r := (&askRun{ctx: t.Context(), ag: "codex"}).takeFlags(fs, f)
	_, done := r.checkArm()
	got, err := agentconfig.LoadOverlayContext(r.ctx, "", nil)
	if done || got.Route() != (route.Route{Provider: "databricks", Profile: "qa"}) {
		t.Errorf("done = %v, %s = %q (%v), want the databricks qa unit", done, route.OverlayVar, proc.Value(r.ctx, route.OverlayVar), err)
	}
	if r.auto != "qa" || agent.AutoFailoverProvider(r.ctx) != router.RouteDatabricks {
		t.Errorf("typed qa under --fallback all: auto = %q, failover = %q; want a movable start", r.auto, agent.AutoFailoverProvider(r.ctx))
	}
	r.conf.fallback, r.ctx, r.auto = route.FallbackNone, t.Context(), ""
	if r.checkArm(); r.auto != "" || agent.AutoFailoverProvider(r.ctx) != "" {
		t.Errorf("typed qa under --fallback none: auto = %q, failover = %q; want a lock", r.auto, agent.AutoFailoverProvider(r.ctx))
	}
	r.conf.fallback, r.auto = route.FallbackAll, ""
	r.ctx = proc.WithValues(t.Context(), proc.Values{route.OverlayVar: agentconfig.Overlay{Provider: "databricks", Profile: "dev"}.Doc()})
	if code, done := r.checkArm(); !done || code != 2 {
		t.Errorf("inherited dev fence: checkArm = %d, %v; want refusal", code, done)
	}
}

// The run's caps survive into the confinement a child inherits.
func TestConfinementCarriesCaps(t *testing.T) {
	one, tok := 1, 7
	doc := agentconfig.Overlay{MaxChildren: &one, MaxTreeTokens: &tok}.Doc()
	ctx := proc.WithValues(t.Context(), proc.Values{route.OverlayVar: doc})
	got := confinement(ctx, "databricks", "qa")[route.OverlayVar]
	o, err := agentconfig.LoadOverlayContext(proc.WithValues(t.Context(), proc.Values{route.OverlayVar: got}), "", nil)
	if err != nil || o.MaxChildren == nil || *o.MaxChildren != 1 || o.MaxTreeTokens == nil || *o.MaxTreeTokens != 7 || o.Provider != "databricks" {
		t.Errorf("doc %s: err %v, want provider databricks, maxChildren 1, maxTreeTokens 7", got, err)
	}
}

func TestTypedWorkspace(t *testing.T) {
	for profile, want := range map[string]route.Route{"": {}, "databricks:qa": {}, "databricks:auto": {}, "session": {}} {
		if got := TypedWorkspace(profile); got != want {
			t.Errorf("TypedWorkspace(%q) = %+v, want %+v", profile, got, want)
		}
	}
}

// TestChildRouteFenceRespectsParentAuthority checks child fences under unpinned and dev-only parents.
func TestChildRouteFenceRespectsParentAuthority(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{
		"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"pat"}},
		"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}},
		"prod":{"preset":"databricks","host":"https://prod.cloud.databricks.com","auth":{"type":"pat"}}
	}}}`)
	for _, parent := range []string{"databricks:auto", "databricks:dev"} {
		confine(t, parent)
		for _, profile := range []string{"dev", "qa", "prod"} {
			ctx, err := ApplyRoute(t.Context(), route.Route{Provider: "databricks", Profile: profile}, "", "claude", "", route.FallbackAgents)
			if parent == "databricks:dev" && profile != "dev" {
				if err == nil || !strings.Contains(err.Error(), "cannot leave databricks·dev; drop --provider/--profile (parent fence)") {
					t.Fatalf("fenced dev -> %s: %v", profile, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s -> %s: %v", parent, profile, err)
			}
			assertChildFence(t, ctx, profile)
		}
	}
}

func assertChildFence(t *testing.T, ctx context.Context, profile string) {
	t.Helper()
	if got := router.ArmProfileContext(ctx); got != profile {
		t.Fatalf("child fence %q, want %q", got, profile)
	}
	if got, err := agent.TokenScope(ctx, profile); err != nil || !slices.Equal(got, []string{profile}) {
		t.Fatalf("child token scope %v %v, want only %s", got, err, profile)
	}
}

func TestRecoverRestoresRecordedParentFenceBeforeOverlayFlags(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{
		"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"pat"}}
	}}}`)
	confine(t, "")
	for _, rec := range []agent.Record{
		{ID: "owner", Agent: "claude", Route: route.Route{Provider: "databricks", Profile: "dev"}},
		{ID: "leaf", Agent: "claude", Parent: "owner"},
	} {
		if err := rec.Save(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, err := recoveryFence(t.Context(), "leaf")
	if err != nil {
		t.Fatal(err)
	}
	assertChildFence(t, ctx, "dev")
	if _, err := ApplyRoute(ctx, route.Route{Provider: "databricks", Profile: "qa"}, "", "claude", "", route.FallbackAll); err == nil {
		t.Fatal("recovery widened the recorded parent's dev fence")
	}
	confine(t, "databricks:qa")
	if _, err := recoveryFence(t.Context(), "leaf"); err == nil {
		t.Fatal("recovery replaced a different ambient fence")
	}
}

func TestRecoverRestoresFenceFromParentRoutePlan(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, rec := range []agent.Record{
		{ID: "owner", Agent: "claude", RoutePlan: &agent.RoutePlan{Fence: route.Fence{Profiles: []string{"dev"}}}},
		{ID: "leaf", Agent: "claude", Parent: "owner"},
	} {
		if err := rec.Save(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, err := recoveryFence(t.Context(), "leaf")
	if err != nil {
		t.Fatal(err)
	}
	got, err := proxy.ConfinementFence(ctx)
	if err != nil || got.Open || !slices.Equal(got.Profiles, []string{"dev"}) {
		t.Fatalf("recovered fence %+v %v, want closed {dev}", got, err)
	}
}

func TestRecoverMissingParentIsRuntimeErrorWithFenceRemedy(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.Record{ID: "leaf", Agent: "claude", Parent: "missing-owner"}
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--retry", "leaf", "--recover", "--dry-run"}) })
	if code != 1 || !strings.Contains(stderr, "missing-owner: cannot restore fence") {
		t.Fatalf("exit %d message %q", code, stderr)
	}
}

func TestEffortFlagRefusesUnknownValue(t *testing.T) {
	vaulttest.Use(t)
	confine(t, "")
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--agent", "codex", "--effort", "turbo", "--dry-run", "x"}) })
	if code != 2 || !strings.Contains(stderr, "minimal, low, medium, high, xhigh, max") {
		t.Fatalf("exit %d message %q", code, stderr)
	}
}

func TestRecoverWithoutRetryKeepsUsageError(t *testing.T) {
	vaulttest.Use(t)
	confine(t, "")
	code, _, stderr := hosttest.CaptureOutput(t, func() int { return Cmd([]string{"--recover", "--dry-run", "task"}) })
	if code != 2 || !strings.Contains(stderr, "--recover needs --retry <id>") {
		t.Fatalf("exit %d message %q", code, stderr)
	}
}

func TestAutoProviderProfileSkipsNotReadyAndServesClaude(t *testing.T) {
	vaulttest.Use(t)
	prev := router.OwnLoginState
	t.Cleanup(func() { router.OwnLoginState = prev })
	router.OwnLoginState = func(string) providers.AuthState { return providers.AuthState{Present: true} }
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"a-key":     {Name: "a-key", Provider: "google", Auth: providers.Auth{Type: providers.AuthKey, Env: "MISSING_GOOGLE_KEY"}},
		"g-login":   {Name: "g-login", Provider: "google", Auth: providers.Auth{Type: providers.AuthCLI, Login: "gemini"}},
		"ant-login": {Name: "ant-login", Provider: "anthropic", Auth: providers.Auth{Type: providers.AuthCLI, Login: "claude"}},
	}}
	ctx := agent.PeekContext(t.Context())
	gotG, err := autoProviderProfile(ctx, reg, "google", "gemini", "")
	if err != nil || gotG != "g-login" {
		t.Fatalf("google:auto = %q, %v; want g-login (skipping uncredentialed a-key)", gotG, err)
	}
	gotC, err := autoProviderProfile(ctx, reg, "anthropic", "claude", "")
	if err != nil || gotC != "ant-login" {
		t.Fatalf("anthropic:auto = %q, %v; want ant-login for claude", gotC, err)
	}
}

func TestApplyProviderAllowsMagnitudeForServingAgents(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"magnitude":{`+
		`"local":{"protocol":"openai","base_url":"http://127.0.0.1:10100/v1","routes":{"anthropic":"http://127.0.0.1:10100/anthropic"},"auth":{"type":"key","command":"echo local"}}}}}`)
	if _, err := applyProvider(t.Context(), "magnitude", "local", "pi", ""); err != nil {
		t.Fatalf("applyProvider(magnitude, local, pi) = %v, want nil", err)
	}
	if _, err := applyProvider(t.Context(), "magnitude", "local", "claude", ""); err != nil {
		t.Fatalf("applyProvider(magnitude, local, claude) = %v, want nil", err)
	}
	if _, err := applyProvider(t.Context(), "magnitude", "local", "gemini", ""); err == nil || !strings.Contains(err.Error(), "cannot serve gemini") {
		t.Fatalf("applyProvider(magnitude, local, gemini) = %v, want cannot serve gemini", err)
	}
}
