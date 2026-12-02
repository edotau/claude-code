package cli

import (
	"bytes"
	"fmt"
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
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/remote/tailscale"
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

func TestFlagEqualsValueFormKeepsPrefix(t *testing.T) {
	got := candidates("agents", "ask", "--agent=co")
	for _, g := range got {
		if !strings.HasPrefix(g, "--agent=") {
			t.Errorf("ask --agent=co = %v, every candidate must keep the --agent= prefix", got)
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

func TestCompleteDispatch(t *testing.T) {
	code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdComplete([]string{"me"}) })
	if code != 0 {
		t.Fatalf("__complete me exit %d", code)
	}
	if strings.TrimSpace(out) != "memory" {
		t.Errorf("__complete me = %q, want memory", out)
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

func TestCompletionHelpExitsZeroWithoutInstalling(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BASH_COMPLETION_USER_DIR", dir)
	for _, flagArg := range []string{"-h", "--help"} {
		code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return cmdCompletion([]string{flagArg}) })
		if code != 0 {
			t.Errorf("completion %s exit %d, want 0", flagArg, code)
		}
		if out := stdout + stderr; !strings.Contains(out, "usage: "+completionPage.Usage) {
			t.Errorf("completion %s missing usage line:\n%s", flagArg, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "completions", "claude-code")); err == nil {
		t.Error("-h/--help must not install anything")
	}
}

func TestCompletionUnknownArgExitsTwo(t *testing.T) {
	if code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdCompletion([]string{"--bogus"}) }); code != 2 {
		t.Errorf("completion --bogus exit %d, want 2", code)
	}
}

// isolateCompletionEnv points every on-disk domain at a fresh temp dir so tests never read this machine's state.
func isolateCompletionEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
}

// TestGoldenProbesNowNonEmpty: every probe once recorded as empty now returns at least one candidate.
func TestGoldenProbesNowNonEmpty(t *testing.T) {
	isolateCompletionEnv(t)
	for _, tc := range []struct {
		name  string
		words []string
	}{
		{"agents sync --agent", []string{"agents", "sync", "--agent", ""}},
		{"ask --agent codex", []string{"agents", "ask", "--agent", "codex", ""}},
		{"vault set", []string{"vault", "set", ""}},
		{"models --pin", []string{"models", "--pin", ""}},
		{"configure", []string{"configure", ""}},
		{"tailscale --exit-node", []string{"tailscale", "--exit-node", ""}},
		{"ask --agent=", []string{"agents", "ask", "--agent="}},
	} {
		if got := candidates(tc.words...); len(got) == 0 {
			t.Errorf("%s = %v, want at least one candidate", tc.name, got)
		}
	}

	// CachedMachineNames never calls the network, so a written cache is enough.
	tailscale.WriteMachinesCache([]string{"fixture-host"})
	if got := candidates("network", "remote", "--host", ""); !slices.Equal(got, []string{"fixture-host"}) {
		t.Errorf("dispatch --host = %v, want [fixture-host]", got)
	}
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

func TestClaudeCompletionOffersCatalog(t *testing.T) {
	if got := candidates("claude", "cat"); !slices.Contains(got, "catalog") {
		t.Errorf("Candidates([claude cat]) = %v, want catalog", got)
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

// TestMemoryUpdateSpecHasNoRepoFlag: update takes no --repo, so the spec must not advertise one.
func TestMemoryUpdateSpecHasNoRepoFlag(t *testing.T) {
	node := specTree()["memory"].Sub["update"]
	if node == nil {
		t.Fatal("memory update: no sub-node in specTree()")
	}
	for _, f := range node.Flags {
		if f.Name == "repo" {
			t.Errorf("memory update: specTree() flags = %v, must not advertise --repo", node.Flags)
		}
	}
}

func TestRunDoesNotDispatchArgvZero(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return Run([]string{"codex"}) })
	if code != 0 || stderr != "" {
		t.Fatalf("Run exit = %d, stderr = %q, want 0 and no error", code, stderr)
	}
	if want := captureUsage(t); stdout != want {
		t.Errorf("Run with argv[0]=codex output = %q, want usage %q", stdout, want)
	}
}

func TestRunHelpReportsWriteFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	closed, err := os.CreateTemp(t.TempDir(), "closed-stdout")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"", "help", "-h", "--help"} {
		t.Run("argument="+arg, func(t *testing.T) {
			argv := []string{"claude-code"}
			if arg != "" {
				argv = append(argv, arg)
			}
			code, _, stderr := hosttest.CaptureOutput(t, func() int {
				stdout := os.Stdout
				os.Stdout = closed
				defer func() { os.Stdout = stdout }()
				return Run(argv)
			})
			if code != 1 {
				t.Errorf("Run(%q) exit = %d, want 1 for failed help write", argv, code)
			}
			if !strings.Contains(stderr, "claude-code: write help:") || !strings.Contains(stderr, os.ErrClosed.Error()) {
				t.Errorf("stderr = %q, want help write diagnostic naming the closed file error", stderr)
			}
		})
	}
}

