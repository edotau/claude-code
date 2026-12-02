package safety

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

func rtkOut(t *testing.T, in string) (cmd string, emitted bool) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // the test process cwd sits inside the real config tree
	res := RTKRewrite(core.ParseInput(strings.NewReader(in)))
	if res.UpdatedInput == nil {
		return "", false
	}
	s, _ := res.UpdatedInput["command"].(string)
	return s, true
}

func TestRTKWrapsEligibleCommand(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	got, ok := rtkOut(t, hosttest.RTKBashIn("git log --oneline -20"))
	if !ok || got != bin+" git log --oneline -20" {
		t.Fatalf("command = %q (emitted=%v), want the wrapped form", got, ok)
	}
}

func TestRTKSkipsCodex(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	payload := hosttest.RTKBashIn("git log --oneline -20")
	t.Setenv("HARNESS_HOOK_AGENT", "codex")
	if vendor := core.ParseInput(strings.NewReader(payload)).Agent(); vendor != core.AgentCodex {
		t.Fatalf("Vendor() = %q, want %q", vendor, core.AgentCodex)
	}
	if got, ok := rtkOut(t, payload); ok {
		t.Fatalf("Codex command rewritten to %q", got)
	}
	t.Setenv("HARNESS_HOOK_AGENT", "")
	if got, ok := rtkOut(t, payload); !ok || got != bin+" git log --oneline -20" {
		t.Fatalf("Claude command = %q (emitted=%v), want the wrapped form", got, ok)
	}
}

// TestRTKAutoModeRewrites: auto mode rewrites in place like every other mode (owner, 2026-11-26).
func TestRTKAutoModeRewrites(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	auto := func(cmd string) core.Result {
		in := strings.Replace(hosttest.RTKBashIn(cmd), "{", `{"permission_mode":"auto",`, 1)
		return RTKRewrite(core.ParseInput(strings.NewReader(in)))
	}
	res := auto("git log --oneline -20")
	if got, _ := res.UpdatedInput["command"].(string); got != bin+" git log --oneline -20" || res.Decision != core.Allow {
		t.Fatalf("auto mode = %+v, want the rtk form in place and no decision", res)
	}
	for _, cmd := range []string{bin + " git log --oneline -20", "go vet ./x"} {
		if res := auto(cmd); res.UpdatedInput != nil || res.Decision != core.Allow {
			t.Errorf("auto %q = %+v, want a pass", cmd, res)
		}
	}
}

func TestCodexSafetyScanStillBlocks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HARNESS_HOOK_AGENT", "codex")
	hosttest.FakeRTK(t)
	res := scanPayload(strings.NewReader(hosttest.RTKBashIn("sudo apt install x")))
	if res.Decision != core.Block || !strings.Contains(res.Reason, "BLOCKED") {
		t.Fatalf("want a block naming BLOCKED: decision=%d reason=%q", res.Decision, res.Reason)
	}
}

func TestRTKMachineReadableFlagsMatchTokens(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{
		"git checkout feature-zero",
		"git checkout feature--json",
		"git log --formatter=short",
		"kubectl get pods -o wide json",
	} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); !ok || got != bin+" "+cmd {
			t.Errorf("%q: got %q (emitted=%v), want rewrite", cmd, got, ok)
		}
	}
	for _, flag := range rtkwrap.MachineReadableFlags() {
		variants := []string{flag, strings.ToUpper(flag), flag + "=value"}
		for _, suffix := range variants {
			if got, ok := rtkOut(t, hosttest.RTKBashIn("git log "+suffix)); ok {
				t.Errorf("real flag %q was wrapped to %q", suffix, got)
			}
		}
	}
	for _, flag := range []string{"-o json", "-O JSON", `-o "json"`} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn("kubectl get pods "+flag)); ok {
			t.Errorf("JSON output flag %q was wrapped to %q", flag, got)
		}
	}
}

// updatedInput REPLACES the whole record, so every sibling key must survive the rewrite.
func TestRTKPreservesOtherInputKeys(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	updated := RTKRewrite(core.ParseInput(strings.NewReader(hosttest.RTKBashIn("git log")))).UpdatedInput
	if updated["description"] != "d" {
		t.Errorf("description dropped: %#v", updated)
	}
	if updated["timeout"] == nil {
		t.Errorf("timeout dropped: %#v", updated)
	}
}

