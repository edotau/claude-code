package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/edotau/claude-code/internal/platform/nonet"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

func TestCredentialNamesSkipsLabeledCaches(t *testing.T) {
	vaulttest.Use(t)
	const phrase, token = "plain-words-phrase", "FAKE-tok-0123456789abcdef"
	if err := vault.Store("SOME_API_KEY", token); err != nil {
		t.Fatal("store")
	}
	err := vault.Update(func(tx *vault.Tx) error {
		return tx.PutCache("model-discovery/v1/x", `{"route":"`+phrase+`","url":"https://h.example/serving-endpoints"}`, "cache", time.Now())
	})
	if err != nil {
		t.Fatal("seal")
	}
	names, err := credentialNames()
	if err != nil || !slices.Equal(names, []string{"SOME_API_KEY"}) {
		t.Fatalf("names %v %v", len(names), err)
	}
	secrets, err := vault.ReadSecrets(names)
	if err != nil {
		t.Fatal("read")
	}
	const addr = "https://h.example/serving-endpoints"
	m := FromValues([]string{secrets["SOME_API_KEY"], `{"url":"` + addr + `","tok":"` + token + `x"}`})
	got := m.String(phrase + " " + addr + " " + token + "x")
	if !strings.Contains(got, phrase+" "+addr+" "+marker) || strings.Contains(got, token) {
		t.Fatal("phrase or address masked, or token left")
	}
}

// jsonShape lists each token's kind in order, so a changed type, a lost field or broken nesting differs.
func jsonShape(t *testing.T, b []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var kinds []string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return strings.Join(kinds, " ")
		}
		if err != nil {
			t.Fatalf("%q does not parse: %v", b, err)
		}
		kinds = append(kinds, fmt.Sprintf("%T", tok))
	}
}