func TestHiddenClaudeVerbDispatchesButIsAbsentFromUsage(t *testing.T) {
	cliScratch(t)
	bin := pathstest.FakeNativeClaude(t, "exit 99")
	c := lookup("claude")
	if c == nil || !c.hidden {
		t.Fatal("claude must be a registered hidden command")
	}
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int {
		return Run([]string{"claude-code", "claude", "--profile", "ultra", "--print-env"})
	})
	if code != 0 || stderr != "" {
		t.Fatalf("claude --print-env exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "binary   "+bin+"\n") {
		t.Errorf("claude --print-env did not resolve the vendor binary:\n%s", stdout)
	}
	code, stdout, stderr = hosttest.CaptureOutput(t, func() int { return Run([]string{"claude-code", "help"}) })
	if code != 0 || stderr != "" {
		t.Fatalf("help exit = %d, stderr = %q", code, stderr)
	}
	checkClaudeHiddenFromUsage(t, stdout)
}

func checkClaudeHiddenFromUsage(t *testing.T, stdout string) {
	t.Helper()
	for line := range strings.SplitSeq(stdout, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "claude" {
			t.Errorf("usage advertises hidden claude verb: %q", line)
		}
	}
}

// TestMenuRowsFit: every group is present, every verb name is unique and every row has a summary.
func TestMenuRowsFit(t *testing.T) {
	want := map[string]bool{groupProviders: false, groupAgents: false, groupAuth: false, groupSession: false, groupDiagnostics: false, groupSettings: false}
	names := map[string]bool{}
	for _, c := range commands() {
		if names[c.name] {
			t.Errorf("%s: declared twice", c.name)
		}
		names[c.name] = true
		if strings.TrimSpace(c.summary) == "" {
			t.Errorf("%s: empty summary", c.name)
		}
		if !c.hidden {
			if _, ok := want[c.group]; !ok {
				t.Errorf("%s: unknown group %q", c.name, c.group)
			}
			want[c.group] = true
		}
	}
	for g, seen := range want {
		if !seen {
			t.Errorf("group %s has no rows", g)
		}
	}
}

// Retired verbs stay unknown: no dispatch, menu row or completion.
func TestOldVerbsAreUnknownCommands(t *testing.T) {
	vaulttest.UseFreshKey(t)
	for _, old := range []string{"web", "mcp", "generate", "vscode", "settings", "statusline", "route",
		"router", "secrets", "providers", "token", "config", "use", "switch"} {
		if lookup(old) != nil {
			t.Errorf("lookup(%q) still resolves", old)
		}
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return Run([]string{"claude-code", old}) })
		if code != 2 || !strings.Contains(stderr, fmt.Sprintf("unknown command %q", old)) {
			t.Errorf("%s: exit %d, stderr %q, want exit 2 unknown command", old, code, stderr)
		}
	}
	for prefix, retired := range map[string]string{"us": "use", "tok": "token"} {
		if got := candidates(prefix); slices.Contains(got, retired) {
			t.Errorf("completing %q offers retired %q: %v", prefix, retired, got)
		}
	}
}

// Removed commands cannot dispatch; worktree remains the home for PR operations.
func TestRemovedSmallCutCommands(t *testing.T) {
	vaulttest.UseFreshKey(t)
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"scm"}, "worktree -h"},
		{[]string{"test", "ramdisk"}, `unknown command "test"`},
	} {
		code, _, stderr := hosttest.CaptureOutput(t, func() int { return Run(append([]string{"claude-code"}, tc.args...)) })
		if code != 2 || !strings.Contains(stderr, tc.message) {
			t.Errorf("Run(%v) = %d, stderr %q; want 2 and %q", tc.args, code, stderr, tc.message)
		}
	}
	for _, verb := range []string{"scm", "test"} {
		if lookup(verb) != nil {
			t.Errorf("removed verb %q resolves", verb)
		}
	}
	if lookup("worktree") == nil || specTree()["worktree"].Sub["pr"] == nil {
		t.Error("worktree pr must remain available")
	}
}

var helpFormatRow = regexp.MustCompile(`^  (\S(?:.*?\S)?) {2,}(\S.*)$`)
var helpFormatFlag = regexp.MustCompile(`^(?:-[A-Za-z0-9], )?(?:-[A-Za-z0-9]|--[A-Za-z0-9][A-Za-z0-9_-]+)(?: \S+)?$`)

