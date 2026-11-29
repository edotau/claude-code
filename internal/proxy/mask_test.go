package proxy

import (
	"bytes"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

const (
	maskSecretA = "vaultvalue-Xk29fj3kd9sl2Qa"
	maskSecretB = "rotatedvalue-Pq81zm4wn7vc5Tb"
)

// maskRig drives the real maskHandler against a temp stamp file and a counting fake loader.
type maskRig struct {
	cache  *maskCache
	h      http.Handler
	stamp  string
	loads  int
	values []string
	err    error
}

func newMaskRig(t *testing.T, values ...string) *maskRig {
	t.Helper()
	r := &maskRig{cache: &maskCache{}, stamp: filepath.Join(t.TempDir(), "vault.db"), values: values}
	if err := os.WriteFile(r.stamp, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	origLoad, origStamp := maskLoad, maskStampPath
	restoreClock := paths.SetStampNowForTest(func() time.Time { return time.Now().Add(time.Hour) }) // the file is settled
	t.Cleanup(func() { maskLoad, maskStampPath = origLoad, origStamp; restoreClock() })
	maskStampPath = func() string { return r.stamp }
	maskLoad = func() (*redact.Matcher, error) {
		r.loads++
		if r.err != nil {
			return nil, r.err
		}
		return redact.FromValues(r.values), nil
	}
	r.h = maskHandler(r.cache)
	return r
}

// rewriteStamp changes the stamp file's size, as a vault write does.
func (r *maskRig) rewriteStamp(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(r.stamp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *maskRig) post(parts ...string) *httptest.ResponseRecorder {
	lens := make([]int, len(parts))
	for i, p := range parts {
		lens[i] = len(p)
	}
	return r.raw(http.MethodPost, redact.JoinCounts(lens), strings.Join(parts, ""))
}

func (r *maskRig) raw(method, partsHeader, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, redact.MaskPath, bytes.NewReader([]byte(body)))
	if partsHeader != "" {
		req.Header.Set(redact.MaskPartsHeader, partsHeader)
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func TestMaskHandlerMasksPartsWithPerPartHits(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	w := r.post(maskSecretA, "clean text", "x "+maskSecretA)
	if w.Code != http.StatusOK || w.Header().Get(redact.MaskHitsHeader) != "1,0,1" {
		t.Fatalf("status %d, hits %q; want 200 and 1,0,1", w.Code, w.Header().Get(redact.MaskHitsHeader))
	}
	body := w.Body.String()
	if len(body) != len(maskSecretA)+len("clean text")+len("x ")+len(maskSecretA) || strings.Contains(body, maskSecretA) ||
		body[len(maskSecretA):len(maskSecretA)+len("clean text")] != "clean text" {
		t.Errorf("reply %q; want the same length, secrets masked, the clean part untouched", body)
	}
}

func TestMaskHandlerReloadsWhenStampChanges(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	if w := r.post(maskSecretA); w.Header().Get(redact.MaskHitsHeader) != "1" {
		t.Fatalf("value A not masked: %q", w.Body.String())
	}
	if w := r.post(maskSecretB); w.Header().Get(redact.MaskHitsHeader) != "0" || r.loads != 1 {
		t.Fatalf("unchanged stamp: hits %q, loads %d; want 0 hits from the cached matcher (1 load)", w.Header().Get(redact.MaskHitsHeader), r.loads)
	}
	r.values = []string{maskSecretA, maskSecretB} // a value added to the vault
	r.rewriteStamp(t, "v2-longer")
	if w := r.post(maskSecretB); w.Header().Get(redact.MaskHitsHeader) != "1" || strings.Contains(w.Body.String(), maskSecretB) || r.loads != 2 {
		t.Errorf("after the stamp changed: hits %q, loads %d, body %q; want the new value masked by a reload",
			w.Header().Get(redact.MaskHitsHeader), r.loads, w.Body.String())
	}
}

func TestMaskHandlerLoadFailureIs503AndNotCached(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	r.err = errors.New("keyring locked")
	w := r.post(maskSecretA)
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), maskSecretA) {
		t.Fatalf("status %d, body %q; want 503 and no echoed body", w.Code, w.Body.String())
	}
	r.err = nil
	if w := r.post(maskSecretA); w.Code != http.StatusOK || r.loads != 2 || w.Header().Get(redact.MaskHitsHeader) != "1" {
		t.Errorf("retry: status %d, loads %d; want 200 from a second load (the failure was not cached)", w.Code, r.loads)
	}
}

func TestMaskHandlerReloadsAfterTTL(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	r.post(maskSecretA)
	r.post(maskSecretA)
	if r.loads != 1 {
		t.Fatalf("loads = %d inside the TTL; want 1", r.loads)
	}
	r.cache.born = time.Now().Add(-maskTTL - time.Second)
	r.post(maskSecretA)
	if r.loads != 2 {
		t.Errorf("loads = %d after the TTL; want 2", r.loads)
	}
}

func TestMaskHandlerRejectsMalformedRequests(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	over := strings.Repeat("a", redact.MaskBodyMax+1)
	cases := []struct {
		name, method, header, body string
		want                       int
	}{
		{"wrong method", http.MethodGet, "3", "abc", http.StatusMethodNotAllowed},
		{"missing parts header", http.MethodPost, "", "abc", http.StatusBadRequest},
		{"non-numeric parts", http.MethodPost, "x", "abc", http.StatusBadRequest},
		{"negative part", http.MethodPost, "-1,4", "abc", http.StatusBadRequest},
		{"too many parts", http.MethodPost, strings.Repeat("0,", redact.MaskPartsMax) + "3", "abc", http.StatusBadRequest},
		{"lengths wrap the sum", http.MethodPost, "9223372036854775807,9223372036854775807,5", "abc", http.StatusBadRequest},
		{"length mismatch", http.MethodPost, "5", "abc", http.StatusBadRequest},
		{"body over the cap", http.MethodPost, strconv.Itoa(len(over)), over, http.StatusRequestEntityTooLarge},
	}
	for _, c := range cases {
		if w := r.raw(c.method, c.header, c.body); w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
	}
	if r.loads != 0 {
		t.Errorf("loads = %d; a rejected request must not touch the vault", r.loads)
	}
}

func TestMaskHandlerBlockedLoadAnswersBusyAtOnce(t *testing.T) {
	r := newMaskRig(t, maskSecretA)
	release := make(chan struct{})
	started := make(chan struct{})
	maskLoad = func() (*redact.Matcher, error) {
		close(started)
		<-release
		return redact.FromValues(r.values), nil
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- r.post(maskSecretA) }()
	<-started
	begin := time.Now()
	if w := r.post(maskSecretA); w.Code != http.StatusServiceUnavailable || time.Since(begin) > 200*time.Millisecond {
		t.Errorf("second request: status %d after %v; want 503 within 200ms", w.Code, time.Since(begin))
	}
	close(release)
	if w := <-first; w.Code != http.StatusOK || w.Header().Get(redact.MaskHitsHeader) != "1" {
		t.Errorf("first request after release: status %d; want 200 masked", w.Code)
	}
	maskLoad = func() (*redact.Matcher, error) { return redact.FromValues(r.values), nil }
	if w := r.post(maskSecretA); w.Code != http.StatusOK || w.Header().Get(redact.MaskHitsHeader) != "1" {
		t.Errorf("next request: status %d; want 200 masked", w.Code)
	}
}

func TestListenMaskRefusesSymlinkedRunDirWithoutChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "run")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if ln, err := listenMask(filepath.Join(link, "s")); err == nil {
		ln.Close()
		t.Fatal("listenMask accepted a symlinked run dir")
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("target mode %v, err %v; want it left at 0755", fi.Mode().Perm(), err)
	}
}