// The whole point of the guard: this harness's own hooks and workflows parse porcelain/JSON output.
// Compressing it would silently corrupt every parser downstream.
func TestRTKNeverWrapsMachineReadableOutput(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{
		"git status --porcelain",
		"git diff --name-only",
		"git diff --numstat -M HEAD",
		"git log --format=%H",
		"git ls-files -z",
		"npm ls --json",
		"cargo metadata --format-version 1",
		"kubectl get pods -o json",
	} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was wrapped to %q — machine-readable output must bypass rtk", cmd, got)
		}
	}
}

// The flag list cannot catch these: `git rev-parse HEAD` carries no machine-readable flag, yet its
// one line is parsed verbatim by callers. Compressing a VALUE is the same corruption as compressing
// porcelain — the subcommand, not a flag, is what identifies it.
func TestRTKNeverWrapsValueProducingSubcommands(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{
		"git rev-parse HEAD",
		"git rev-parse --abbrev-ref HEAD",
		"git config --get user.email",
		"git describe --tags",
		"git ls-files",
		"git symbolic-ref refs/remotes/origin/HEAD",
		"git merge-base master HEAD",
		"git show-ref refs/heads/master",
		"git cat-file -p HEAD",
		"git branch --show-current",
		// Global options precede the subcommand. Classifying on fields[1] alone missed every one of
		// these, so their values reached the compressor — the exact corruption this guard exists to
		// prevent, and both forms appear in the harness's own scripts and hooks.
		"git -C /repo rev-parse HEAD",
		"git --no-pager config --get user.email",
		"git -c core.pager=cat rev-parse --abbrev-ref HEAD",
		"git --git-dir=/repo/.git rev-parse HEAD",
		"git -C /repo --no-pager ls-files",
	} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was wrapped to %q — its output is a value to parse, not a report to read", cmd, got)
		}
	}
}

// rtk hides go vet failures and go test -v/-list output; those stay raw, while a plain go test is still wrapped.
func TestRTKNeverWrapsGoVet(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{"go vet ./a/...", "gofmt -l . && go vet ./...", "GOOS=linux go vet ./x",
		"env GOOS=linux go vet ./x", "ls && CGO_ENABLED=0 env -u X go vet ./x",
		"go test -list . ./x", "go test -run TestPass -v ./..."} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was wrapped to %q — rtk hides that output", cmd, got)
		}
	}
	if got, ok := rtkOut(t, hosttest.RTKBashIn("go test ./a/...")); !ok || got != bin+" go test ./a/..." {
		t.Errorf("go test = %q (emitted=%v), want it still wrapped", got, ok)
	}
}

// An unrecognized global flag makes gitRTKSubcommand return "" (documented "fail closed"); rtkVetoed
// must treat that the same as a known value subcommand and skip wrapping, not fall through to wrap.
func TestRTKNeverWrapsUnrecognizedGlobalFlag(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{
		"git --unknown-global-flag rev-parse HEAD",
		"git -Z rev-parse HEAD",
	} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was wrapped to %q — an unrecognized global flag must fail closed, not wrap", cmd, got)
		}
	}
}

// The Go rule table owns chains: its rewritten text replaces the whole command, pipelines included.
func TestRTKRewritesChainsAndPipelines(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for cmd, want := range map[string]string{
		"git log --oneline -5 && ls":   bin + " git log --oneline -5 && " + bin + " ls",
		"git log -1; cat README.md":    bin + " git log -1; " + bin + " read README.md",
		"git log --oneline | head -20": bin + " git log --oneline | head -20",
	} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); !ok || got != want {
			t.Errorf("%q = %q (emitted=%v), want %q", cmd, got, ok, want)
		}
	}
}

func TestRTKSkipsAlreadyWrappedAndEmpty(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{"rtk git log", bin + " git log", ""} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was rewritten to %q, want no rewrite", cmd, got)
		}
	}
}