func TestHelpFormat(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	hidden := []string{
		"agents", "models", "review", "hook",
		"help-svg", "clip", "completion", "plan",
	}
	var verbs []string
	for _, c := range commands() {
		if !c.hidden {
			verbs = append(verbs, c.name)
		}
	}
	verbs = append(verbs, hidden...)
	for _, verb := range verbs {
		t.Run(verb, func(t *testing.T) {
			checkHelpFormat(t, []string{verb}, nil)
		})
	}
}

func TestTopLevelCommandRowsSingleWordSingleLine(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	vaulttest.UseFreshKey(t)
	t.Setenv("HOME", t.TempDir())
	for _, c := range commands() {
		t.Run(c.name, func(t *testing.T) {
			if c.sideEffectHelp {
				t.Skip("external CLI launcher or wl-paste proxy: -h is forwarded, not a help page")
			}
			code, text := helpPageText(t, []string{c.name})
			if code != 0 {
				t.Fatalf("%s -h: exit %d", c.name, code)
			}
			checkCommandRows(t, text)
		})
	}
}

// checkCommandRows: every COMMANDS label is one bare word and every row fits one line of <=80 columns.
func checkCommandRows(t *testing.T, text string) {
	t.Helper()
	inCommands := false
	label, row := "", ""
	for line := range strings.SplitSeq(text, "\n") {
		if line == "COMMANDS" {
			inCommands = true
			continue
		}
		if line == "" || !strings.HasPrefix(line, "  ") {
			inCommands = false
			continue
		}
		if !inCommands {
			continue
		}
		match := helpFormatRow.FindStringSubmatch(line)
		if strings.HasPrefix(line, "   ") {
			t.Errorf("label %q row %q has continuation %q", label, row, line)
			continue
		}
		if match == nil {
			t.Errorf("malformed COMMANDS row %q", line)
			continue
		}
		label, row = match[1], line
		checkCommandLabel(t, label, row)
	}
}

func checkCommandLabel(t *testing.T, label, row string) {
	t.Helper()
	if len(strings.Fields(label)) != 1 || strings.ContainsAny(label, "[<") {
		t.Errorf("COMMANDS label %q must be one bare word; row %q", label, row)
	}
	if width := termWidth(row); width > 80 {
		t.Errorf("COMMANDS label %q row %q has %d columns, want <=80", label, row, width)
	}
}

func checkHelpFormat(t *testing.T, path []string, parents []string) {
	t.Helper()
	code, text := helpPageText(t, path)
	if code != 0 {
		t.Errorf("claude-code %s -h: exit %d, want 0:\n%s", strings.Join(path, " "), code, text)
	}
	checkCommandRows(t, text)
	checkHelpHeader(t, text)
	subs, rows := checkHelpRows(t, text)
	if rows == 0 && !helpAllowsNoRows(path) {
		t.Errorf("help has no rows under COMMANDS or FLAGS:\n%s", text)
	}
	// Parent-page help is intentional for some flagless actions; `anthropic science` forwards -h to claude-science.
	if slices.Contains(parents, text) || path[0] == "hook" || path[0] == "anthropic" {
		return
	}
	if len(path) >= 8 && len(subs) > 0 {
		t.Fatal("help command nesting exceeds eight levels")
	}
	for _, sub := range subs {
		t.Run(sub, func(t *testing.T) {
			checkHelpFormat(t, append(append([]string{}, path...), sub), append(parents, text))
		})
	}
}

func checkHelpHeader(t *testing.T, text string) {
	t.Helper()
	first := ""
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) != "" {
			first = line
			break
		}
	}
	if !strings.HasPrefix(first, "usage: claude-code") {
		t.Errorf("first non-empty line must start with usage: claude-code:\n%s", text)
	}
	if strings.Contains(text, "Usage of") {
		t.Errorf("legacy Usage of header:\n%s", text)
	}
}

type helpRowChecks struct {
	subs                    []string
	seenCommands, seenFlags map[string]bool
}

func checkHelpRows(t *testing.T, text string) ([]string, int) {
	t.Helper()
	checks := helpRowChecks{seenCommands: map[string]bool{}, seenFlags: map[string]bool{}}
	section, rows := "", 0
	for line := range strings.SplitSeq(text, "\n") {
		if n := termWidth(line); n > 80 {
			t.Errorf("line has %d columns (tabs expanded), want <=80: %q", n, line)
		}
		if line == "COMMANDS" || line == "FLAGS" {
			section = line
			continue
		}
		if line == "" || !strings.HasPrefix(line, "  ") {
			section = ""
			continue
		}
		if section == "" || strings.HasPrefix(line, "   ") {
			continue
		}
		match := helpFormatRow.FindStringSubmatch(line)
		if match == nil {
			t.Errorf("malformed %s row: %q", section, line)
			continue
		}
		rows++
		checks.checkRow(t, section, match[1])
	}
	return checks.subs, rows
}

