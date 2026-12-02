// Package hosttest gives every test binary the same host: no agent CLIs on PATH, no inherited credentials,
// and HOME/XDG/CLAUDE_CONFIG_DIR in a throwaway dir. Imports stdlib (plus x/sys/unix in the pty and copytree files),
// so any package's tests may use it.
package hosttest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// scrubPrefixes name the inherited env a test must never see: agent credentials, routing pins, and host markers.
var scrubPrefixes = []string{
	"CLAUDE", "HARNESS_", "ANTHROPIC_", "OPENAI_", "AZURE_OPENAI_", "DATABRICKS_", "GEMINI_", "GOOGLE_", "COPILOT_",
	"CODEX_", "OPENCODE_", "TAVILY_", "GH_", "GITHUB_", "WSL", "TMUX", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
	"AGENT_ERROR_FALLBACK", "COWORKER_OVERLAY", "CODEMODE", "RTK_",
}

// Tools are the host tools the suite shells out to; agent CLIs, tmux, tailscale and launchctl are deliberately absent.
var Tools = []string{
	"sh", "bash", "env", "cat", "cp", "mv", "rm", "mkdir", "ln", "ls", "chmod", "touch", "true", "false", "sleep",
	"echo", "printf", "test", "head", "tail", "grep", "sed", "awk", "sort", "tr", "wc", "dirname", "basename",
	"readlink", "uname", "id", "date", "tee", "xargs", "find", "diff", "stat", "mktemp", "kill", "ps", "lsof", "pwd",
	"base64", "cut", "uniq", "rmdir", "realpath", "expr", "seq", "timeout", "tar", "gzip", "make", "git", "go", "gofmt", "cc", "gcc", "as", "ld", "clang", "node", "python3",
}

const activeEnv = "HOSTTEST_ACTIVE"

// Main runs m in the hermetic host and returns its exit code: os.Exit(hosttest.Main(m)).
func Main(m *testing.M) int {
	cleanup := Setup()
	code := m.Run()
	cleanup()
	return code
}

// Setup applies the hermetic host and returns the func that removes its temp dir; call it before m.Run.
func Setup() (cleanup func()) {
	if os.Getenv(activeEnv) != "" { // a re-exec'd test helper inherits its parent's host, including per-test overrides
		return func() {}
	}
	keepGo()
	root := makeRoot()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if scrubbed(name) {
			_ = os.Unsetenv(name)
		}
	}
	bin := filepath.Join(root, "bin")
	home := filepath.Join(root, "home")
	for _, d := range []string{bin, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			panic(err)
		}
	}
	setHostEnv(strings.Join(append([]string{bin}, linkTools(bin)...), string(os.PathListSeparator)), home)
	_ = os.Setenv(activeEnv, root)
	return func() { _ = os.RemoveAll(root) }
}

func makeRoot() string {
	root, err := os.MkdirTemp("", "hosttest-")
	if err != nil {
		panic(err)
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		panic(err)
	}
	return root
}

// setHostEnv points PATH, HOME, the XDG dirs, the vault key and git's config at the hermetic host.
func setHostEnv(path, home string) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	for k, v := range map[string]string{
		"PATH": path, "HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_DATA_HOME": filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME": filepath.Join(home, ".local", "state"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
		"HARNESS_VAULT_KEY": base64.StdEncoding.EncodeToString(key),
	} {
		_ = os.Setenv(k, v)
	}
	for k, v := range map[string]string{ // git skips system/global config, prompts, optional locks, fsync and auto maintenance
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0",
		"GIT_CONFIG_COUNT": "3", "GIT_CONFIG_KEY_0": "maintenance.auto", "GIT_CONFIG_VALUE_0": "false",
		"GIT_CONFIG_KEY_1": "gc.auto", "GIT_CONFIG_VALUE_1": "0",
		"GIT_CONFIG_KEY_2": "core.fsync", "GIT_CONFIG_VALUE_2": "none",
	} {
		_ = os.Setenv(k, v)
	}
}

