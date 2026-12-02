package cli

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func candidates(words ...string) []string { return completionEngine().Candidates(words) }

// candidatesWithin fails the test if completion hangs, which would mean it dispatched a run func.
func candidatesWithin(t *testing.T, words ...string) []string {
	t.Helper()
	done := make(chan []string, 1)
	go func() { done <- candidates(words...) }()
	select {
	case got := <-done:
		return got
	case <-time.After(2 * time.Second):
		t.Fatalf("Candidates(%v) hung: completion must never dispatch a run func", words)
		return nil
	}
}

func sortedSubwords(n *helptext.Node) []string {
	var out []string
	for w := range n.Sub {
		out = append(out, w)
	}
	slices.Sort(out)
	return out
}

// vendorSubwords is every vendor subverb page, sorted.
func vendorSubwords() []string {
	var out []string
	for sub := range agentSubPages {
		out = append(out, sub)
	}
	slices.Sort(out)
	return out
}

func TestCompletionTopLevel(t *testing.T) {
	got := candidates("")
	for _, want := range []string{"memory", "doctor", "install", "help"} {
		if !slices.Contains(got, want) {
			t.Errorf("top-level candidates missing %q: %v", want, got)
		}
	}
	for _, hidden := range []string{"models", "agents", "review",
		"completion", "__complete", "hook", "statusline", "version", "resolve", "claude"} {
		if slices.Contains(got, hidden) {
			t.Errorf("top-level candidates must not offer hidden %q: %v", hidden, got)
		}
	}
}

// TestCompletionExact: each word list completes to exactly the want list; nil means none (shell falls back to files).
func TestCompletionExact(t *testing.T) {
	for _, tc := range []struct {
		name  string
		words []string
		want  []string
	}{
		{"prefix filter", []string{"me"}, []string{"memory"}},
		{"vault subcommand", []string{"vault", "s"}, []string{"set"}},
		{"memory subcommand", []string{"memory", "rev"}, []string{"review"}},
		{"leaf offers nothing", []string{"gateway", "route", "--task", ""}, nil},
		{"gemini catalog despite bare launcher", []string{"gemini", "ca"}, []string{"catalog"}},
		{"install flags", []string{"install", "--"}, []string{"--dry-run", "--force", "--tools", "--verbose"}},
		{"theme flags", []string{"configure", "theme", "--"}, []string{"--palettes", "--reset"}},
		{"doctor subverbs", []string{"doctor", ""}, []string{"agent", "audit", "git", "hooks", "mcp", "probe", "prompts", "proxy", "scan", "secrets", "--all-builds", "--format", "--refresh"}},
		{"doctor flags", []string{"doctor", "--"}, []string{"--all-builds", "--format", "--refresh"}},
		{"doctor secrets flags", []string{"doctor", "secrets", "--"}, []string{"--days", "--fix", "--format", "--range", "--since"}},
		{"ask --agent values", []string{"agents", "ask", "--agent", ""}, []string{"claude", "codex", "copilot", "gemini", "opencode", "pi"}},
		{"ask --pool values", []string{"agents", "ask", "--pool", ""}, []string{"claude", "native", "hybrid", "databricks", "auto"}},
		{"ask --model has no domain", []string{"agents", "ask", "--model", ""}, nil},
		{"bare flag keeps prefix match", []string{"agents", "ask", "--agent"}, []string{"--agent", "--agents"}},
		{"vendor past double dash", []string{"codex", "--", ""}, nil},
		{"resolve-agent domain", []string{"worktree", "land", "--resolve-agent", ""},
			[]string{"claude", "codex", "copilot", "gemini", "opencode", "pi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := candidates(tc.words...); !slices.Equal(got, tc.want) {
				t.Errorf("%v = %v, want %v", tc.words, got, tc.want)
			}
		})
	}
}

