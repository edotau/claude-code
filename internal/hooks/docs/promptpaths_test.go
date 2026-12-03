package docs

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func scanWinPaths(text string) []string {
	var out []string
	for _, tok := range scanWinTokens(text) {
		out = append(out, tok.trimmed)
	}
	return out
}

func TestDescribeRejectsSpecialFiles(t *testing.T) {
	if _, _, _, ok := describe(os.DevNull); ok {
		t.Fatal("null device reported as a regular attachment")
	}
}

// collectReports runs collectScanned over prompt with res, matching ResolvePaths's foreign-first scan order.
func collectReports(prompt string, res *paths.Resolver) []pathReport {
	win := scanWinTokens(prompt)
	var posix []pathToken
	if len(win) == 0 {
		posix = scanPosixTokens(prompt)
	}
	return collectScanned(prompt, win, posix, res)
}

// promptPathFeedback runs the hook core with res injected, so tests do not depend on the host's mounts.
func promptPathFeedback(r io.Reader, stdout io.Writer, res *paths.Resolver) int {
	orig := defaultResolver
	defaultResolver = func() *paths.Resolver { return res }
	defer func() { defaultResolver = orig }()
	in := core.ParseInput(r)
	return core.Emit(in.Agent(), "UserPromptSubmit", ResolvePaths(in), stdout, io.Discard)
}

func TestScanWinPaths(t *testing.T) {
	// Quoted-with-spaces must be captured whole (not split by the bareword regex).
	got := scanWinPaths(`look at C:\Users\x\a.png and "C:\Users\x b\c.png" plus D:/tmp/d.png`)
	want := map[string]bool{
		`C:\Users\x b\c.png`: true, // quoted first
		`C:\Users\x\a.png`:   true,
		`D:/tmp/d.png`:       true,
	}
	if len(got) != len(want) {
		t.Fatalf("scanWinPaths returned %d paths, want %d: %v", len(got), len(want), got)
	}
	for _, p := range got {
		if !want[p] {
			t.Errorf("unexpected path %q", p)
		}
	}
}

// A resolved path must come back as a systemMessage and an image be described: additive context is model-only.
func TestPathResolverEmitsUserVisibleFeedback(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "shot.png")
	writePNG(t, img, 640, 480)

	var out bytes.Buffer
	in := strings.NewReader(`{"prompt":"look at ` + img + `"}`)
	if code := promptPathFeedback(in, &out, paths.NewResolver(nil)); code != core.ExitProceed {
		t.Fatalf("exit = %d, want ExitProceed", code)
	}
	var got struct {
		SystemMessage      string `json:"systemMessage"`
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output is not valid hook JSON: %v\n%s", err, out.String())
	}
	if got.SystemMessage == "" {
		t.Fatal("no systemMessage — the user still gets no feedback")
	}
	for _, want := range []string{"shot.png", "640", "480", "PNG"} {
		if !strings.Contains(got.SystemMessage, want) {
			t.Errorf("systemMessage missing %q:\n%s", want, got.SystemMessage)
		}
	}
	if !strings.Contains(got.HookSpecificOutput.AdditionalContext, img) {
		t.Errorf("additionalContext missing the image path:\n%s", got.HookSpecificOutput.AdditionalContext)
	}
}

// Off WSL with no image and no Windows path, the hook stays silent — no stray banner on every prompt.
func TestPromptPathFeedbackSilentWhenNothingToReport(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(`{"prompt":"just prose about a png in the abstract"}`)
	promptPathFeedback(in, &out, paths.NewResolver(nil))
	if out.Len() != 0 {
		t.Errorf("expected silence, got:\n%s", out.String())
	}
}

// writePNG writes a real PNG of the given size so DecodeConfig reads true dimensions.
func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
}

// A POSIX path inside a foreign token (~/etc/hostname) must not be reported as /etc/hostname.
func TestPromptPathsIgnorePosixInsideForeignToken(t *testing.T) {
	if _, err := os.Stat("/etc/hostname"); err != nil {
		t.Skip("needs /etc/hostname")
	}
	res := &paths.Resolver{Home: t.TempDir()}
	for _, prompt := range []string{"read ~/etc/hostname", `read "~/etc/hostname"`, "read file://nohost/etc/hostname"} {
		if reps := collectReports(prompt, res); len(reps) != 0 {
			t.Errorf("%q leaked %+v", prompt, reps)
		}
	}
}

// host:/path must be recognized whole, not read as the drive path "s:/path".
func TestPromptPathsHostPathNotDrive(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "d", "a.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := &paths.Resolver{Mounts: []paths.Mount{
		{Point: dir, Kind: paths.KindNFS, Host: "nas", RemotePath: "/export/data"}}}
	var out bytes.Buffer
	promptPathFeedback(strings.NewReader(`{"prompt":"open nas:/export/data/d/a.txt now"}`), &out, res)
	if !strings.Contains(out.String(), f) {
		t.Errorf("host:/path not resolved to %s:\n%s", f, out.String())
	}
}