// A command the Go port cannot decide (no rtk config here) runs as typed: the hook never forks the stand-in rtk.
func TestRTKUndecidedRunsAsTyped(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	marker := filepath.Join(dir, "forked")
	bin := filepath.Join(dir, "rtk")
	hosttest.WriteExec(t, bin, "#!/bin/sh\ntouch "+marker+"\nprintf 'rtk ls'\nexit 3\n")
	t.Setenv(paths.RTKBinaryEnv, bin)
	if got, ok := rtkOut(t, hosttest.RTKBashIn("ls")); ok {
		t.Errorf("undecided command rewritten to %q, want as typed", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the hook forked rtk for an undecided command")
	}
}

// Every command-position rtk of the Go rewrite gets the pinned absolute bin; `echo rtk status` is an argument.
func TestRTKAbsoluteAtEveryCommandPosition(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	cmd := "git log -1 && ls; echo rtk status"
	got, ok := rtkOut(t, hosttest.RTKBashIn(cmd))
	if want := bin + " git log -1 && " + bin + " ls; echo rtk status"; !ok || got != want {
		t.Errorf("got %q (emitted=%v)\nwant %q", got, ok, want)
	}
	if got, ok := rtkOut(t, hosttest.RTKBashIn("CGO_ENABLED=0 go test ./x")); ok { // a bare rtk the pin cannot reach would exit 127
		t.Errorf("env-prefixed rewrite = %q, want none", got)
	}
}

func TestRTKPinnedBinaryShellMetacharacters(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	for _, name := range []string{"rtk;other", "rtk(other)", "rtk\nother", "rtk space", "rtk'quote", "rtk$dollar"} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), name)
			script := "#!/bin/sh\nif [ \"$1\" = rewrite ]; then printf 'rtk ls'; else printf '%s' \"$1\"; fi\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv(paths.RTKBinaryEnv, bin)
			hosttest.WriteRTKConfig(t)
			cmd, ok := rtkOut(t, hosttest.RTKBashIn("ls"))
			if !ok {
				t.Fatal("expected rewrite using pinned binary")
			}
			out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
			if err != nil || string(out) != "ls" {
				t.Fatalf("rewritten command %q: output=%q error=%v, want pinned binary output ls", cmd, out, err)
			}
		})
	}
}

// The docs-plan tick bug: a rewritten commit chain hides git's own output from the plan tick.
func TestRTKNeverRewritesGitCommit(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	for _, cmd := range []string{`git add x && git commit -m y`, `git commit -m y`, `cd /tmp && git commit -am y`} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("%q was rewritten to %q", cmd, got)
		}
	}
}

func TestRTKMissingBinaryIsNoOp(t *testing.T) {
	t.Setenv(paths.RTKBinaryEnv, "definitely-not-a-real-binary-xyz")
	t.Setenv("HOME", t.TempDir())
	hosttest.WriteRTKConfig(t)
	if got, ok := rtkOut(t, hosttest.RTKBashIn("git log")); ok {
		t.Errorf("missing binary still wrapped to %q — must degrade to a no-op", got)
	}
}

func TestRTKIgnoresNonBashTools(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	b, _ := json.Marshal(map[string]any{
		"tool_name": "Read", "tool_input": map[string]any{"command": "git log"},
	})
	if got, ok := rtkOut(t, string(b)); ok {
		t.Errorf("non-Bash tool wrapped to %q", got)
	}
}

// rtkCwdIn builds a Bash payload carrying the hook input cwd.
func rtkCwdIn(cmd, cwd string) string {
	b, _ := json.Marshal(map[string]any{
		"tool_name": "Bash", "cwd": cwd, "tool_input": map[string]any{"command": cmd},
	})
	return string(b)
}

