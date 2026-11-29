package secrets

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault"

	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

const fakeSecret = "ccfake-0123456789abcdef0123456789abcdef"

func bashOutput(stdout, stderr string) *core.Input {
	return core.ParseInput(strings.NewReader(`{"tool_name":"Bash","hook_event_name":"PostToolUse","tool_response":{"stdout":` +
		quote(stdout) + `,"stderr":` + quote(stderr) + `,"interrupted":false,"isImage":false,"noOutputExpected":false}}`))
}

func quote(s string) string { return `"` + s + `"` }

// A vault value in stdout or stderr is masked at the same length, other fields stay, other calls return nothing.
func TestSecretsOutMasksVaultValues(t *testing.T) {
	redact.StubValues(t, []string{fakeSecret})
	got := Out(bashOutput("token="+fakeSecret+" ok", "err "+fakeSecret))
	if got.UpdatedToolOutput == nil {
		t.Fatal("a vault value in the output was not replaced")
	}
	stdout, _ := got.UpdatedToolOutput["stdout"].(string)
	stderr, _ := got.UpdatedToolOutput["stderr"].(string)
	if len(stdout) != len("token="+fakeSecret+" ok") || strings.Contains(stdout+stderr, fakeSecret) || !strings.HasSuffix(stdout, " ok") {
		t.Errorf("stdout %q stderr %q: want same length, value gone, rest intact", stdout, stderr)
	}
	if got.UpdatedToolOutput["interrupted"] != false || len(got.UpdatedToolOutput) != 5 {
		t.Errorf("other response fields changed: %v", got.UpdatedToolOutput)
	}
	var out bytes.Buffer
	core.Emit(core.AgentClaude, "PostToolUse", got, &out, &out)
	if !strings.Contains(out.String(), `"updatedToolOutput"`) || strings.Contains(out.String(), fakeSecret) {
		t.Errorf("rendered %q, want updatedToolOutput without the value", out.String())
	}
}

// Output with no vault value, too short to open, or with no response returns no replacement.
func TestSecretsOutLeavesCleanOutput(t *testing.T) {
	redact.StubValues(t, []string{fakeSecret})
	for name, in := range map[string]*core.Input{
		"no value":     bashOutput("hello world, nothing secret here", ""),
		"short output": bashOutput("ok", ""),
		"no response":  core.ParseInput(strings.NewReader(`{"tool_name":"Bash"}`)),
	} {
		if r := Out(in); r.UpdatedToolOutput != nil || r.Stderr != "" || r.Context != "" {
			t.Errorf("%s: returned %+v, want nothing", name, r)
		}
	}
}

// A credential shape (ghp_, tskey-) is masked at the same length with the vault loaded, not only when it is unreadable.
func TestSecretsOutMasksShapesWithVault(t *testing.T) {
	redact.StubValues(t, []string{fakeSecret})
	ghp, tskey := "gh"+"p_"+strings.Repeat("Ab1", 12), "tsk"+"ey-auth-kTEST000CNTRL-"+strings.Repeat("abcde", 6)
	shapes := Out(bashOutput("a "+ghp+" b", "c "+tskey+" d")).UpdatedToolOutput
	if o, e := shapes["stdout"].(string), shapes["stderr"].(string); len(o) != len("a "+ghp+" b") || len(e) != len("c "+tskey+" d") ||
		strings.Contains(o, ghp) || strings.Contains(e, tskey) || !strings.HasSuffix(e, " d") {
		t.Errorf("shapes with the vault loaded: stdout %q stderr %q, want both masked at the same length", o, e)
	}
}

// Only the string stream that held a value changes: a non-string stream keeps its type, an absent one stays absent.
func TestSecretsOutKeepsResponseShape(t *testing.T) {
	redact.StubValues(t, []string{fakeSecret})
	for name, stderr := range map[string]string{"object": `,"stderr":{"isImage":true}`, "array": `,"stderr":[1]`,
		"null": `,"stderr":null`, "absent": ``} {
		in := core.ParseInput(strings.NewReader(`{"tool_name":"Bash","tool_response":{"stdout":"t=` + fakeSecret + `"` + stderr + `,"n":3}}`))
		got := Out(in).UpdatedToolOutput
		orig := in.Field("tool_response").(map[string]any)
		if got == nil || strings.Contains(got["stdout"].(string), fakeSecret) {
			t.Fatalf("%s: stdout not masked: %v", name, got)
		}
		if len(got) != len(orig) || fmt.Sprint(got["stderr"]) != fmt.Sprint(orig["stderr"]) || got["n"] != orig["n"] {
			t.Errorf("%s: response %v, want %v with only stdout masked", name, got, orig)
		}
	}
}