// Prose punctuation after an unquoted foreign token is not part of the path.
func TestScanWinPathsTrimsTrailingPunctuation(t *testing.T) {
	got := scanWinPaths("see file:///etc/hostname. and (C:\\a\\b.txt), ok")
	want := []string{"file:///etc/hostname", `C:\a\b.txt`}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("scanWinPaths = %q, want %q", got, want)
	}
}

// A markdown backtick closing an inline-code path is not part of the path.
func TestScanWinPathsStopsAtBacktick(t *testing.T) {
	got := scanWinPaths("read `file:///etc/hostname` now")
	if len(got) != 1 || got[0] != "file:///etc/hostname" {
		t.Errorf("scanWinPaths = %q, want [file:///etc/hostname]", got)
	}
}

// A trailing "!" or ")" belongs to the filename only when that file exists; a plain sibling is reported separately.
func TestCollectReportsPunctuatedFilenames(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		text  func(d string) string
		want  []string
	}{
		{"bang name", []string{"report (1)", "wow!"}, func(d string) string { return "read " + d + "/wow! now" }, []string{"wow!"}},
		{"paren wrapped", []string{"report (1)", "wow!"}, func(d string) string { return "see (" + d + "/wow!)" }, []string{"wow!"}},
		{"both siblings", []string{"wow!", "wow"}, func(d string) string { return d + "/wow! " + d + "/wow" }, []string{"wow!", "wow"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range c.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			reps := collectReports(c.text(dir), &paths.Resolver{})
			if len(reps) != len(c.want) {
				t.Fatalf("reps = %+v, want %v", reps, c.want)
			}
			for i, w := range c.want {
				if filepath.Base(reps[i].path) != w {
					t.Errorf("reps[%d] = %q, want %q", i, reps[i].path, w)
				}
			}
		})
	}
}

func stubBridge(t *testing.T, ready bool, fetch func(string) (string, error)) {
	t.Helper()
	oReady, oFetch := bridgeReady, fetchClient
	bridgeReady = func() bool { return ready }
	fetchClient = fetch
	t.Cleanup(func() { bridgeReady, fetchClient = oReady, oFetch })
}

