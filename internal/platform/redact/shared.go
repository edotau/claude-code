package redact

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
)

var (
	sharedMu sync.Mutex
	current  *sharedState
	source   = vaultValues
)

// sharedState is the process matcher; ok means it holds the vault's values, not the shapes-only fallback.
type sharedState struct {
	m   *Matcher
	ok  bool
	err error
}

// Shared is the process matcher over the vault's values; unreadable leaves shapes only, one stderr line.
func Shared() *Matcher { return loadShared().m }

// SharedWithin is Shared bounded by d; cause says why vault values are missing, announce marks a set or renewed latch.
func SharedWithin(d time.Duration) (m *Matcher, cause string, announce bool) {
	word, age, found := readLatch()
	if found && age >= 0 && age < latchTTL {
		return WithEnvKey(FromValues(nil)), downPhrase(word), false
	}
	st := loadSharedWithin(d)
	if st.ok {
		if found {
			_ = os.Remove(latchPath())
		}
		return st.m, "", false
	}
	word = downWord(st.err)
	return st.m, downPhrase(word), writeLatch(word) == nil
}

func loadSharedWithin(d time.Duration) *sharedState {
	done := make(chan *sharedState, 1)
	go func() { done <- loadShared() }()
	select {
	case st := <-done:
		return st
	case <-time.After(d):
		return &sharedState{WithEnvKey(FromValues(nil)), false, vault.ErrKeyringNoAnswer}
	}
}

func loadShared() *sharedState {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if current == nil {
		vals, err := source()
		current = &sharedState{WithEnvKey(FromValues(vals)), err == nil, err}
		if err != nil {
			fmt.Fprintln(os.Stderr, "claude-code: redact: vault values unavailable; masking credential shapes only")
		}
	}
	return current
}

var (
	latchTTL = time.Minute
	clock    = time.Now
)

var downPhrases = map[string]string{
	"noanswer":    "keyring did not answer",
	"locked":      "no key or vault locked",
	"unavailable": "keyring unavailable",
	"unreadable":  "vault unreadable",
}

func downWord(err error) string {
	switch {
	case errors.Is(err, vault.ErrKeyringNoAnswer):
		return "noanswer"
	case errors.Is(err, vault.ErrLocked):
		return "locked"
	case errors.Is(err, vault.ErrKeyringUnavailable):
		return "unavailable"
	}
	return "unreadable"
}

func downPhrase(word string) string {
	if p, ok := downPhrases[word]; ok {
		return p
	}
	return downPhrases["unreadable"]
}

func latchPath() string { return filepath.Join(paths.StateDir(), "hooks", "secrets-down") }

// readLatch parses "<unix seconds> <cause word>"; a malformed file reads as stale, so it can never skip the vault.
func readLatch() (word string, age time.Duration, found bool) {
	b, err := os.ReadFile(latchPath())
	if err != nil {
		return "", 0, false
	}
	secs, w, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	n, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		return "", latchTTL, true
	}
	return w, clock().Sub(time.Unix(n, 0)), true
}

func writeLatch(word string) error {
	return paths.AtomicWrite(latchPath(), []byte(strconv.FormatInt(clock().Unix(), 10)+" "+word+"\n"), 0o600)
}

// Text masks s with the shared matcher; empty text never opens the vault.
func Text(s string) string {
	if s == "" {
		return s
	}
	return Shared().String(s)
}

// TextSecrets masks credential-shaped runs in s, then vault values.
func TextSecrets(s string) string { return Text(textutil.RedactSecrets(s)) }

// ValueBytes masks vault values in one encoded JSON document or line in place, keeping it valid JSON.
func ValueBytes(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	hits, _ := Shared().scan(b, true, &jsonLexer{}, nil)
	return hits
}

// WithEnvKey makes m mask the env master key as set, trimmed and unpadded, whatever its length or character mix.
func WithEnvKey(m *Matcher) *Matcher {
	if raw := vault.EnvKey(); raw != "" {
		m.AddKey(raw)
	}
	return m
}

// AddKey masks a master key in every form, whichever source (env or keyring) supplied it.
func (m *Matcher) AddKey(raw string) {
	trimmed := strings.TrimSpace(raw)
	unpadded := strings.TrimRight(trimmed, "=")
	m.AddForced("HARNESS_VAULT_KEY", raw, trimmed, unpadded, strings.ReplaceAll(trimmed, "/", `\/`)) // last: PHP-style JSON
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {                              // hex of the key itself is in variants; add decoded-bytes hex
		m.AddForced("HARNESS_VAULT_KEY", hex.EncodeToString(b))
	}
}

// LoadShared reads the vault afresh into Shared's matcher shape, for a long-lived process that reloads on change.
func LoadShared() (*Matcher, error) {
	sharedMu.Lock()
	src := source
	sharedMu.Unlock()
	vals, err := src()
	if err != nil {
		return nil, err
	}
	return WithEnvKey(FromValues(vals)), nil
}

// Mask socket: POST the parts joined, lengths in MaskPartsHeader; reply: same bytes masked per part, hits per part.
const (
	MaskPath        = "/mask"
	MaskPartsHeader = "X-Mask-Parts"
	MaskHitsHeader  = "X-Mask-Hits"
	MaskBodyMax     = 4 << 20
	MaskPartsMax    = 8
)

// SocketPath is the running proxy's mask socket; its 0700 dir keeps other users out.
func SocketPath() string { return filepath.Join(paths.StateDir(), "run", "mask.sock") }