// A vault read that stalls past the wait still masks credential shapes, with a note, before the hook budget ends.
func TestSecretsOutStalledVaultMasksShapes(t *testing.T) {
	release := make(chan struct{})
	redact.StubSource(t, func() ([]string, error) { <-release; return []string{fakeSecret}, nil })
	t.Cleanup(func() { close(release) })
	prev := VaultWait
	VaultWait = func() time.Duration { return 20 * time.Millisecond }
	t.Cleanup(func() { VaultWait = prev })
	shape := "gh" + "p_" + strings.Repeat("Zq8r", 9)
	got := Out(bashOutput("GH="+shape+" ok", ""))
	stdout, _ := got.UpdatedToolOutput["stdout"].(string)
	if strings.Contains(stdout, shape) || len(stdout) != len("GH="+shape+" ok") || got.Stderr != shapesOnlyNote {
		t.Errorf("stdout %d bytes masked=%v, stderr %q", len(stdout), !strings.Contains(stdout, shape), got.Stderr)
	}
}

// An unreadable vault sends the message on the call that sets the latch, not on the next one inside the minute.
func TestSecretsOutFallbackMessageOncePerMinute(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	redact.StubSource(t, func() ([]string, error) { return nil, vault.ErrLocked })
	first := Out(bashOutput("plain output long enough to open", ""))
	if !strings.Contains(first.SystemMessage, "could not be loaded (no key or vault locked)") || first.Stderr != shapesOnlyNote {
		t.Errorf("first call: message %q stderr %q", first.SystemMessage, first.Stderr)
	}
	if next := Out(bashOutput("plain output long enough to open", "")); next.SystemMessage != "" || next.Stderr != shapesOnlyNote {
		t.Errorf("next call: message %q stderr %q, want no message and the stderr note", next.SystemMessage, next.Stderr)
	}
}

func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	code := m.Run()
	hosttest.Cleanup()
	cleanup()
	os.Exit(code)
}

// benchBashOutput is about 200 KB of build-and-test style output, with secret appended when it is not empty.
func benchBashOutput(secret string) *core.Input {
	var b strings.Builder
	for i := 0; b.Len() < 200<<10; i++ {
		fmt.Fprintf(&b, "ok  \\tgithub.com/edotau/claude-code/internal/pkg%03d\\t0.%03ds\\tcoverage: %d.%d%% of statements\\n", i, i%1000, i%100, i%10)
	}
	return bashOutput(b.String()+secret, "")
}

// BenchmarkSecretsOut is one secrets-out call over 200 KB of Bash output, clean and holding one vault value.
func BenchmarkSecretsOut(b *testing.B) {
	vals := []string{fakeSecret}
	for i := range 30 {
		vals = append(vals, fmt.Sprintf("sk-bench-%02d-Zq8xT4mLp2Vn7Rc", i))
	}
	redact.StubValues(b, vals)
	for name, secret := range map[string]string{"clean": "", "one": "token=" + fakeSecret} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				in := benchBashOutput(secret)
				b.StartTimer()
				Out(in)
			}
		})
	}
}

// serveMask points maskSocket at a socket in a fresh 0700 dir served by h, and counts the requests it gets.
func serveMask(t *testing.T, h http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets with peer credentials")
	}
	t.Setenv("HARNESS_VAULT_KEY", "") // an env key makes ProxyMask fall back to the local path
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatal(err)
	}
	var reqs atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reqs.Add(1); h(w, r) })}
	go func() { _ = srv.Serve(ln) }()
	prev := maskSocket
	maskSocket = func() string { return sock }
	t.Cleanup(func() { _ = srv.Close(); maskSocket = prev })
	return &reqs
}

// proxyMasking is the proxy's handler over m: same bytes masked per part, hits per part.
func proxyMasking(m *redact.Matcher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lens, _ := redact.ParseCounts(r.Header.Get(redact.MaskPartsHeader))
		body, _ := io.ReadAll(r.Body)
		hits, off := make([]int, len(lens)), 0
		for i, n := range lens {
			hits[i] = m.Mask(body[off : off+n : off+n])
			off += n
		}
		w.Header().Set(redact.MaskHitsHeader, redact.JoinCounts(hits))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}
}

