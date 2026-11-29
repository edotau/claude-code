package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// OpencodeConn is one stored opencode connection; it never carries a credential value.
type OpencodeConn struct {
	// always "credential" (an auth.json entry)
	Kind string
	// the integration ID
	ID string
	// "OAuth" | "API key"
	Label string
	// "oauth" | "key"
	Method string
}

// OpencodeIntegration is one opencode integration (provider) and its connections.
type OpencodeIntegration struct {
	ID, Name string
	Conns    []OpencodeConn
}

var opencodeAuthMemo = paths.NewMemo[string, []OpencodeIntegration]("opencode-auth")

// opencodeAuthRetry is how long a failed auth.json read is reused, so callers in one menu pass read it once.
const opencodeAuthRetry = 30 * time.Second

// OpencodeAuth caches the sorted logins in auth.json per file state.
func OpencodeAuth() ([]OpencodeIntegration, error) {
	file, key := opencodeAuthKeys()
	keep := func(_ []OpencodeIntegration, err error) time.Duration {
		if err != nil {
			return opencodeAuthRetry
		}
		return 0
	}
	ints, err := opencodeAuthMemo.Do(key, keep, func() ([]OpencodeIntegration, error) {
		ints, err := readOpencodeAuthJSON(file)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return ints, err
	})
	return cloneOpencodeIntegrations(ints), err
}

func cloneOpencodeIntegrations(ints []OpencodeIntegration) []OpencodeIntegration {
	out := slices.Clone(ints)
	for i := range out {
		out[i].Conns = slices.Clone(out[i].Conns)
	}
	return out
}

// opencodeAuthKeys is auth.json's path and its in-memory cache key (path plus size+mtime).
func opencodeAuthKeys() (file, key string) {
	file = opencodeAuthFile()
	return file, file + "\x00" + fileStamp(file)
}

// InvalidateOpencodeAuth drops the cached logins; call after a login or logout.
func InvalidateOpencodeAuth() {
	opencodeAuthMemo.Drop()
	ownLogin.Drop()
}

// fileStamp is path's size+mtime, or "-" when absent, so an auth.json rewrite misses the cache.
func fileStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d|%d", fi.Size(), fi.ModTime().UnixNano())
}

// readOpencodeAuthJSON maps 1.x auth.json (keys = integration IDs) to integrations; only "type" is decoded.
func readOpencodeAuthJSON(file string) ([]OpencodeIntegration, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var m map[string]struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("opencode auth.json: %w", err)
	}
	keys := slices.Sorted(maps.Keys(m))
	var ints []OpencodeIntegration
	for _, k := range keys {
		id := strings.TrimSuffix(k, "/")
		conn := OpencodeConn{Kind: "credential", ID: id}
		if m[k].Type == "oauth" {
			conn.Method, conn.Label = "oauth", "OAuth"
		} else {
			conn.Method, conn.Label = "key", "API key"
		}
		// "x" and "x/" are the same integration: merge rather than list it twice.
		if i := slices.IndexFunc(ints, func(in OpencodeIntegration) bool { return in.ID == id }); i >= 0 {
			ints[i].Conns = append(ints[i].Conns, conn)
			continue
		}
		ints = append(ints, OpencodeIntegration{ID: id, Name: id, Conns: []OpencodeConn{conn}})
	}
	return ints, nil
}

// listOpencodeLogins lists the integration IDs opencode has at least one connection for, sorted.
func listOpencodeLogins() []string {
	names, _ := opencodeLoginsErr()
	return names
}

// opencodeLoginsErr is listOpencodeLogins plus the read error, so an unreadable auth.json is not read as logged out.
func opencodeLoginsErr() ([]string, error) {
	ints, err := OpencodeAuth()
	var names []string
	for _, in := range ints {
		if len(in.Conns) > 0 {
			names = append(names, in.ID)
		}
	}
	return names, err
}

// OpencodeLogoutArgv resolves the binary (never PATH fallback) and logs out integration id.
func OpencodeLogoutArgv(id string) ([]string, error) {
	bin, err := paths.AgentBin("opencode")
	if err != nil {
		return nil, err
	}
	return []string{bin, "auth", "logout", id}, nil
}

// opencodeAuthFile is $XDG_DATA_HOME/opencode/auth.json (default ~/.local/share), opencode 1.x's login store.
func opencodeAuthFile() string { return filepath.Join(paths.OpencodeDataDir(), "auth.json") }