func (checks *helpRowChecks) checkRow(t *testing.T, section, label string) {
	t.Helper()
	word := strings.Fields(label)[0]
	switch section {
	case "COMMANDS":
		if checks.seenCommands[word] {
			t.Errorf("duplicate command row %q", word)
			return
		}
		checks.seenCommands[word] = true
		checks.subs = append(checks.subs, word)
	case "FLAGS":
		if !helpFormatFlag.MatchString(label) {
			t.Errorf("malformed flag label: %q", label)
		}
		// Run does not expose its FlagSet; validate generated rows for shape and uniqueness.
		if checks.seenFlags[word] {
			t.Errorf("duplicate flag row %q", word)
		}
		checks.seenFlags[word] = true
	}
}

func helpAllowsNoRows(path []string) bool {
	flagless := map[string]bool{
		"hook": true, "clip": true, "configure history diff": true,
		"failures done": true, "memory init": true,
		"opencode catalog remove": true, "opencode catalog reset": true,
		"databricks open-url": true, "doctor scan": true,
	}
	if len(path) == 2 && slices.Contains([]string{"copilot", "codex", "gemini", "opencode"}, path[0]) &&
		slices.Contains([]string{"catalog", "models"}, path[1]) {
		return true
	}
	return flagless[strings.Join(path, " ")]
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

func renderHelpPage(page helptext.Page) string {
	var out bytes.Buffer
	page.Fprint(&out)
	return out.String()
}

// termWidth is a line's display width with tabs expanded to 8-column stops.
func termWidth(l string) int {
	w := 0
	for _, r := range l {
		if r == '\t' {
			w += 8 - w%8
		} else {
			w++
		}
	}
	return w
}

func TestCompletionAgentsAskWaves(t *testing.T) {
	got := candidates("agents", "ask", "--")
	for _, name := range []string{"waves", "wave", "dry-run", "status", "fresh", "gate", "provider", "profile", "profiles"} {
		if !slices.Contains(got, "--"+name) {
			t.Errorf("ask completions lack --%s: %v", name, got)
		}
	}
	if slices.Contains(candidates("agents", ""), "dispatch") {
		t.Fatal("dispatch is retired: no verb")
	}
}

// Every -h page lists its COMMANDS rows A-Z: the renderer sorts, so a verb added later cannot land out of order.
func TestHelpCommandsAreAlphabetical(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	vaulttest.UseFreshKey(t)
	t.Setenv("HOME", t.TempDir())
	queue := helpRootPages()
	seen := map[string]bool{}
	for len(queue) > 0 {
		path, parent := queue[0].path, queue[0].parent
		queue = queue[1:]
		key := strings.Join(path, " ")
		if seen[key] {
			continue
		}
		seen[key] = true
		_, text := helpPageText(t, path)
		if text == parent {
			continue
		}
		words := commandWords(text)
		if !slices.IsSorted(words) {
			t.Errorf("%s -h: COMMANDS not alphabetical: %v", key, words)
		}
		if path[0] == "hook" || path[0] == "anthropic" { // hook -h runs modules; anthropic science forwards -h
			continue
		}
		for _, w := range words {
			queue = append(queue, helpPage{path: append(slices.Clone(path), w), parent: text})
		}
	}
}

// helpPage is a help path to render; parent is the parent page's text, since a flagless action re-prints it.
type helpPage struct {
	path   []string
	parent string
}

// helpRootPages is every visible command's completion-spec path, unparented.
func helpRootPages() []helpPage {
	var queue []helpPage
	for _, c := range commands() {
		if !c.hidden && !c.sideEffectHelp {
			for _, p := range specPaths([]string{c.name}, specTree()[c.name]) {
				queue = append(queue, helpPage{path: p})
			}
		}
	}
	return queue
}

// specPaths is path and every completion-spec sub-path under node.
func specPaths(path []string, node *helptext.Node) [][]string {
	out := [][]string{path}
	if node == nil || path[0] == "hook" || path[0] == "anthropic" {
		return out
	}
	for word, sub := range node.Sub {
		out = append(out, specPaths(append(slices.Clone(path), word), sub)...)
	}
	return out
}

// commandWords is the first word of each row under the page's COMMANDS head, in printed order.
func commandWords(text string) []string {
	var words []string
	in := false
	for line := range strings.SplitSeq(text, "\n") {
		switch {
		case line == "COMMANDS":
			in = true
		case !strings.HasPrefix(line, "  "):
			in = false
		case in && !strings.HasPrefix(line, "   "):
			if m := helpFormatRow.FindStringSubmatch(line); m != nil {
				words = append(words, strings.Fields(m[1])[0])
			}
		}
	}
	return words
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