// TestCompletionContains: each word list offers at least the wanted candidates.
func TestCompletionContains(t *testing.T) {
	for _, tc := range []struct {
		name  string
		words []string
		want  []string
	}{
		{"completion --install", []string{"completion", "--"}, []string{"--install"}},
		{"usage --show", []string{"usage", "--"}, []string{"--show"}},
		{"models preflight --live", []string{"models", "preflight", "--"}, []string{"--live"}},
		{"configure --agent", []string{"configure", "--a"}, []string{"--agent", "--all"}},
		{"databricks --profile", []string{"databricks", "--"}, []string{"--profile"}},
		{"clip --serve", []string{"clip", "--"}, []string{"--serve"}},
		{"theme values", []string{"configure", "theme", ""}, append([]string{"apply", "statusline"}, theme.GradientNames()...)},
		{"network subverbs", []string{"network", ""}, []string{"browser", "pki", "websearch", "remote"}},
		{"--flag=value", []string{"agents", "ask", "--agent=co"}, []string{"--agent=codex"}},
		{"agents status --agent values", []string{"agents", "status", "--agent", ""}, []string{"claude", "codex", "copilot", "gemini", "opencode"}},
		{"agents cancel flags", []string{"agents", "cancel", "--"}, []string{"--dry-run", "--lost"}},
		{"vendor profile flags", []string{"codex", "profile", "--"}, []string{"--clear", "--off"}},
		{"doctor agent values", []string{"doctor", "agent", ""}, []string{"claude", "codex", "copilot", "gemini", "opencode", "pi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := candidates(tc.words...)
			for _, want := range tc.want {
				if !slices.Contains(got, want) {
					t.Errorf("%v = %v, missing %q", tc.words, got, want)
				}
			}
		})
	}
}

func TestCompletionAfterBoolFlagOffersNextFlag(t *testing.T) {
	for _, tc := range []struct {
		words []string
		typed string
	}{
		{[]string{"clean", "--dry-run", ""}, "--dry-run"},
		{[]string{"usage", "--context", ""}, "--context"},
		{[]string{"network", "remote", "--status", ""}, "--status"},
	} {
		got := candidates(tc.words...)
		if len(got) == 0 {
			t.Fatalf("%v offered no candidates; want the remaining flags", tc.words)
		}
		if slices.Contains(got, tc.typed) {
			t.Errorf("%v: already-typed %s must not be re-offered: %v", tc.words, tc.typed, got)
		}
		for _, g := range got {
			if g[0] != '-' {
				t.Errorf("%v: expected only flags after a boolean flag, got %v", tc.words, got)
			}
		}
	}
}

func TestCompletionSkipsTypedFlags(t *testing.T) {
	got := candidates("usage", "--context", "--")
	if slices.Contains(got, "--context") {
		t.Errorf("typed --context must drop out: %v", got)
	}
	for _, want := range []string{"--days", "--session", "--format"} {
		if !slices.Contains(got, want) {
			t.Errorf("usage --context -- candidates %v missing %q", got, want)
		}
	}
}

var helpPageCache = map[string]helpPageResult{} // serial tests only: none of the sweeps run in parallel

type helpPageResult struct {
	code int
	text string
}

// helpPageText renders `claude-code <path> -h` once per process: four sweeps share every page.
func helpPageText(t *testing.T, path []string) (int, string) {
	t.Helper()
	key := strings.Join(path, " ")
	if r, ok := helpPageCache[key]; ok {
		return r.code, r.text
	}
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int {
		return Run(append(append([]string{"claude-code"}, path...), "-h"))
	})
	helpPageCache[key] = helpPageResult{code, stdout + stderr}
	return code, stdout + stderr
}

// helpFlagRE pulls each long flag out of a FLAGS row label ("  -n, --name string  desc").
var helpFlagRE = regexp.MustCompile(`^  (?:-[A-Za-z0-9], )?--([A-Za-z0-9][A-Za-z0-9_-]*)`)

func TestCompletionMatchesHelpFlags(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	vaulttest.UseFreshKey(t)
	t.Setenv("HOME", t.TempDir())
	tree, exempt := specTree(), helpFlagDriftExempt()
	for _, c := range commands() {
		if !c.sideEffectHelp {
			checkSpecMatchesHelp(t, []string{c.name}, tree[c.name], exempt)
		}
	}
}

// helpFlagDriftExempt maps spec paths whose help and completion differ to the reason.
func helpFlagDriftExempt() map[string]string {
	m := map[string]string{"anthropic science": "-h is forwarded to the external claude-science CLI",
		"clip paste": "-h is forwarded verbatim to the real wl-paste"}
	for _, v := range []string{"copilot", "codex", "gemini", "opencode", "pi"} {
		m[v] = "bare launcher: its native flags never complete before a subword (noComplete)"
	}
	for _, n := range reviewToolNames() {
		m["review "+n] = "detectors keep their former scripts' flags; reviewSpec offers none on purpose"
	}
	return m
}

