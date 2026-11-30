package databricks

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/clipboard"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const mintToken = "tok-SECRET-0123456789"

// mintRow seeds a command-auth overlay row "mrow" served by srv (a catalog GET answering status).
func mintRow(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"data":[]}`)
	}))
	t.Cleanup(srv.Close)
	seedOverlay(t, fmt.Sprintf(`{"providers":{"databricks":{"mrow":{"protocol":"anthropic","base_url":%q,`+
		`"auth":{"type":"key","command":"printf %s"}}}}}`, srv.URL, mintToken))
	return srv
}

// stubClipboard puts a pbcopy stub first on PATH that records stdin to the returned file.
func stubClipboard(t *testing.T) string {
	hosttest.SkipOnWindows(t, "sh script")
	t.Helper()
	dir := t.TempDir()
	rec := filepath.Join(dir, "clip.out")
	script := "#!/bin/sh\ncat > " + rec + "\n"
	if err := os.WriteFile(filepath.Join(dir, "pbcopy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(clipboard.SetWSLForTest(false))
	return rec
}

func noClipboard(t *testing.T) {
	hosttest.SkipOnWindows(t, "symlinks")
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(dir, "sh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Cleanup(clipboard.SetWSLForTest(false))
}

func noToken(t *testing.T, label, s string) {
	t.Helper()
	if strings.Contains(s, mintToken) {
		t.Errorf("%s leaked the token: %q", label, s)
	}
}

func TestMintResultHidesToken(t *testing.T) {
	mintRow(t, 200)
	res, tok, err := Mint(context.Background(), "mrow")
	if err != nil || tok != mintToken {
		t.Fatalf("tok %q err %v", tok, err)
	}
	if res.Provider != "mrow" || res.AuthType != "key" || res.Len != len(mintToken) {
		t.Errorf("result %+v", res)
	}
	noToken(t, "MintResult", fmt.Sprintf("%+v", res))
	noToken(t, "mintLine", mintLine(res))
}

func TestMintVerbNeverPrintsToken(t *testing.T) {
	mintRow(t, 200)
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint([]string{"--profile", "mrow"}) })
	if code != 0 || !strings.Contains(stdout, "mrow · key · minted · 21 chars") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	noToken(t, "stdout", stdout)
	noToken(t, "stderr", stderr)
}

func TestMintVerbErrorPathsHideToken(t *testing.T) {
	mintRow(t, 200)
	for _, args := range [][]string{{"nope"}, {"mrow", "--bogus"}} {
		code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint(args) })
		if code == 0 {
			t.Errorf("%v: exit 0", args)
		}
		noToken(t, "stdout", stdout)
		noToken(t, "stderr", stderr)
	}
	seedOverlay(t, `{"providers":{"databricks":{"mrow":{"protocol":"anthropic","base_url":"http://127.0.0.1:1",`+
		`"auth":{"type":"key","command":"echo `+mintToken+`; exit 3"}}}}}`)
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint([]string{"--profile", "mrow", "--copy"}) })
	if code == 0 {
		t.Errorf("failing command: exit 0")
	}
	noToken(t, "stdout", stdout)
	noToken(t, "stderr", stderr)
}

func TestMintDryRunWritesNothing(t *testing.T) {
	mintRow(t, 200)
	rec := stubClipboard(t)
	before := overlayDoc(t)
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint([]string{"--profile", "mrow", "--dry-run", "--copy"}) })
	if code != 0 || !strings.Contains(stdout, "nothing written") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	noToken(t, "stdout", stdout)
	if _, err := os.Stat(rec); err == nil {
		t.Error("dry-run reached the clipboard")
	}
	if overlayDoc(t) != before {
		t.Error("dry-run changed the overlay")
	}
	if _, ok := providers.TokenExpiry("mrow"); ok {
		t.Error("dry-run recorded a token expiry")
	}
}

func TestMintCopyWritesViaStdinAndHidesToken(t *testing.T) {
	mintRow(t, 200)
	rec := stubClipboard(t)
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint([]string{"--profile", "mrow", "--copy", "--clear-after", "5s"}) })
	got, err := os.ReadFile(rec)
	if err != nil || string(got) != mintToken {
		t.Fatalf("clipboard stub got %q err %v (WriteSecret not called)", got, err)
	}
	// ScheduleClear refuses under test, so the verb reports the failed clear (exit 1) without the token.
	if code != 1 || !strings.Contains(stderr, "timed clear failed") {
		t.Errorf("exit %d stderr %q (ScheduleClear not reached)", code, stderr)
	}
	noToken(t, "stdout", stdout)
	noToken(t, "stderr", stderr)
}

func TestMintCopyNoClipboardPrintsRouterNote(t *testing.T) {
	mintRow(t, 200)
	noClipboard(t)
	code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return mint([]string{"--profile", "mrow", "--copy"}) })
	if code != 0 || !strings.Contains(stderr, "the agents already fetch the token through the router") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "minted") {
		t.Errorf("status line missing: %q", stdout)
	}
	noToken(t, "stdout", stdout)
	noToken(t, "stderr", stderr)
}

func TestSetPATStoresAndVerifies(t *testing.T) {
	mintRow(t, 200)
	status, err := SetPAT(context.Background(), "mrow", "  qZppigokeaop  ")
	if err != nil || status != "verified" {
		t.Fatalf("status %q err %v", status, err)
	}
	if v, ok, _ := vault.ReadSecret(providers.SecretName(providers.GroupDatabricks, "mrow", providers.AuthPAT)); !ok || v != "qZppigokeaop" {
		t.Errorf("stored %q ok=%v", v, ok)
	}
	if !strings.Contains(overlayDoc(t), providers.AuthPAT) {
		t.Error("authType not switched to pat")
	}
}

func TestSetPATRejectedKeepsOldValue(t *testing.T) {
	mintRow(t, 401)
	name := providers.SecretName(providers.GroupDatabricks, "mrow", providers.AuthPAT)
	if err := vault.Store(name, "qZmipgbpmocm"); err != nil {
		t.Fatal(err)
	}
	status, err := SetPAT(context.Background(), "mrow", "qZkkdhelagbg")
	if status != "rejected" || err == nil {
		t.Fatalf("status %q err %v", status, err)
	}
	noToken(t, "error", err.Error())
	if strings.Contains(err.Error(), "qZkkdhelagbg") {
		t.Errorf("error leaked the PAT: %v", err)
	}
	if v, ok, _ := vault.ReadSecret(name); !ok || v != "qZmipgbpmocm" {
		t.Errorf("old PAT not restored: %q ok=%v", v, ok)
	}
}

func TestSetPATRejectedWithoutOldDeletesSecret(t *testing.T) {
	mintRow(t, 401)
	if _, err := SetPAT(context.Background(), "mrow", "qZkkdhelagbg"); err == nil {
		t.Fatal("want error")
	}
	if v, ok, _ := vault.ReadSecret(providers.SecretName(providers.GroupDatabricks, "mrow", providers.AuthPAT)); ok {
		t.Errorf("rejected PAT left behind: %q", v)
	}
}

func TestSetPATEmptyErrors(t *testing.T) {
	mintRow(t, 200)
	if _, err := SetPAT(context.Background(), "mrow", "  "); err == nil {
		t.Error("empty PAT accepted")
	}
}

// TestSetPATReadFailureKeepsOldValue pins that an unreadable previous PAT aborts before anything is stored or deleted.
func TestSetPATReadFailureKeepsOldValue(t *testing.T) {
	mintRow(t, 401)
	name := providers.SecretName(providers.GroupDatabricks, "mrow", providers.AuthPAT)
	if err := vault.Store(name, "qZmipgbpmocm"); err != nil {
		t.Fatal(err)
	}
	goodKey := os.Getenv("HARNESS_VAULT_KEY")
	t.Setenv("HARNESS_VAULT_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if _, err := SetPAT(context.Background(), "mrow", "qZkkdhelagbg"); err == nil || !strings.Contains(err.Error(), "read the previous") {
		t.Fatalf("err = %v; want a read-previous error", err)
	}
	t.Setenv("HARNESS_VAULT_KEY", goodKey)
	if v, ok, _ := vault.ReadSecret(name); !ok || v != "qZmipgbpmocm" {
		t.Errorf("old PAT lost: %q ok=%v", v, ok)
	}
}

// TestSetPATReadFailureRestoresAuthBlock pins that an aborted SetPAT leaves the row's command auth untouched.
func TestSetPATReadFailureRestoresAuthBlock(t *testing.T) {
	mintRow(t, 200)
	name := providers.SecretName(providers.GroupDatabricks, "mrow", providers.AuthPAT)
	if err := vault.Store(name, "qZmipgbpmocm"); err != nil {
		t.Fatal(err)
	}
	goodKey := os.Getenv("HARNESS_VAULT_KEY")
	t.Setenv("HARNESS_VAULT_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if _, err := SetPAT(context.Background(), "mrow", "qZppigokeaop"); err == nil {
		t.Fatal("want a read error")
	}
	t.Setenv("HARNESS_VAULT_KEY", goodKey)
	if doc := overlayDoc(t); strings.Contains(doc, providers.AuthPAT) || !strings.Contains(doc, "printf") {
		t.Errorf("auth block not restored after aborted SetPAT: %s", doc)
	}
}

// TestSetPATRejectedRestoresCommandAuth pins that a rejected PAT puts a command-auth row back, not just oauth/m2m.
func TestSetPATRejectedRestoresCommandAuth(t *testing.T) {
	mintRow(t, 401)
	if _, err := SetPAT(context.Background(), "mrow", "qZkkdhelagbg"); err == nil {
		t.Fatal("want error")
	}
	if doc := overlayDoc(t); strings.Contains(doc, providers.AuthPAT) || !strings.Contains(doc, "printf") {
		t.Errorf("command auth not restored after rejected PAT: %s", doc)
	}
}

// Mint reports the minted token's own exp, not a stored record.
func TestMintExpiryComesFromMintedToken(t *testing.T) {
	want := time.Now().Add(37 * time.Minute).Truncate(time.Second)
	tok := claimsEnvelope(fmt.Sprintf(`{"exp":%d}`, want.Unix()))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[]}`) }))
	t.Cleanup(srv.Close)
	seedOverlay(t, fmt.Sprintf(`{"providers":{"databricks":{"mrow":{"protocol":"anthropic","base_url":%q,`+
		`"auth":{"type":"key","command":"printf %s"}}}}}`, srv.URL, tok))
	res, _, err := Mint(context.Background(), "mrow")
	if err != nil || !res.Expiry.Equal(want) {
		t.Errorf("expiry %v err %v, want %v", res.Expiry, err, want)
	}
}