func scrubbed(name string) bool {
	return slices.ContainsFunc(scrubPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// keepGo pins the Go toolchain locations while HOME still points at the real home, so nested `go` calls keep caches.
func keepGo() {
	home, _ := os.UserHomeDir()
	if os.Getenv("GOPATH") == "" && home != "" {
		_ = os.Setenv("GOPATH", filepath.Join(home, "go"))
	}
	if os.Getenv("GOMODCACHE") == "" {
		_ = os.Setenv("GOMODCACHE", filepath.Join(strings.Split(os.Getenv("GOPATH"), string(os.PathListSeparator))[0], "pkg", "mod"))
	}
	// A test-owned build cache on disk, not under a RAM-disk TMPDIR (it filled 0.8 GiB there); never the user's real one.
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		cacheDir = os.TempDir()
	}
	_ = os.Setenv("GOCACHE", filepath.Join(cacheDir, "claude-code-test-gocache"))
	if os.Getenv("GOROOT") == "" {
		if out, err := exec.CommandContext(context.Background(), "go", "env", "GOROOT").Output(); err == nil {
			_ = os.Setenv("GOROOT", strings.TrimSpace(string(out)))
		}
	}
}

// linkTools symlinks Tools into bin; on Windows (no unprivileged links, no .exe) it returns their real dirs for PATH.
func linkTools(bin string) []string {
	var dirs []string
	for _, t := range Tools {
		p, err := exec.LookPath(t)
		if err != nil {
			continue
		}
		if runtime.GOOS == "windows" {
			dirs = append(dirs, filepath.Dir(p))
			continue
		}
		if real, err := filepath.EvalSymlinks(p); err == nil && filepath.Base(real) == t {
			p = real
		}
		_ = os.Symlink(p, filepath.Join(bin, t))
	}
	return dirs
}

// SkipOnWindows skips the calling test on Windows; why names the unix-only dependency.
func SkipOnWindows(t testing.TB, why string) {
	if runtime.GOOS == "windows" {
		t.Helper()
		t.Skip("unix-only: " + why)
	}
}

// HermeticEnv points CLAUDE_CONFIG_DIR, HOME and XDG config/data at a fresh temp dir and clears model/key overrides.
func HermeticEnv(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("BASH_COMPLETION_USER_DIR", "")
	goTelemetryOff(t, home)
	for _, k := range []string{"CLAUDE_PROFILE", "CLAUDE_MODEL", "CLAUDE_OPUS_MODEL", "CLAUDE_SONNET_MODEL",
		"CLAUDE_HAIKU_MODEL", "CLAUDE_FABLE_MODEL", "ANTHROPIC_API_KEY", "TEST_GW_KEY"} {
		t.Setenv(k, "")
	}
}

// goTelemetryOff stops a probed `go`'s telemetry sidecar racing cleanup under home (Windows' %AppData% is outside).
func goTelemetryOff(t testing.TB, home string) {
	t.Helper()
	cfg, err := os.UserConfigDir()
	if err != nil || !strings.HasPrefix(cfg, home) {
		return
	}
	dir := filepath.Join(cfg, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// PinScratch isolates CLAUDE_CONFIG_DIR, PATH and the provider credential env so pin writes never touch the host.
func PinScratch(t testing.TB) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	for _, k := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "CLAUDE_PROFILE"} {
		t.Setenv(k, "")
	}
}

// GithubScratch is HermeticEnv plus an empty PATH and no GitHub/Copilot login, so no real gh/copilot state is read.
func GithubScratch(t testing.TB) {
	t.Helper()
	HermeticEnv(t)
	t.Setenv("PATH", t.TempDir())
	for _, k := range []string{"GEMINI_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN"} {
		t.Setenv(k, "")
	}
}

// TierHarness points HOME/CLAUDE_CONFIG_DIR at a temp config tree and neutralizes an ambient vendor env.
func TierHarness(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	harness := filepath.Join(home, ".claude")
	if err := os.MkdirAll(harness, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", harness)
	t.Setenv("HARNESS_HOOK_AGENT", "")
	return harness
}

// BashPayload is a Claude-shaped Bash hook payload for cmd.
func BashPayload(cmd string) *strings.Reader {
	b, _ := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": cmd}})
	return strings.NewReader(string(b))
}

// RTKBashIn is BashPayload's JSON with the description and timeout fields an rtk rewrite must carry over.
func RTKBashIn(cmd string) string {
	b, _ := json.Marshal(map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": cmd, "description": "d", "timeout": 120},
	})
	return string(b)
}

// fakeScript writes an executable script called name into a fresh temp dir and returns its path.
func fakeScript(t *testing.T, name, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	WriteExec(t, p, script)
	return p
}

// WriteExec writes body as an executable file at path, creating parent directories.
func WriteExec(t *testing.T, path, body string) {
	t.Helper()
	SkipOnWindows(t, "executable script fixture")
	WriteRel(t, filepath.Dir(path), filepath.Base(path), body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// SymlinkLoop makes path a self-referencing symlink: a deterministic non-ENOENT stat failure, even as root.
func SymlinkLoop(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a self-referencing symlink (ELOOP) needs unix")
	}
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("fixture stat = %v, want ELOOP", err)
	}
}

// UnsignedJWT is an unsigned three-part token whose payload is the given JSON claims.
func UnsignedJWT(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(claims)) + ".sig"
}

// CountFiles counts the files in dir whose name starts with prefix and whose trimmed content is want.
func CountFiles(dir, prefix, want string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil && strings.TrimSpace(string(b)) == want {
			n++
		}
	}
	return n
}