func checkSpecMatchesHelp(t *testing.T, path []string, node *helptext.Node, exempt map[string]string) {
	t.Helper()
	for word, sub := range node.Sub {
		checkSpecMatchesHelp(t, append(slices.Clone(path), word), sub, exempt)
	}
	label := strings.Join(path, " ")
	if exempt[label] != "" {
		return
	}
	code, text := helpPageText(t, path)
	if code != 0 {
		t.Errorf("%s -h: exit %d\n%s", label, code, text)
		return
	}
	var spec []string
	for _, f := range node.Flags {
		if len(f.Name) > 1 && !f.Hidden { // help omits hidden plumbing flags and renders one-letter flags as -n
			spec = append(spec, f.Name)
		}
	}
	slices.Sort(spec)
	if help := helpLongFlags(text); !slices.Equal(help, spec) {
		t.Errorf("%s: -h documents %v, completion offers %v", label, help, spec)
	}
}

func helpLongFlags(text string) []string {
	var out []string
	inFlags := false
	for line := range strings.SplitSeq(text, "\n") {
		if line == "FLAGS" {
			inFlags = true
			continue
		}
		if line == "" || !strings.HasPrefix(line, "  ") {
			inFlags = false
		}
		if m := helpFlagRE.FindStringSubmatch(line); inFlags && m != nil && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// TestLaunchersNeverOfferFlagsOrDispatch: a bare launcher's own flags are never ours to complete.
func TestLaunchersNeverOfferFlagsOrDispatch(t *testing.T) {
	for _, name := range []string{"codex", "copilot", "opencode", "gemini", "claude", "pi"} {
		if lookup(name) == nil {
			t.Errorf("launcher %q is not a registered verb", name)
		}
		if n := specTree()[name]; n != nil && len(n.Flags) != 0 {
			t.Errorf("specTree()[%q] must not carry its own flags (bare launcher)", name)
		}
		if got := candidatesWithin(t, name, "--"); len(got) != 0 {
			t.Errorf("Candidates(%q --) = %v, want none", name, got)
		}
	}
}

// TestCompletionScriptBash checks syntax, registers only claude-code, and drives completion against an argv stub.
func TestCompletionScriptBash(t *testing.T) {
	hosttest.SkipOnWindows(t, "bash")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not on PATH")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "completion.bash")
	code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdCompletion([]string{"bash"}) })
	if code != 0 {
		t.Fatalf("completion bash exit %d", code)
	}
	hosttest.WriteRel(t, dir, "completion.bash", out)
	if out, err := exec.Command(bash, "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
	argvFile := filepath.Join(dir, "argv")
	stub := "#!" + bash + "\nprintf '%s\\n' \"$@\" > " + textutil.ShellQuote(argvFile) + "\necho codex\n"
	if err := os.WriteFile(filepath.Join(dir, "claude-code"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	// Only words through COMP_CWORD reach the harness, excluding words after the cursor.
	drive := "source " + textutil.ShellQuote(script) + "\n" +
		`complete -p codex 2>/dev/null && exit 3; complete -p claude-code >&2` + "\n" +
		`COMP_WORDS=(claude-code codex d ignored); COMP_CWORD=2` + "\n" +
		`_claude_code` + "\n" +
		`printf '%s\n' "${COMPREPLY[@]}"`
	cmd := exec.Command(bash, "-c", drive)
	cmd.Env = append(cmd.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	outb, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash drive (exit 3 = codex registered): %v\n%s%s", err, outb, stderr.String())
	}
	if want := "complete -o default -F _claude_code claude-code"; strings.TrimSpace(stderr.String()) != want {
		t.Errorf("registration = %q, want %q", stderr.String(), want)
	}
	if strings.TrimSpace(string(outb)) != "codex" {
		t.Errorf("COMPREPLY = %q, want codex", outb)
	}
	argv, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(argv)); !slices.Equal(got, []string{"__complete", "codex", "d"}) {
		t.Errorf("completion argv = %v, want [__complete codex d]", got)
	}
}

// TestCompletionInstallHonorsBashCompletionUserDirOverride pins BASH_COMPLETION_USER_DIR and the XDG fallback.
func TestCompletionInstallHonorsBashCompletionUserDirOverride(t *testing.T) {
	override := t.TempDir()
	t.Setenv("BASH_COMPLETION_USER_DIR", override)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // must be ignored while the override is set
	code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdCompletion([]string{"--install"}) })
	if code != 0 {
		t.Fatalf("completion --install exit %d", code)
	}
	path := filepath.Join(override, "completions", "claude-code")
	if !strings.Contains(out, path) {
		t.Errorf("completion --install printed %q, want it to name %s", out, path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read installed script: %v", err)
	}
	if !strings.Contains(string(body), "_claude_code()") {
		t.Errorf("installed file is not the completion script:\n%s", body)
	}

	t.Setenv("BASH_COMPLETION_USER_DIR", "")
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	if code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdCompletion([]string{"--install"}) }); code != 0 {
		t.Fatalf("completion --install (XDG fallback) exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(xdg, "bash-completion", "completions", "claude-code")); err != nil {
		t.Errorf("XDG_DATA_HOME fallback did not install: %v", err)
	}
}