// An opaque SP token's expiry comes from the SP's record, not the user login's.
func TestStoredExpiryFollowsIdentity(t *testing.T) {
	seedOverlay(t, "")
	user, sp := time.Now().Add(20*time.Minute).Truncate(time.Second), time.Now().Add(50*time.Minute).Truncate(time.Second)
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, exp := range map[string]time.Time{"mrow": user, "mrow.sp": sp} {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), fmt.Appendf(nil, `{"schema":2,"exp":%d}`, exp.Unix()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	row := &providers.Provider{Name: "mrow", Identity: providers.IdentityAuto, Auth: providers.Auth{Type: providers.AuthOAuth}}
	newer := func(name string) { // the record minted last carries the later mtime
		past := time.Now().Add(-time.Hour)
		for _, n := range []string{"mrow", "mrow.sp"} {
			if err := os.Chtimes(filepath.Join(dir, n+".json"), past, past); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(filepath.Join(dir, name+".json"), time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantAuto time.Time) {
		t.Helper()
		for as, want := range map[string]time.Time{providers.IdentityUser: user, providers.IdentitySP: sp,
			providers.IdentityHeadless: wantAuto, "": wantAuto} {
			if got, ok := storedExpiry(providers.WithIdentity(context.Background(), as), row); !ok || !got.Equal(want) {
				t.Errorf("as %q: expiry %v ok=%v, want %v", as, got, ok, want)
			}
		}
	}
	newer("mrow.sp") // auto and headless mint the SP first, so its record is the one just written
	check(sp)
	newer("mrow") // a login that just minted (or the SP fallback to it) is the latest
	check(user)
	row.Identity = providers.IdentitySP // a stored sp identity selects the SP with no --user
	if got, ok := storedExpiry(context.Background(), row); !ok || !got.Equal(sp) {
		t.Errorf("stored sp: expiry %v ok=%v, want %v", got, ok, sp)
	}
}

// The minted kind comes from the token: an SP token (sub == client_id) is m2m even on an oauth row.
func TestMintedAuthTypeReadsTheToken(t *testing.T) {
	jwt := claimsEnvelope
	row := &providers.Provider{Auth: providers.Auth{Type: providers.AuthOAuth}}
	if got := mintedAuthType(row, jwt(`{"sub":"sp-1","client_id":"sp-1"}`)); got != providers.AuthM2M {
		t.Errorf("SP token on an oauth row = %q, want m2m", got)
	}
	if got := mintedAuthType(row, jwt(`{"sub":"me@example.com","client_id":"databricks-cli"}`)); got != authLabel(row) {
		t.Errorf("user token = %q, want the row label %q", got, authLabel(row))
	}
}

// claimsEnvelope decodes whitespace-prefixed claims with deliberately invalid header/signature bytes.
func claimsEnvelope(claims string) string {
	return "!." + base64.RawURLEncoding.EncodeToString([]byte(" "+claims)) + ".!"
}