// ProxyMask masks every part in place in one proxy request within wait; any doubt returns false, parts unchanged.
func ProxyMask(sock string, parts [][]byte, wait time.Duration) (hits []int, ok bool) {
	// The hook's own env key is masked by the local path; the proxy may not hold it, so never skip it.
	if wait <= 0 || vault.EnvKey() != "" || totalLen(parts) > MaskBodyMax || len(parts) > MaskPartsMax || !privateSocket(sock) {
		return nil, false
	}
	body := bytes.Join(parts, nil)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	if !OwnPeer(conn) {
		return nil, false
	}
	if deadline, has := ctx.Deadline(); has {
		_ = conn.SetDeadline(deadline)
	}
	hits, err = maskExchange(ctx, conn, parts, body)
	if err != nil {
		return nil, false
	}
	return hits, true
}

func totalLen(parts [][]byte) (n int) {
	for _, p := range parts {
		n += len(p)
	}
	return n
}

// JoinCounts writes counts as the comma list the mask headers carry.
func JoinCounts(counts []int) string {
	s := make([]string, len(counts))
	for i, n := range counts {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ",")
}

// ParseCounts reads a mask header's comma list of up to MaskPartsMax counts in 0..MaskBodyMax.
func ParseCounts(h string) ([]int, bool) {
	fields := strings.Split(h, ",")
	if h == "" || len(fields) > MaskPartsMax {
		return nil, false
	}
	counts := make([]int, len(fields))
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || n > MaskBodyMax {
			return nil, false
		}
		counts[i] = n
	}
	return counts, true
}

// OwnPeer reports a unix peer running as this uid; a platform without peer credentials reports false.
func OwnPeer(c net.Conn) bool {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return false
	}
	uid, err := proc.PeerUID(uc)
	return err == nil && uid == uint32(os.Getuid())
}

// privateSocket requires a socket of mode 0600 or tighter, owned by this uid, in a directory only this uid can enter.
func privateSocket(sock string) bool {
	if sock == "" {
		return false
	}
	dir, err := os.Lstat(filepath.Dir(sock))
	if err != nil || !dir.IsDir() || !OwnerOnly(dir) {
		return false
	}
	fi, err := os.Lstat(sock)
	return err == nil && fi.Mode().Type() == os.ModeSocket && OwnerOnly(fi)
}

// OwnerOnly reports fi owned by this uid with no group or other permission bits; no owner on this OS reports false.
func OwnerOnly(fi os.FileInfo) bool {
	uid, ok := paths.OwnerUID(fi)
	return ok && uid == os.Getuid() && fi.Mode().Perm()&0o077 == 0
}

// maskExchange sends body, then copies each masked part back only when every part agrees with its hit count.
func maskExchange(ctx context.Context, conn net.Conn, parts [][]byte, body []byte) ([]int, error) {
	errReply := errors.New("redact: mask reply rejected")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mask"+MaskPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(MaskPartsHeader, JoinCounts(partLens(parts)))
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	hits, ok := replyHead(resp, len(parts), len(body))
	if !ok {
		return nil, errReply
	}
	out := make([]byte, len(body))
	if _, err := io.ReadFull(resp.Body, out); err != nil {
		return nil, err
	}
	if n, _ := resp.Body.Read(make([]byte, 1)); n != 0 || !agrees(parts, out, hits) {
		return nil, errReply
	}
	return hits, nil
}

// replyHead accepts a 200 of exactly size bytes carrying one hit count per part.
func replyHead(resp *http.Response, parts, size int) ([]int, bool) {
	hits, ok := ParseCounts(resp.Header.Get(MaskHitsHeader))
	return hits, ok && len(hits) == parts && resp.StatusCode == http.StatusOK && resp.ContentLength == int64(size)
}

// agrees checks each part (no hits: unchanged; hits: changed), then copies the reply into the parts, all or none.
func agrees(parts [][]byte, out []byte, hits []int) bool {
	rest := out
	for i, p := range parts {
		if (hits[i] == 0) != bytes.Equal(rest[:len(p)], p) {
			return false
		}
		rest = rest[len(p):]
	}
	for _, p := range parts {
		out = out[copy(p, out):]
	}
	return true
}

func partLens(parts [][]byte) []int {
	lens := make([]int, len(parts))
	for i, p := range parts {
		lens[i] = len(p)
	}
	return lens
}

// vaultValues reads no vault inside a test binary, so a test never opens a real one.
func vaultValues() ([]string, error) {
	if testing.Testing() {
		return nil, nil
	}
	secrets, err := VaultRecords()
	if err != nil {
		return nil, err
	}
	return slices.Collect(maps.Values(secrets)), nil
}

// VaultRecords reads the credential records by name, the set Shared masks and doctor secrets counts.
func VaultRecords() (map[string]string, error) {
	names, err := credentialNames()
	if err != nil || len(names) == 0 {
		return nil, err
	}
	return vault.ReadSecrets(names)
}

// credentialNames omits labeled records (model listings, catalogs): derived caches, not credentials.
func credentialNames() ([]string, error) {
	var names []string
	err := vault.View(func(tx *vault.Tx) error {
		recs, err := tx.Records()
		if err != nil {
			return err
		}
		for name, r := range recs {
			if r.Label == "" {
				names = append(names, name)
			}
		}
		return nil
	})
	return names, err
}

// StubValues makes the shared matcher read vals for this test and rebuilds it after.
func StubValues(t testing.TB, vals []string) {
	t.Helper()
	StubSource(t, func() ([]string, error) { return vals, nil })
}

// StubSource is StubValues with the read itself stubbed, for a vault that fails or stalls.
func StubSource(t testing.TB, src func() ([]string, error)) {
	t.Helper()
	sharedMu.Lock()
	defer sharedMu.Unlock()
	prevSource, prev := source, current
	source, current = src, nil
	t.Cleanup(func() {
		sharedMu.Lock()
		defer sharedMu.Unlock()
		source, current = prevSource, prev
	})
}