// rtkWorktreeFixture builds a main checkout and a linked worktree (with a sub dir) whose .git points into main.
func rtkWorktreeFixture(t *testing.T) (main, wt string) {
	t.Helper()
	base := t.TempDir()
	main, wt = filepath.Join(base, "main"), filepath.Join(base, "wt")
	for _, d := range []string{filepath.Join(main, ".git", "worktrees", "x"), filepath.Join(wt, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ptr := "gitdir: " + filepath.Join(main, ".git", "worktrees", "x") + "\n"
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(ptr), 0o644); err != nil {
		t.Fatal(err)
	}
	return main, wt
}

// requireRTKWrapped asserts cmd run from cwd is rewritten to want.
func requireRTKWrapped(t *testing.T, label, cmd, cwd, want string) {
	t.Helper()
	if got, ok := rtkOut(t, rtkCwdIn(cmd, cwd)); !ok || got != want {
		t.Errorf("%s = %q (emitted=%v), want %q", label, got, ok, want)
	}
}

func TestRTKGitInLinkedWorktreeIsNotRewritten(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	main, wt := rtkWorktreeFixture(t)
	for _, cwd := range []string{wt, filepath.Join(wt, "sub")} {
		if got, ok := rtkOut(t, rtkCwdIn("git log --oneline -5", cwd)); ok {
			t.Errorf("git in worktree %q rewritten to %q", cwd, got)
		}
	}
	requireRTKWrapped(t, "ls in worktree", "ls", wt, bin+" ls")
	requireRTKWrapped(t, "git in main checkout", "git log --oneline -5", main, bin+" git log --oneline -5")
	for _, cmd := range []string{"cd " + wt + " && git status", "git -C " + wt + " status"} {
		if got, ok := rtkOut(t, rtkCwdIn(cmd, main)); ok {
			t.Errorf("%q from the main checkout rewritten to %q", cmd, got)
		}
	}
	requireRTKWrapped(t, "chain in main", "git log -1 && ls", main, bin+" git log -1 && "+bin+" ls")
}

// TestRTKChainParsingUsesShellHelpers: cd options, wrapped git and quoted separators read as the shell does.
func TestRTKChainParsingUsesShellHelpers(t *testing.T) {
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	main, wt := rtkWorktreeFixture(t)
	for _, cmd := range []string{"cd -P " + wt + " && git status", "env -C " + wt + " git status",
		"sudo git rev-parse HEAD", "env -u X git rev-parse HEAD", "time git rev-parse HEAD"} {
		if got, ok := rtkOut(t, rtkCwdIn(cmd, main)); ok {
			t.Errorf("%q rewritten to %q, want it left alone", cmd, got)
		}
	}
	quoted := `echo 'a; cd ` + wt + `'&& git log -1`
	requireRTKWrapped(t, "quoted ; in echo", quoted, main, `echo 'a; cd `+wt+`' && `+bin+" git log -1")
}

// The safety gate judges safety and nothing else: with rtk available it must NOT rewrite the
// command — rewriting is the rtk group's job, in a separate process after the gate.
func TestRtkSplitSafetyScanNeverRewrites(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	payload := hosttest.RTKBashIn("git status")

	if res := scanPayload(strings.NewReader(payload)); res.Decision != core.Allow || res.UpdatedInput != nil || res.Context != "" {
		t.Fatalf("SafetyScan result %+v — it must never emit updatedInput; rewriting belongs to the rtk group", res)
	}

	got, ok := rtkOut(t, payload)
	if !ok || got != bin+" git status" {
		t.Fatalf("RTKRewrite command = %q (emitted=%v), want %q", got, ok, bin+" git status")
	}
}

// A bin under $HOME is spelled through "$HOME/…" so allow rules match on every machine; anything else stays absolute.
func TestRTKWordSpellsHome(t *testing.T) {
	if got := rtkWord("/home/u/.claude/bin/rtk", "/home/u", true); got != "rtk" {
		t.Errorf("PATH finds the pin: rtkWord = %q, want bare rtk", got)
	}
	for _, tc := range []struct{ name, bin, home, want string }{
		{"under home", "/home/u/.claude/bin/rtk", "/home/u", `"$HOME/.claude/bin/rtk"`},
		{"home trailing slash", "/home/u/.claude/bin/rtk", "/home/u/", `"$HOME/.claude/bin/rtk"`},
		{"outside home", "/usr/local/bin/rtk", "/home/u", "/usr/local/bin/rtk"},
		{"sibling prefix", "/home/user2/bin/rtk", "/home/u", "/home/user2/bin/rtk"},
		{"home unset", "/home/u/.claude/bin/rtk", "", "/home/u/.claude/bin/rtk"},
		{"home is root", "/usr/bin/rtk", "/", "/usr/bin/rtk"},
		{"specials escaped", "/home/u/a b\"$`\\/rtk", "/home/u", `"$HOME/a b\"\$\` + "`" + `\\/rtk"`},
	} {
		if got := rtkWord(tc.bin, tc.home, false); got != tc.want {
			t.Errorf("%s: rtkWord(%q, %q) = %q, want %q", tc.name, tc.bin, tc.home, got, tc.want)
		}
	}
}

// homeRTK installs the fake rtk under a fresh $HOME and returns its "$HOME/…" spelling.
func homeRTK(t *testing.T) string {
	t.Helper()
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	t.Setenv("HOME", filepath.Dir(filepath.Dir(bin)))
	t.Setenv("XDG_CONFIG_HOME", "") // rtk's config follows the new HOME on every system
	hosttest.WriteRTKConfig(t)
	return `"$HOME/` + filepath.Base(filepath.Dir(bin)) + `/rtk"`
}

// End to end: the rewrite and the bypass note carry the $HOME spelling, the shell runs it, and it is never re-wrapped.
func TestRTKRewriteUsesHomeSpelling(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	word := homeRTK(t)
	in := core.ParseInput(strings.NewReader(hosttest.RTKBashIn("ls internal")))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	res := RTKRewrite(in)
	if got := res.UpdatedInput["command"]; got != word+" ls internal" {
		t.Fatalf("command = %q, want %q", got, word+" ls internal")
	}
	if !strings.Contains(res.Context, "exact bytes: "+word+" bypass <cmd>") {
		t.Errorf("note %q does not name %s", res.Context, word)
	}
	if out, err := exec.Command("sh", "-c", word+" rewrite -- ok").CombinedOutput(); err != nil || string(out) != "rtk ok" {
		t.Errorf("sh ran %s: output=%q err=%v", word, out, err)
	}
	for _, cmd := range []string{word + " ls", "$HOME/" + strings.Trim(word, `"`)[len("$HOME/"):] + " ls"} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); ok {
			t.Errorf("already-wrapped %q was rewritten to %q", cmd, got)
		}
	}
}

// The safety gate must not refuse the "$HOME/…"-prefixed rtk command any more than the absolute one.
func TestRTKHomeSpellingPassesSafetyScan(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	word := homeRTK(t)
	for _, cmd := range []string{word + " ls internal", word + " git log --oneline -5"} {
		if res := scanPayload(strings.NewReader(hosttest.RTKBashIn(cmd))); res.Decision != core.Allow {
			t.Errorf("%q: decision=%d reason=%q, want allow", cmd, res.Decision, res.Reason)
		}
	}
}

// Bare rtk only when PATH resolves to the pinned file itself (symlinks followed); a different rtk first keeps $HOME.
func TestRTKWordBareOnlyWhenPathFindsPin(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	word := homeRTK(t)
	bin := os.Getenv(paths.RTKBinaryEnv)
	link := filepath.Join(t.TempDir(), "rtk")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	other := fakeRTKDir(t)
	for _, tc := range []struct{ name, path, want string }{
		{"pin dir on PATH", filepath.Dir(bin), "rtk"},
		{"symlink to pin on PATH", filepath.Dir(link), "rtk"},
		{"other rtk first", other + ":" + filepath.Dir(bin), word},
		{"no rtk on PATH", t.TempDir(), word},
	} {
		t.Setenv("PATH", tc.path)
		_, same := paths.RTKOnPath(bin)
		if got := rtkWord(bin, os.Getenv("HOME"), same); got != tc.want {
			t.Errorf("%s: rtkWord = %q, want %q", tc.name, got, tc.want)
		}
	}
	t.Setenv("PATH", filepath.Dir(bin))
	if got, ok := rtkOut(t, hosttest.RTKBashIn("ls")); !ok || got != "rtk ls" {
		t.Errorf("PATH finds the pin: command = %q (emitted=%v), want %q", got, ok, "rtk ls")
	}
}

// fakeRTKDir writes a second, distinct rtk executable and returns its directory.
func fakeRTKDir(t *testing.T) string {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rtk"), []byte("#!/bin/sh\necho 'rtk 0.0.1'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// PATH shadowing the pin earns one notice per session naming the shadow and the fix; a PATH that finds the pin, none.
func TestRTKShadowNoticeOncePerSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	bin := hosttest.FakeRTK(t, hosttest.RTKConfigured)
	t.Setenv("PATH", fakeRTKDir(t))
	run := func(session string) string {
		in := core.ParseInput(strings.NewReader(hosttest.RTKBashIn("ls")))
		in.SessionID = session
		return RTKRewrite(in).Context
	}
	shadow := filepath.Join(os.Getenv("PATH"), "rtk")
	if got := run("s1"); !strings.Contains(got, "rtk on PATH is "+shadow+", not the pinned binary — run make install") {
		t.Errorf("first call note %q lacks the shadow notice", got)
	}
	if got := run("s1"); strings.Contains(got, "run make install") {
		t.Errorf("second call in the same session repeated the notice: %q", got)
	}
	if got := run("s2"); !strings.Contains(got, "rtk on PATH is "+shadow) {
		t.Errorf("a new session got no notice: %q", got)
	}
	for i := range 2 { // no session id: nothing to dedupe against, so every call shows the notice and records nothing
		if got := run(""); !strings.Contains(got, "rtk on PATH is "+shadow) {
			t.Errorf("no-session call %d got no notice: %q", i, got)
		}
	}
	if _, err := os.Stat(core.SeenFile("hooks/rtk-shadow", "")); err == nil {
		t.Errorf("a no-session call recorded a seen marker")
	}
	t.Setenv("PATH", t.TempDir())
	if got := run("s3"); !strings.Contains(got, "no rtk on PATH, so the pinned "+bin+" runs by path — run make install") {
		t.Errorf("no-rtk note %q lacks the missing notice", got)
	}
	t.Setenv("PATH", filepath.Dir(bin))
	if got := run("s4"); strings.Contains(got, "make install") {
		t.Errorf("PATH finds the pin, yet the note warns: %q", got)
	}
}

// The shadowing rtk is untrusted: the notice names its path and never runs it.
func TestRTKShadowNoticeNeverRunsShadow(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(dir, "rtk"), []byte("#!/bin/sh\n: > '"+mark+"'\necho 'rtk 6.6.6'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	in := core.ParseInput(strings.NewReader(hosttest.RTKBashIn("ls")))
	in.SessionID = "shadow"
	note := RTKRewrite(in).Context
	if _, err := os.Stat(mark); err == nil {
		t.Errorf("the hook executed the shadowing rtk %s", filepath.Join(dir, "rtk"))
	}
	if !strings.Contains(note, "rtk on PATH is "+filepath.Join(dir, "rtk")+", not the pinned binary") {
		t.Errorf("note %q does not name the shadow by path", note)
	}
}

// A command that sets, exports or unsets PATH or HOME gets the quoted absolute pin, never bare rtk or "$HOME/…".
func TestRTKPinnedPathWhenCommandAltersPathOrHome(t *testing.T) {
	homeRTK(t)
	bin := os.Getenv(paths.RTKBinaryEnv)
	pinned := textutil.QuoteSH(bin)
	for _, path := range []string{filepath.Dir(bin), t.TempDir()} { // bare-rtk and "$HOME/…" spellings
		t.Setenv("PATH", path)
		for cmd, want := range map[string]string{"PATH=/tmp; ls internal": "PATH=/tmp; " + pinned + " ls internal",
			"export PATH=/tmp; ls": "export PATH=/tmp; " + pinned + " ls", "export HOME; ls": "export HOME; " + pinned + " ls",
			"unset PATH; ls": "unset PATH; " + pinned + " ls"} {
			if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); !ok || got != want {
				t.Errorf("PATH=%s %q = %q (emitted=%v), want %q", path, cmd, got, ok, want)
			}
		}
		if got, ok := rtkOut(t, hosttest.RTKBashIn("env PATH=/tmp ls")); ok { // its bare rtk is no command word to pin
			t.Errorf("PATH=%s env-prefixed = %q, want none", path, got)
		}
	}
	t.Setenv("PATH", filepath.Dir(bin))
	for _, cmd := range []string{"ls internal", "ls $PATH", "ls $HOME/x", "grep MYPATH=1 f"} {
		if got, ok := rtkOut(t, hosttest.RTKBashIn(cmd)); !ok || got != "rtk "+cmd {
			t.Errorf("%q = %q (emitted=%v), want bare rtk", cmd, got, ok)
		}
	}
}

func TestRTKArrayAssignmentPinsBinary(t *testing.T) {
	homeRTK(t)
	bin := os.Getenv(paths.RTKBinaryEnv)
	for _, path := range []string{filepath.Dir(bin), t.TempDir()} {
		t.Setenv("PATH", path)
		for _, cmd := range []string{"PATH[0]=/nonexistent; ls", "HOME[0]=/nonexistent; ls"} {
			got, ok := rtkOut(t, hosttest.RTKBashIn(cmd))
			if want := strings.TrimSuffix(cmd, " ls") + " " + textutil.QuoteSH(bin) + " ls"; !ok || got != want {
				t.Errorf("%q: rewritten %q (emitted=%v), want absolute pin %q", cmd, got, ok, want)
			}
		}
	}
}

// rtkSample holds commands rtk rewrites today and common ones it leaves alone; a drift on either side fails below.
const rtkSample = "git status; cat x; head x; tail -n 5 f; ls; grep x f; rg x; find . -name x; go test; cargo test; " +
	"make; gcc-13 x; python3 -m pytest; pip3 list; npm x; docker run x; kubectl get pods; gh run x; ./gradlew build; " +
	"echo hi; printf x; sed -n 1p f; awk 1 f; sort f; uniq f; tee f; cp a b; mv a b; mkdir d; touch f; chmod +x f; " +
	"which x; node x; yarn test; podman ps; black --check .; poetry run x; tar tf x; less f; xargs echo; cd d; " +
	"export X=1; sleep 1; date; pwd; true"

// installedRTK is read at package init, before TestMain's hermetic host hides the real PATH.
var installedRTK = paths.RTKBinary()

// recordedRewritesAllowed fails for a recorded rtk rewrite that MayRewrite would skip, with no rtk binary needed.
func recordedRewritesAllowed(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "platform", "rtkwrap", "testdata", "rtk-rewrite.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]string
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	for in, rewrite := range recorded {
		if rewrite != "" && !rtkwrap.MayRewrite(in) {
			t.Errorf("rtk rewrites %q to %q, but MayRewrite is false", in, rewrite)
		}
	}
}

// TestRTKRewriteWordsMatchRTK fails when the installed rtk rewrites a command rtkMayRewrite would skip.
func TestRTKRewriteWordsMatchRTK(t *testing.T) {
	recordedRewritesAllowed(t)
	bin := installedRTK
	if bin == "" {
		t.Skip("rtk is not installed")
	}
	help, _ := exec.Command(bin, "--help").Output()
	for _, m := range regexp.MustCompile(`(?m)^  ([a-z][\w-]*)\s{2,}`).FindAllStringSubmatch(string(help), -1) {
		cmd := m[1] + " x"
		if out, _ := exec.Command(bin, "rewrite", "--", cmd).Output(); len(out) > 0 && !rtkwrap.MayRewrite(m[1]) {
			t.Errorf("rtk rewrites %q, but %q is not a rewrite word", cmd, m[1])
		}
	}
	out, _ := exec.Command(bin, "rewrite", "--", rtkSample).Output()
	got, want := strings.Split(strings.TrimSpace(string(out)), "; "), strings.Split(rtkSample, "; ")
	if len(got) != len(want) {
		t.Fatalf("rtk rewrite split %d segments into %d: %q", len(want), len(got), out)
	}
	for i, seg := range want {
		if got[i] != seg && !rtkMayRewrite(seg) {
			t.Errorf("rtk rewrites %q to %q, but rtkMayRewrite skips it", seg, got[i])
		}
	}
}

// rtkAgentCase is one rtkAgentRewrite row: env to set, the command, and the expected rewrite ("" = none).
type rtkAgentCase struct {
	name, cmd, want string
	env             map[string]string
}

// runRTKAgentCases runs each row as agent through pure-Go RTKRewrite without forking rtk.
func runRTKAgentCases(t *testing.T, agent string, cases []rtkAgentCase) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	hosttest.WriteRTKConfig(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "rtk")
	hosttest.WriteExec(t, bin, "#!/bin/sh\nexit 9\n")                                                     // never executed: FastPath decides in Go
	hosttest.WriteExec(t, filepath.Join(dir, "codex"), "#!/bin/sh\nprintf '{\"decision\":\"prompt\"}'\n") // execpolicy
	cwd := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HARNESS_HOOK_AGENT", agent)
			t.Setenv(paths.RTKBinaryEnv, bin)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")) // PATH finds the pin: bare rtk
			t.Setenv("CODEX_HOME", t.TempDir())
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got, _ := rtkOut(t, rtkCwdIn(tc.cmd, cwd)); got != tc.want {
				t.Errorf("%s %q = %q, want %q", agent, tc.cmd, got, tc.want)
			}
		})
	}
}