// isolateCompletionEnv points every on-disk domain at a fresh temp dir so tests never read this machine's state.
func isolateCompletionEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
}

func TestCompletionNeverInvokesARunFunc(t *testing.T) {
	isolateCompletionEnv(t)
	for _, c := range commands() {
		candidatesWithin(t, c.name, "")
		for sub := range specTree()[c.name].Sub {
			candidatesWithin(t, c.name, sub, "")
		}
	}
}

// TestVendorCompletionOffersEverySubverb: `<vendor> <tab>` offers every vendor subverb page.
func TestVendorCompletionOffersEverySubverb(t *testing.T) {
	want := vendorSubwords()
	for _, vendor := range agent.Names() {
		if specTree()[vendor] == nil { // an agent with no vendor verb yet (pi)
			continue
		}
		got := candidates(vendor, "")
		slices.Sort(got)
		wantVendor := want
		for own := range agentOwnVerbs { // codex cloud, gemini vscode: one agent's own subcommand, not a shared page
			if own[0] == vendor {
				wantVendor = slices.Sorted(slices.Values(append(slices.Clone(wantVendor), own[1])))
			}
		}
		if !slices.Equal(got, wantVendor) {
			t.Errorf("Candidates([%q \"\"]) = %v, want %v", vendor, got, wantVendor)
		}
	}
}

// TestSpecTreeSubwordsMatchDispatch: a word added to a verb's dispatch switch must get a specTree entry.
func TestSpecTreeSubwordsMatchDispatch(t *testing.T) {
	vaulttest.UseFreshKey(t)
	tree := specTree()
	for verb, want := range map[string][]string{
		"vault":   {"ls", "set", "get", "rm", "import", "export", "rotate-secret"},
		"network": {"browser", "pki", "websearch", "remote"},
		"memory": {"search", "remember", "init", "review", "feedback", "update",
			"index", "path", "watch", "fmt", "report", "sandbox", "extract", "shadow", "store"},
		"gateway":  {"proxy", "resolve", "jev"},
		"agents":   {"sync", "tree", "dashboard", "list", "ask", "label", "codemode", "diff", "format", "find", "send", "msg", "mcp", "status", "result", "cancel", "wait", "brief", "lint"},
		"worktree": {"list", "create", "land", "clean", "clean-all", "base", "gate", "commit", "pr", "checks", "comment"},
		"gemini":   append(vendorSubwords(), "vscode"),
		"review":   reviewToolNames(),
	} {
		node := tree[verb]
		if node == nil {
			t.Errorf("%s: no node in specTree()", verb)
			continue
		}
		slices.Sort(want)
		if got := sortedSubwords(node); !slices.Equal(got, want) {
			t.Errorf("%s subwords = %v, want %v", verb, got, want)
		}
	}

}

// TestHookDomainMatchesRegistry: `hook <tab>` offers every event settings.Specs declares, in registry order.
func TestHookDomainMatchesRegistry(t *testing.T) {
	var want []string
	for _, s := range settings.Specs() {
		if !slices.Contains(want, s.Event) {
			want = append(want, s.Event)
		}
	}
	if got := settings.HookEvents(); !slices.Equal(got, want) {
		t.Errorf("settings.HookEvents() = %v, want %v (settings.Registry)", got, want)
	}
	if got := candidates("hook", ""); !slices.Equal(got, want) {
		t.Errorf("hook = %v, want every registered event %v", got, want)
	}
}

// TestMain runs in the hermetic host (hosttest): no live provider pins, vault or vendor CLIs are reachable.
func TestMain(m *testing.M) {
	wireSeams()
	worktree.LaneReviewReader = nil // land tests have no review ledger
	agent.NoticeOut = io.Discard
	agent.StubProxyForTest("http://127.0.0.1:9999", "rtr-secret-test") // the moved batch/envelope tests reach the proxy
	agent.StubRefreshListingForTest()
	agentconfig.SetCatalogWarn(io.Discard)
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	proxy.HolderComm = func(int) string { return "claude-code" } // router-state tests record this test binary's pid as the proxy
	code := m.Run()
	cleanup()
	hosttest.Cleanup()
	os.Exit(code)
}