// A value in an encoded event is masked without breaking the JSON: same token kinds, every line parses.
func TestValueBytesKeepsJSONValid(t *testing.T) {
	values := []string{"12345678901e2", "nABCDEF-1234xyz", `xy12345","k2`, `trail-ABCD12\`, "FAKE-SECRET-0123456789abcdef"}
	StubValues(t, values)
	events := []string{`{"n":12345678901e2,"m":-12345678901e2}`, `{"text":"x\nABCDEF-1234xyz"}`, `{"k":"xy12345","k2":"v"}`,
		`{"t":"trail-ABCD12\"end"}`, `{"a":["FAKE-SECRET-0123456789abcdef",{"b":"say \"FAKE-SECRET-0123456789abcdef\""}]}`}
	for _, ev := range events {
		b := []byte(ev)
		ValueBytes(b)
		if !json.Valid(b) || jsonShape(t, b) != jsonShape(t, []byte(ev)) {
			t.Errorf("%s masked to %s: invalid or reshaped", ev, b)
		}
		for _, v := range values {
			if bytes.Contains(b, []byte(v)) {
				t.Errorf("%s masked to %s still holds %q", ev, b, v)
			}
		}
	}
}

// A fresh down-latch skips the vault read and an old one does not; a good read removes the latch.
func TestSharedWithinLatchSkipsRead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	reads, fail := 0, true
	stub := func() { // a new stub drops the process cache, as a new hook process starts without one
		StubSource(t, func() ([]string, error) {
			reads++
			if fail {
				return nil, vault.ErrKeyringNoAnswer
			}
			return nil, nil
		})
	}
	stub()
	now := time.Unix(1_700_000_000, 0)
	prev := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = prev })

	if _, cause, announce := SharedWithin(time.Second); reads != 1 || cause == "" || !announce {
		t.Fatalf("first: reads %d cause %q announce %v", reads, cause, announce)
	}
	now = now.Add(latchTTL - time.Second)
	stub()
	if _, cause, announce := SharedWithin(time.Second); reads != 1 || cause != downPhrases["noanswer"] || announce {
		t.Fatalf("fresh latch: reads %d cause %q announce %v, want the read skipped", reads, cause, announce)
	}
	now = now.Add(2 * time.Second)
	stub()
	if _, _, announce := SharedWithin(time.Second); reads != 2 || !announce {
		t.Fatalf("old latch: reads %d announce %v, want a new read and a renewed latch", reads, announce)
	}
	now, fail = now.Add(latchTTL+time.Second), false
	stub()
	if _, cause, _ := SharedWithin(time.Second); cause != "" {
		t.Fatalf("good read: cause %q", cause)
	}
	if _, _, found := readLatch(); found {
		t.Error("a successful read left the latch")
	}
}

func TestSharedMasksEnvMasterKey(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("kq"), 16))
	t.Setenv("HARNESS_VAULT_KEY", key)
	StubSource(t, vaultValues)
	in := "A=1\nHARNESS_VAULT_KEY=" + key + "\nB=2\n"
	out := Shared().String(in)
	if strings.Contains(out, key) || len(out) != len(in) {
		t.Fatalf("master key unmasked or length changed: %d vs %d", len(out), len(in))
	}
}

// The env master key is masked in every form the hook can see, even a value the eligibility filter would skip.
func TestSharedMasksEnvMasterKeyIneligibleForms(t *testing.T) {
	for _, bare := range []string{"abcdefghijklmnopqrstuvwx", "abcdefghijklmnop/qrstuvwx"} { // 1 class; slash JSON-escaped
		t.Setenv("HARNESS_VAULT_KEY", bare+"\n")
		StubSource(t, vaultValues)
		esc := strings.ReplaceAll(bare, "/", `\/`)
		for _, in := range []string{"K=" + bare + "\n", `{"env":"K=` + bare + `\n"}`, `"` + bare + `"`, "A=" + bare + "==", `{"k":"` + esc + `"}`} {
			out := Shared().String(in)
			if strings.Contains(out, "abcdefghijklmnop") || len(out) != len(in) {
				t.Errorf("unmasked or resized: %q -> %q", in, out)
			}
		}
	}
}

func TestMatcherSkipsModelIDs(t *testing.T) {
	secret := strings.Repeat("qzx", 4) + "k7Rw9mPv"
	m := FromValues([]string{"databricks-claude-sonnet-5-5", secret})
	out := m.String("model databricks-claude-sonnet-5-5 key " + secret)
	if !strings.Contains(out, "databricks-claude-sonnet-5-5") || strings.Contains(out, secret) {
		t.Fatalf("got %q", out)
	}
}

func TestIsModelIDExactOnly(t *testing.T) {
	fill := strings.Repeat("qzx", 3) + "k7Rw9"
	for _, v := range []string{"databricks-claude-sonnet-5-5", "Sonnet", "gpt-5"} {
		if !IsModelID(v) {
			t.Errorf("%q should be a model id", v)
		}
	}
	for _, v := range []string{"prefix databricks-claude-sonnet-5-5 suffix", "sonnet-4-" + fill, fill + "/gpt-5", "claude-opus-5-5" + fill} {
		if IsModelID(v) {
			t.Errorf("%q must not be a model id", v)
		}
		if m := FromValues([]string{v}); m.String(v) == v {
			t.Errorf("%q left unmasked", v)
		}
	}
}

// maskServer serves the mask route on a socket in a fresh 0700 temp dir; tamper edits the reply before it is sent.
func maskServer(t *testing.T, m *Matcher, tamper func(body []byte, hits []int) ([]byte, []int)) (sock string) {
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
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock = filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lens, _ := ParseCounts(r.Header.Get(MaskPartsHeader))
		body, _ := io.ReadAll(r.Body)
		hits, off := make([]int, len(lens)), 0
		for i, n := range lens {
			hits[i] = m.Mask(body[off : off+n : off+n])
			off += n
		}
		if tamper != nil {
			body, hits = tamper(body, hits)
		}
		w.Header().Set(MaskHitsHeader, JoinCounts(hits))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// Guards H6: a proxy round trip returns the bytes and hit counts the local matcher gives, over several parts.
func TestProxyMaskMatchesLocal(t *testing.T) {
	const value = "FAKE-SECRET-0123456789abcdef"
	m := FromValues([]string{value})
	sock := maskServer(t, m, nil)
	inputs := []string{"clean text", "a " + value + " b", ""}
	remote, local := make([][]byte, len(inputs)), make([][]byte, len(inputs))
	for i, s := range inputs {
		remote[i], local[i] = []byte(s), []byte(s)
	}
	hits, ok := ProxyMask(sock, remote, 2*time.Second)
	if !ok {
		t.Fatal("proxy round trip failed")
	}
	for i := range local {
		if want := m.Mask(local[i]); hits[i] != want || !bytes.Equal(remote[i], local[i]) {
			t.Errorf("part %d: hits %d bytes %q, local hits %d bytes %q", i, hits[i], remote[i], want, local[i])
		}
	}
}

// Guards H6: a reply of the wrong length, or hits that disagree with the bytes, leaves the parts unchanged.
func TestProxyMaskRejectsBadReply(t *testing.T) {
	const value = "FAKE-SECRET-0123456789abcdef"
	m := FromValues([]string{value})
	in := "x " + value
	for name, tamper := range map[string]func([]byte, []int) ([]byte, []int){
		"short body":              func(b []byte, h []int) ([]byte, []int) { return b[:len(b)-1], h },
		"long body":               func(b []byte, h []int) ([]byte, []int) { return append(b, 'x'), h },
		"hits on unchanged bytes": func(b []byte, h []int) ([]byte, []int) { return []byte(in), h },
		"hits denied":             func(b []byte, h []int) ([]byte, []int) { return b, []int{0} },
		"wrong hit list":          func(b []byte, h []int) ([]byte, []int) { return b, []int{h[0], 0} },
	} {
		t.Run(name, func(t *testing.T) {
			sock := maskServer(t, m, tamper)
			parts := [][]byte{[]byte(in)}
			if hits, ok := ProxyMask(sock, parts, 2*time.Second); ok || hits != nil || string(parts[0]) != in {
				t.Fatalf("accepted: ok=%v hits=%v part=%q", ok, hits, parts[0])
			}
		})
	}
}

// Guards H6: a socket whose directory is group- or world-accessible is never dialed; a zero wait returns at once.
func TestProxyMaskRefusals(t *testing.T) {
	m := FromValues([]string{"FAKE-SECRET-0123456789abcdef"})
	sock := maskServer(t, m, nil)
	parts := [][]byte{[]byte("clean")}
	if _, ok := ProxyMask(sock, parts, 0); ok {
		t.Error("wait 0 accepted")
	}
	if _, ok := ProxyMask(sock, parts, -time.Second); ok {
		t.Error("negative wait accepted")
	}
	if _, ok := ProxyMask(sock, parts, 2*time.Second); !ok {
		t.Fatal("control: 0700 dir refused")
	}
	if err := os.Chmod(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := ProxyMask(sock, parts, 2*time.Second); ok {
		t.Error("0755 socket dir accepted")
	}
}