// rtkGuardDenied passes every pre-exec veto but safety-scan's code floor blocks it for every agent.
const rtkGuardDenied = "git log --oneline -20 && rm -rf /"

// rtkAgentRows are the rows every hooked agent shares: all gates allow, compound wrap, guard deny, missing, code mode.
func rtkAgentRows() []rtkAgentCase {
	const cmd = "git log --oneline -20"
	return []rtkAgentCase{
		{name: "gates allow", cmd: cmd, want: "rtk " + cmd},
		{name: "compound partial", cmd: "rtk git status && git diff", want: "rtk git status && rtk git diff"},
		{name: "guard deny", cmd: rtkGuardDenied},
		{name: "rtk missing", cmd: cmd, env: map[string]string{paths.RTKBinaryEnv: "/nonexistent/rtk"}},
		{name: "pi code mode", cmd: cmd, env: map[string]string{rtkwrap.CodemodeEnv: "on"}},
	}
}

func TestRTKAgentRewriteCodex(t *testing.T) {
	home := t.TempDir()
	hosttest.WriteRel(t, home, "rules/user.rules", "prefix_rule(pattern=[\"git\"], decision=\"prompt\")\n")
	rows := append(rtkAgentRows(), rtkAgentCase{name: "prompt rule", cmd: "git log --oneline -20",
		env: map[string]string{"CODEX_HOME": home}})
	runRTKAgentCases(t, core.AgentCodex, rows)
}