// FakeRTK installs a stub rtk (HARNESS_RTK_BIN) printing FAKE_RTK_OUT or "rtk <cmd>"; RTKConfigured lets Go decide.
func FakeRTK(t *testing.T, opts ...func(*testing.T)) string {
	t.Helper()
	SkipOnWindows(t, "#!/bin/sh stub")
	bin := fakeScript(t, "rtk", "#!/bin/sh\n[ \"$1\" = rewrite ] || exit 9\n"+
		"if [ -n \"$FAKE_RTK_OUT\" ]; then printf '%s' \"$FAKE_RTK_OUT\"; else printf '%s' \"rtk $3\"; fi\n"+
		"exit ${FAKE_RTK_EXIT:-0}\n")
	t.Setenv("HARNESS_RTK_BIN", bin) // paths.RTKBinaryEnv; this package imports stdlib + x/sys/unix
	for _, o := range opts {
		o(t)
	}
	return bin
}

// RTKConfigured is a FakeRTK option: it writes the harness's rtk config under HOME for the test's length.
func RTKConfigured(t *testing.T) { WriteRTKConfig(t) }

// WriteRTKConfig writes the harness's rtk config.toml under HOME, removed at cleanup; it never overwrites a file.
func WriteRTKConfig(t *testing.T) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "rtk")
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) { // mirrors paths.RTKConfig; this package is stdlib-only
		dir = filepath.Join(xdg, "rtk")
	}
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support", "rtk")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.toml")
	if _, err := os.Stat(cfg); err == nil {
		t.Fatalf("WriteRTKConfig: %s exists; point HOME at a throwaway dir first", cfg)
	}
	body := "[hooks]\nexclude_commands = [\"go vet\", \"go test -v\", \"go test -list\"]\n\n[telemetry]\nenabled = false\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(cfg) })
}

// FakeOpencode puts an `opencode` script running body first on PATH and returns a directory to use as cwd.
func FakeOpencode(t *testing.T, body string) string {
	t.Helper()
	SkipOnWindows(t, "#!/bin/sh stub")
	dir := filepath.Dir(fakeScript(t, "opencode", "#!/bin/sh\n"+body+"\n"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// FakeGo is a `go` stub first on PATH: real `go list`, passing build and vet, and a `go test` that logs cwd and args.
type FakeGo struct{ log, base string }

// GoCall is one `go test` run the stub saw.
type GoCall struct{ Cwd, Args string }

// NewFakeGo stubs go for a land from base; a `go test` once main leaves base is the head test (fails if failHead).
func NewFakeGo(t *testing.T, main, base string, failHead bool) *FakeGo {
	t.Helper()
	SkipOnWindows(t, "#!/bin/sh stub")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	f := &FakeGo{log: filepath.Join(t.TempDir(), "go-test.log"), base: base}
	fail := "0"
	if failHead {
		fail = "1"
	}
	script := "#!/bin/sh\ncase \"$1\" in\nlist) exec '" + realGo + "' \"$@\" ;;\n" +
		"test) head=$(git -C '" + main + "' rev-parse HEAD)\n" +
		"printf '%s\\t%s\\t%s\\n' \"$head\" \"$(pwd -P)\" \"$*\" >> '" + f.log + "'\n" +
		"if [ \"$head\" != '" + base + "' ] && [ " + fail + " = 1 ]; then printf 'FAIL\\texample.com/m/internal/foo\\t0.01s\\n'; exit 1; fi ;;\n" +
		"esac\nexit 0\n"
	bin := filepath.Join(t.TempDir(), "go")
	WriteExec(t, bin, script)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

// HeadCalls are the `go test` runs made after main's HEAD left the base, in order.
func (f *FakeGo) HeadCalls() (calls []GoCall) {
	raw, _ := os.ReadFile(f.log)
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if parts := strings.SplitN(line, "\t", 3); len(parts) == 3 && parts[0] != f.base {
			calls = append(calls, GoCall{Cwd: parts[1], Args: parts[2]})
		}
	}
	return calls
}

// WriteEdits writes a Claude transcript of n Edit tool calls at path.
func WriteEdits(t *testing.T, path string, n int) {
	t.Helper()
	line := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"/r/a.go"}}]}}` + "\n"
	WriteRel(t, filepath.Dir(path), filepath.Base(path), strings.Repeat(line, n))
}

// WriteUserTurns writes a Claude transcript of n user turns at path.
func WriteUserTurns(t *testing.T, path string, n int) {
	t.Helper()
	WriteRel(t, filepath.Dir(path), filepath.Base(path), strings.Repeat(`{"type":"user","message":{"content":"ship it"}}`+"\n", n))
}

// MainTB lets TestMain call testing.TB stubs: Cleanup is deferred until the caller runs Run's returned funcs.
type MainTB struct {
	testing.TB
	Cleanups []func()
}

func (m *MainTB) Helper()          {}
func (m *MainTB) Cleanup(f func()) { m.Cleanups = append(m.Cleanups, f) }

// OneDoc decodes s as exactly one JSON object, failing the test on anything else.
func OneDoc(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("not JSON: %q: %v", s, err)
	}
	if _, err := dec.Token(); err != io.EOF { // a stray closer ('}' or ']') yields a token, not EOF
		t.Fatalf("more than one JSON document: %q", s)
	}
	return m
}