// The real loader and the real vault.db stamp: a value added and one rotated through the vault API are masked next.
func TestMaskHandlerFollowsRealVaultWrites(t *testing.T) {
	vaulttest.Use(t)
	redact.StubSource(t, func() ([]string, error) { // the production read, past the test-binary guard in vaultValues
		recs, err := redact.VaultRecords()
		return slices.Collect(maps.Values(recs)), err
	})
	restoreClock := paths.SetStampNowForTest(func() time.Time { return time.Now().Add(time.Hour) }) // past the racy window
	t.Cleanup(restoreClock)
	const oldA, newA = "vaultvalue-OLD-Xk29fj3kd9sl2Qa", "vaultvalue-NEW-Zr71hd8ws3mq6Lc"
	h := maskHandler(&maskCache{})
	hits := func(value string) string {
		req := httptest.NewRequest(http.MethodPost, redact.MaskPath, strings.NewReader(value))
		req.Header.Set(redact.MaskPartsHeader, strconv.Itoa(len(value)))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d for %q", w.Code, value)
		}
		return w.Header().Get(redact.MaskHitsHeader)
	}
	vaulttest.Secret(t, "KEY_A", oldA)
	if got := hits(oldA); got != "1" {
		t.Fatalf("warm request: hits %q; want the vault value masked", got)
	}
	if got := hits(maskSecretB); got != "0" {
		t.Fatalf("value B before it exists: hits %q; want 0", got)
	}
	vaulttest.Secret(t, "KEY_B", maskSecretB)
	vaulttest.Secret(t, "KEY_A", newA) // rotation
	for value, want := range map[string]string{maskSecretB: "1", newA: "1", oldA: "0"} {
		if got := hits(value); got != want {
			t.Errorf("after the vault writes, %q: hits %s, want %s", value, got, want)
		}
	}
}