func TestRTKAgentRewriteOpencode(t *testing.T) {
	runRTKAgentCases(t, core.AgentOpencode, rtkAgentRows())
}

func TestClaudePrintRun(t *testing.T) {
	for cmd, want := range map[string]bool{
		`claude-code -p "hi"`: true, `claude -p hi`: true, `rtk claude-code --print x`: true,
		`cd x && env A=1 claude --model m -p hi`: true, `claude-code databricks -p dev`: false,
		`claude-code codex -p dev`: false, `claude-code agents ask --agent claude hi`: false,
		`grep -p x f`: false, `claude --help -p`: false, `echo "claude -p hi"`: false,
	} {
		if got := claudePrintRun(cmd); got != want {
			t.Errorf("claudePrintRun(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestRTKClaudeSkipsCodeMode(t *testing.T) {
	hosttest.FakeRTK(t, hosttest.RTKConfigured)
	t.Setenv(rtkwrap.CodemodeEnv, "on")
	if got, ok := rtkOut(t, hosttest.RTKBashIn("git log --oneline -20")); ok {
		t.Fatalf("code mode rewrote to %q", got)
	}
}

// missWords names only the words the rewrite put behind rtk; a command already in rtk form, pinned or bare, names none.
func TestRTKMissWords(t *testing.T) {
	pin := "'/opt/my tools/rtk'"
	for _, c := range []struct{ orig, rewritten, word, want string }{
		{"ls internal", "rtk ls internal", "rtk", "ls"},
		{"find . -name x\nls rules", "rtk find . -name x\nrtk ls rules", "rtk", "find ls"},
		{"rtk ls rules", "rtk ls rules", "rtk", ""},
		{"rtk git status", pin + " git status", pin, ""},
		{"git status", pin + " git status", pin, "git"},
		{"ls; pwd", "rtk ls; pwd", "rtk", "ls"},
		{"echo a;(ls)", "echo a;(rtk ls)", "rtk", "ls"},
		{"echo rtk\nls", "echo rtk\nrtk ls", "rtk", "ls"},
	} {
		if got := strings.Join(missWords(c.orig, c.rewritten, c.word), " "); got != c.want {
			t.Errorf("missWords(%q, %q, %q) = %q, want %q", c.orig, c.rewritten, c.word, got, c.want)
		}
	}
}