func outStreams(t *testing.T, res core.Result) (stdout, stderr string) {
	t.Helper()
	stdout, _ = res.UpdatedToolOutput["stdout"].(string)
	stderr, _ = res.UpdatedToolOutput["stderr"].(string)
	return stdout, stderr
}

// Both streams go to the proxy in one request; the local vault holds nothing, so only the proxy can have masked them.
func TestSecretsOutMasksBothStreamsViaProxy(t *testing.T) {
	redact.StubValues(t, nil)
	reqs := serveMask(t, proxyMasking(redact.FromValues([]string{fakeSecret})))
	res := Out(bashOutput("out="+fakeSecret, "err="+fakeSecret))
	stdout, stderr := outStreams(t, res)
	if reqs.Load() != 1 || strings.Contains(stdout, fakeSecret) || strings.Contains(stderr, fakeSecret) ||
		len(stdout) != len("out="+fakeSecret) || len(stderr) != len("err="+fakeSecret) || res.Stderr != "" || res.SystemMessage != "" {
		t.Errorf("requests %d, stdout %q, stderr %q, note %q; want one request, both masked at length, no note", reqs.Load(), stdout, stderr, res.Stderr)
	}
}

// A proxy that is absent, answers garbage or answers late leaves the local vault path the same result.
func TestSecretsOutProxyMissFallsBackToLocal(t *testing.T) {
	in := func() *core.Input { return bashOutput("out="+fakeSecret, "err="+fakeSecret) }
	redact.StubValues(t, []string{fakeSecret})
	want := Out(in())
	if o, e := outStreams(t, want); strings.Contains(o, fakeSecret) || strings.Contains(e, fakeSecret) {
		t.Fatalf("local masking baseline left the value: %q %q", o, e)
	}
	garbage := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(redact.MaskHitsHeader, "0,0") // claims nothing changed and the wrong length
		_, _ = w.Write([]byte("short"))
	}
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(10 * proxyWait):
		case <-r.Context().Done():
			return
		}
		proxyMasking(redact.FromValues([]string{fakeSecret}))(w, r)
	}
	for name, h := range map[string]http.HandlerFunc{"malformed reply": garbage, "timed-out reply": slow} {
		reqs := serveMask(t, h)
		got := Out(in())
		if reqs.Load() != 1 || !sameResult(got, want) {
			t.Errorf("%s: requests %d, result %+v; want one request then the local result %+v", name, reqs.Load(), got, want)
		}
	}
	prev := maskSocket
	maskSocket = func() string { return filepath.Join(t.TempDir(), "none.sock") }
	t.Cleanup(func() { maskSocket = prev })
	if got := Out(in()); !sameResult(got, want) {
		t.Errorf("unavailable socket: result %+v; want the local result %+v", got, want)
	}
}

func sameResult(a, b core.Result) bool {
	ao, ae := a.UpdatedToolOutput["stdout"], a.UpdatedToolOutput["stderr"]
	bo, be := b.UpdatedToolOutput["stdout"], b.UpdatedToolOutput["stderr"]
	return ao == bo && ae == be && a.Stderr == b.Stderr && a.SystemMessage == b.SystemMessage
}

// Through the proxy, only a stream that held a value changes; other fields and non-string values stay as sent.
func TestSecretsOutViaProxyKeepsOtherFields(t *testing.T) {
	redact.StubValues(t, nil)
	serveMask(t, proxyMasking(redact.FromValues([]string{fakeSecret})))
	in := core.ParseInput(strings.NewReader(`{"tool_name":"Bash","tool_response":{"stdout":"t=` + fakeSecret +
		`","stderr":{"isImage":true},"interrupted":false,"n":3,"list":[1,"a"],"note":"keep ` + fakeSecret + `"}}`))
	got := Out(in).UpdatedToolOutput
	orig := in.Field("tool_response").(map[string]any)
	if got == nil || strings.Contains(got["stdout"].(string), fakeSecret) {
		t.Fatalf("stdout not masked: %v", got)
	}
	for _, k := range []string{"stderr", "interrupted", "n", "list", "note"} {
		if fmt.Sprint(got[k]) != fmt.Sprint(orig[k]) {
			t.Errorf("field %q = %v, want %v untouched", k, got[k], orig[k])
		}
	}
	if len(got) != len(orig) {
		t.Errorf("response %v has %d keys, want %d", got, len(got), len(orig))
	}
}
