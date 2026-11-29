package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/vault"
)

// maxSockPath is macOS's sun_path capacity (104) less the NUL; Linux allows 108.
const maxSockPath = 103

// maskTTL bounds a matcher's age, so a locked or removed keyring stops answering within it.
const maskTTL = 15 * time.Minute

// StartMask serves masking on redact.SocketPath, values kept in this process; a failure is logged and ignored.
func StartMask(st State) (stop func()) {
	if !maskServable(st) {
		return func() {}
	}
	if err := noCoreDump(); err != nil { // the matcher holds every vault value: never let a crash write it to disk
		fmt.Fprintf(os.Stderr, "proxy: mask socket off: core limit: %v\n", err)
		return func() {}
	}
	sock := redact.SocketPath()
	ln, err := listenMask(sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "proxy: mask socket off: %v\n", err)
		return func() {}
	}
	mine, _ := os.Lstat(sock)
	srv := &http.Server{Handler: maskHandler(&maskCache{}), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(peerListener{ln}) }()
	return func() {
		_ = srv.Close()
		if cur, err := os.Lstat(sock); err == nil && mine != nil && os.SameFile(cur, mine) { // a replacement's stays
			_ = os.Remove(sock)
		}
	}
}

// maskServable: only the daemon that holds proxy.json, on an OS with peer credentials, keyed by the shared keyring.
func maskServable(st State) bool {
	switch {
	case testing.Testing(): // a test binary's matcher holds no vault values; it must never replace the live socket
		return false
	case runtime.GOOS != "linux" && runtime.GOOS != "darwin":
		return false
	case vault.EnvKey() != "": // an env-keyed daemon belongs to one launch environment, not every hook's
		return false
	}
	return recordedPID(st.PID) // a side proxy (--serve --port N) leaves the primary's socket alone
}

// listenMask binds a 0600 socket under a temp name in the 0700 run dir, then renames it over any stale one.
func listenMask(sock string) (net.Listener, error) {
	dir := filepath.Dir(sock)
	if err := secureRunDir(dir); err != nil {
		return nil, err
	}
	tmp := sock + "." + strconv.Itoa(os.Getpid())
	if len(tmp) > maxSockPath {
		return nil, fmt.Errorf("socket path is %d bytes, over the %d-byte unix limit (%s)", len(tmp), maxSockPath, sock)
	}
	_ = os.Remove(tmp)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", tmp)
	if err != nil {
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // stop unlinks the published path only while it is still ours
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, sock); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	return ln, nil
}

// secureRunDir makes dir a 0700 directory this user owns; a symlink or foreign owner is refused before any chmod.
func secureRunDir(dir string) error {
	f, info, err := openRunDir(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if uid, ok := paths.OwnerUID(info); !ok || uid != os.Getuid() {
		return fmt.Errorf("%s is not a directory only this user owns", dir)
	}
	if err := f.Chmod(0o700); err != nil { // on the opened handle: a later swap cannot redirect it
		return err
	}
	if info, err = f.Stat(); err != nil || !redact.OwnerOnly(info) {
		return fmt.Errorf("%s is not a directory only this user owns", dir)
	}
	return nil
}

// openRunDir creates dir if missing and opens it; a symlink or file, or a swap between Lstat and open, is refused.
func openRunDir(dir string) (*os.File, os.FileInfo, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	linfo, err := os.Lstat(dir)
	if err != nil || !linfo.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a directory only this user owns", dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(linfo, info) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s changed while being checked", dir)
	}
	return f, info, nil
}

// peerListener drops a connection whose peer is another uid or cannot be identified, beside the 0600 mode.
type peerListener struct{ net.Listener }

func (l peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if redact.OwnPeer(c) {
			return c, nil
		}
		_ = c.Close()
	}
}

// maskHandler masks each posted part at the same length; it never logs or echoes the body on an error.
func maskHandler(c *maskCache) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != redact.MaskPath {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, redact.MaskBodyMax))
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		lens, ok := redact.ParseCounts(r.Header.Get(redact.MaskPartsHeader))
		if !ok || !partsFit(lens, len(body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m, err := c.matcher()
		if err != nil { // the hook reads the vault itself and reports why values are missing
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		hits := make([]int, len(lens))
		off := 0
		for i, n := range lens {
			hits[i] = m.Mask(body[off : off+n : off+n])
			off += n
		}
		w.Header().Set(redact.MaskHitsHeader, redact.JoinCounts(hits))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
}

// partsFit reports whether the lengths add up to exactly size; subtracting never overflows.
func partsFit(lens []int, size int) bool {
	for _, n := range lens {
		if n > size {
			return false
		}
		size -= n
	}
	return size == 0
}

// maskCache serves the matcher while vault.db's stamp holds and for at most maskTTL; loads run one at a time.
type maskCache struct {
	mu      sync.Mutex // guards stamps and born only; never held across a load
	stamps  *paths.StampCache[*redact.Matcher]
	born    time.Time
	loading atomic.Bool // one vault read in flight; others answer busy at once
}

var (
	errNoMatcher = errors.New("proxy: no mask matcher")
	errMaskBusy  = errors.New("proxy: mask load in flight or timed out")
)

// maskLoadWait bounds how long one request waits for the vault read; the read itself is never abandoned.
const maskLoadWait = 2 * time.Second

// Seams: the vault loader and the file whose stamp invalidates a cached matcher; tests swap both.
var (
	maskLoad      = redact.LoadShared
	maskStampPath = vault.Path
)

func (c *maskCache) matcher() (*redact.Matcher, error) {
	c.mu.Lock()
	if c.stamps == nil || time.Since(c.born) > maskTTL {
		c.stamps, c.born = paths.NewStampCache[*redact.Matcher]("proxy.mask"), time.Now()
	}
	stamps := c.stamps
	c.mu.Unlock()
	m, err := stamps.Get(maskStampPath(), c.load) // re-stats after the load; racy or failed reads stay uncached
	if err == nil && m == nil {
		err = errNoMatcher
	}
	return m, err
}

// load is single-flight: while one read runs or hangs, others get errMaskBusy and no goroutine piles up.
func (c *maskCache) load() (*redact.Matcher, error) {
	if !c.loading.CompareAndSwap(false, true) {
		return nil, errMaskBusy
	}
	type result struct {
		m   *redact.Matcher
		err error
	}
	done := make(chan result, 1)
	go func() {
		m, err := maskLoad()
		c.loading.Store(false)
		done <- result{m, err}
	}()
	select {
	case r := <-done:
		return r.m, r.err
	case <-time.After(maskLoadWait):
		return nil, errMaskBusy
	}
}