// cliScratch isolates CLAUDE_CONFIG_DIR, credential env vars and PATH so commands never touch real machine state.
func cliScratch(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no external credential helpers or other CLIs
	for _, k := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", providers.EnvSessionProfile} {
		t.Setenv(k, "")
	}
}

// --remote cannot also be --host or --host-browser on a login, in either flag order: one line, exit 2, nothing run.
func TestRemoteLoginRefusesHostAndHostBrowser(t *testing.T) {
	for _, argv := range [][]string{
		{"claude-code", "--remote", "a", "--host", "b", "databricks", "login", "--dry-run"},
		{"claude-code", "--host", "b", "--remote", "a", "databricks", "login", "--dry-run"},
		{"claude-code", "--remote", "a", "databricks", "login", "--host-browser"},
	} {
		code, _, stderr := hosttest.CaptureOutput(t, func() int { c, _ := runRouted(argv, argv[1]); return c })
		if code != 2 || strings.Count(strings.TrimSpace(stderr), "\n") != 0 || !strings.Contains(stderr, "--remote with --host") {
			t.Errorf("%q: exit %d stderr %q, want exit 2 and one line naming both flags", argv[1:], code, stderr)
		}
	}
}

// --remote <h> pins the login host for `databricks login` only; the refused --host pair pins nothing.
func TestRemoteLoginPinsHostRefusedPairPinsNothing(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv("HARNESS_LOGIN_REMOTE", "")
	t.Setenv("HARNESS_EGRESS_HOST", "") // restored when the test ends, whatever runVia pinned
	login := []string{"claude-code", "--remote", "devhost-test", "databricks", "login", "--profile", "no-such-profile", "--dry-run"}
	for _, c := range []struct {
		argv     []string
		wantCode int
		pinned   string
		stderr   string
	}{
		{login, 1, "devhost-test", ""},
		{append(slices.Clone(login[:3]), "--host", "other", "databricks", "login"), 2, "", "--remote with --host"},
		{[]string{"claude-code", "--remote", "devhost-test", "version"}, 0, "", ""},
	} {
		t.Setenv("HARNESS_LOGIN_REMOTE", "")
		code, _, stderr := hosttest.CaptureOutput(t, func() int { rc, _ := runRouted(c.argv, c.argv[1]); return rc })
		if got := os.Getenv("HARNESS_LOGIN_REMOTE"); code != c.wantCode || got != c.pinned || !strings.Contains(stderr, c.stderr) {
			t.Errorf("%q: exit %d, login host %q, stderr %q; want exit %d, login host %q, stderr containing %q",
				c.argv[1:], code, got, stderr, c.wantCode, c.pinned, c.stderr)
		}
	}
}

func TestRemoteLocalhostClearsInheritedEgress(t *testing.T) {
	vaulttest.Use(t)
	const inherited = "inherited-remote"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--remote", "localhost"}, ""},
		{[]string{"--remote=localhost"}, ""},
		{[]string{"--host", "localhost"}, inherited},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Setenv("HARNESS_EGRESS_HOST", inherited)
			argv := append(append([]string{"claude-code"}, tc.args...), "version")
			code, _, stderr := hosttest.CaptureOutput(t, func() int { return Run(argv) })
			if code != 0 {
				t.Fatalf("exit=%d stderr=%q, want local command success", code, stderr)
			}
			if got := os.Getenv("HARNESS_EGRESS_HOST"); got != tc.want {
				t.Errorf("egress host=%q, want %q", got, tc.want)
			}
		})
	}
}

func BenchmarkLookup(b *testing.B) {
	commands()
	b.ReportAllocs()
	for b.Loop() {
		lookup("models")
		lookup("nope")
	}
}

func BenchmarkCompleteVerbs(b *testing.B) {
	e := completionEngine()
	e.Candidates([]string{""})
	b.ReportAllocs()
	for b.Loop() {
		e.Candidates([]string{"w"})
	}
}

func BenchmarkBuildSpecTree(b *testing.B) {
	commands()
	b.ReportAllocs()
	for b.Loop() {
		buildSpecTree()
	}
}