// A /Users path that exists only on the SSH client is fetched over the bridge in every form a Mac Terminal drops it.
func TestCollectReportsFetchesClientOnlyPath(t *testing.T) {
	const mac = "/Users/me/Downloads/My File.zip"
	local := filepath.Join(t.TempDir(), "My File.zip")
	if err := os.WriteFile(local, []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	forms := map[string]string{
		"double quoted": `see "` + mac + `" now`,
		"single quoted": `see '` + mac + `' now`,
		"escaped space": `see /Users/me/Downloads/My\ File.zip now`,
	}
	for name, prompt := range forms {
		t.Run(name, func(t *testing.T) {
			var asked []string
			stubBridge(t, true, func(p string) (string, error) { asked = append(asked, p); return local, nil })
			reps := collectReports(prompt, &paths.Resolver{})
			if len(reps) != 1 || reps[0].win != mac || reps[0].path != local || reps[0].err != "" {
				t.Fatalf("reps = %+v, want one %s -> %s", reps, mac, local)
			}
			if len(asked) != 1 || asked[0] != mac {
				t.Errorf("fetched %v, want [%s]", asked, mac)
			}
			if got := modelContext(reps); !strings.Contains(got, mac) || !strings.Contains(got, local) {
				t.Errorf("modelContext = %q, want both paths", got)
			}
		})
	}
}

func TestCollectReportsClientFetchFailureAndGates(t *testing.T) {
	failing := func(string) (string, error) { return "", os.ErrPermission }
	stubBridge(t, true, failing)
	reps := collectReports(`open /Users/me/a.png`, &paths.Resolver{})
	if len(reps) != 1 || !strings.Contains(reps[0].err, "permission") {
		t.Fatalf("reps = %+v, want one error report", reps)
	}
	if msg := feedbackMessage(reps); !strings.Contains(msg, "not fetched") || !strings.Contains(msg, "permission") {
		t.Errorf("feedback = %q, want a not-fetched line naming the error", msg)
	}
	calls := 0
	counting := func(string) (string, error) { calls++; return "", os.ErrPermission }
	stubBridge(t, false, counting)
	if reps := collectReports(`open /Users/me/a.png`, &paths.Resolver{}); len(reps) != 0 || calls != 0 {
		t.Errorf("bridge down: reps=%+v calls=%d, want none", reps, calls)
	}
	stubBridge(t, true, counting)
	if reps := collectReports(`open /home/nobody/a.png`, &paths.Resolver{}); len(reps) != 0 || calls != 0 {
		t.Errorf("non-Mac prefix: reps=%+v calls=%d, want none", reps, calls)
	}
}

// TestResolvePathsReadsMountsOnlyForPathTokens: only a foreign-form or // token builds the mount-table resolver.
func TestResolvePathsReadsMountsOnlyForPathTokens(t *testing.T) {
	calls := 0
	orig := defaultResolver
	defaultResolver = func() *paths.Resolver { calls++; return paths.NewResolver(nil) }
	t.Cleanup(func() { defaultResolver = orig })
	if res := ResolvePaths(&core.Input{Prompt: "just prose, no path at all"}); res.Context != "" || calls != 0 {
		t.Fatalf("path-free prompt: context=%q resolver calls=%d, want none", res.Context, calls)
	}
	f := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(f, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := ResolvePaths(&core.Input{Prompt: "read " + f + "."})
	if calls != 0 || res.Context != "" || !strings.Contains(res.SystemMessage, "notes.md — 6 B") {
		t.Fatalf("path prompt: calls=%d context=%q message=%q, want no context", calls, res.Context, res.SystemMessage)
	}
}

// A hand-back naming an existing path is not a human prompt: no path note.
func TestResolvePathsSkipsAutomatedDelivery(t *testing.T) {
	f := filepath.Join(t.TempDir(), "notes.md")
	if err := os.WriteFile(f, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg := "<task-notification>\n<summary>wrote " + f + " ok</summary>\n</task-notification>"
	if res := ResolvePaths(&core.Input{Prompt: msg}); res.SystemMessage != "" || res.Context != "" {
		t.Errorf("notification must be silent, got %+v", res)
	}
	if res := ResolvePaths(&core.Input{Prompt: msg + "\nread " + f}); res.SystemMessage == "" {
		t.Error("typed text beside it must still resolve paths")
	}
}

// wholeTextTokens is the old scanTokens, both patterns over the whole text: the reference for fieldMatches.
func wholeTextTokens(text string, s tokenScan) []pathToken {
	seen := map[string]bool{}
	var out []pathToken
	add := func(raw, p string) {
		if p != "" && !seen[raw] {
			seen[raw] = true
			out = append(out, pathToken{raw, p})
		}
	}
	quoted := s.quoted()
	blanked := quoted.ReplaceAllStringFunc(text, func(m string) string {
		q := strings.Join(quoted.FindStringSubmatch(m)[1:], "")
		add(q, q)
		return strings.Repeat(" ", len(m))
	})
	for _, sub := range s.bare().FindAllStringSubmatch(blanked, -1) {
		m := sub[len(sub)-1]
		add(m, strings.TrimRight(m, s.trim))
	}
	return out
}

// FuzzScanTokensMatchWholeText holds the per-field scan to the whole-text regexp scan for both token families.
func FuzzScanTokensMatchWholeText(f *testing.F) {
	for _, seed := range []string{
		"", "/a", " /a", "x/a /b", `a\ /b\ c d`, "\t/x\n/y\r/z\f/w", `"/q a" '/r b'`, `C:\x y`, `\\srv\s`,
		"file:///p", "~/a ~u/b", "u@h:/p", "https://h.io/a/b", "é/a ü:/b", "\xff/a \xe2\x82 /b", `"C:\a b" x`,
		"/a,/b;(/c) [/d] {/e}", "a\\ /b", `x\ y/z`, "..//.~/a _/b ./c", "path:/x", "ab:/x:/y", `"/a\n/b"`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		for name, s := range map[string]tokenScan{"posix": posixScan, "win": winScan} {
			if got, want := scanTokens(text, s), wholeTextTokens(text, s); !slices.Equal(got, want) {
				t.Errorf("%s %q: fields %q; whole text %q", name, text, got, want)
			}
		}
	})
}

// BenchmarkResolvePaths holds fixed: no path exists on disk, so the cost is the scan; pastelog is a 20 KB pasted log.
func BenchmarkResolvePaths(b *testing.B) {
	log := strings.Repeat("2026-11-28 build ok: compiled /nonexistent/x/internal/foo.go in 3ms see https://example.com/a/b\n", 200)
	for _, c := range []struct{ name, prompt string }{
		{"plain", "please fix the bug in the parser and rerun the tests"},
		{"url", "see https://github.com/edotau/claude-code/pull/12 for context"},
		{"path", "look at /nonexistent/hp-safety/go.mod please"},
		{"notification", "<task-notification>\n" + log + "</task-notification>"},
		{"pastelog", "why does this fail?\n" + log},
	} {
		b.Run(c.name, func(b *testing.B) {
			in := &core.Input{Prompt: c.prompt}
			b.ReportAllocs()
			for b.Loop() {
				ResolvePaths(in)
			}
		})
	}
}
