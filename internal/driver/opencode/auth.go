package opencode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// OpencodeConn is one stored opencode connection; it never carries a credential value.
type OpencodeConn struct {
	// "credential" for a stored login
	Kind string
	// the connection ID (the integration ID on V1)
	ID string
	// the connection label ("OAuth" | "API key" on V1)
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

// opencodeAuthRetry is how long a failed auth read is reused, so callers in one menu pass read it once.
const opencodeAuthRetry = 30 * time.Second

// OpencodeAuth caches sorted logins: V1 by auth.json state, V2 briefly via its secret-free CLI.
func OpencodeAuth() ([]OpencodeIntegration, error) {
	bin, major, err := opencodeAuthVersion()
	if err != nil {
		return nil, err
	}
	file, key := opencodeAuthKeys()
	if major == 2 {
		// V2 imports auth.json once; neither it nor its mtime tracks SQLite logins.
		key = "v2\x00" + bin + "\x00" + fileStamp(bin) + "\x00" + paths.OpencodeDataDir() + "\x00" + os.Getenv("OPENCODE_DB")
	}
	keep := func(_ []OpencodeIntegration, err error) time.Duration {
		if err != nil {
			return opencodeAuthRetry
		}
		if major == 2 {
			return ownLoginTTL
		}
		return 0
	}
	ints, err := opencodeAuthMemo.Do(key, keep, func() ([]OpencodeIntegration, error) {
		if major == 2 {
			return readOpencodeAuthList(bin)
		}
		ints, err := readOpencodeAuthJSON(file)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return ints, err
	})
	return cloneOpencodeIntegrations(ints), err
}

var opencodeAuthVersionMemo = paths.NewMemo[string, int]("opencode-auth-version")

// opencodeAuthVersion probes the installed binary, memoized by executable state.
func opencodeAuthVersion() (bin string, major int, err error) {
	bin, err = paths.AgentBin("opencode")
	if err != nil {
		// With no installed binary, retain V1's offline auth.json inspection.
		return "", 1, nil
	}
	major, err = opencodeAuthVersionMemo.Do(bin+"\x00"+fileStamp(bin), func(_ int, err error) time.Duration {
		if err != nil {
			return opencodeAuthRetry
		}
		return 0
	}, func() (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, "--version").Output()
		if err != nil {
			return 0, fmt.Errorf("opencode --version: %w", err)
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(string(out)), "v"), ".")
		major, err := strconv.Atoi(first)
		if err != nil || (major != 1 && major != 2) {
			return 0, errors.New("opencode --version: expected a 1.x or 2.x version")
		}
		return major, nil
	})
	return bin, major, err
}

// readOpencodeAuthList reads V2's connection metadata, never credential values or raw output in errors.
func readOpencodeAuthList(bin string) ([]OpencodeIntegration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, bin, "auth", "list", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("opencode auth list: %w", err)
	}
	var rows []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Connections []struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Label  string `json:"label"`
			Method string `json:"method"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, errors.New("opencode auth list: invalid JSON connection list")
	}
	var ints []OpencodeIntegration
	for _, row := range rows {
		in := OpencodeIntegration{ID: row.ID, Name: row.Name}
		for _, conn := range row.Connections {
			in.Conns = append(in.Conns, OpencodeConn{Kind: conn.Type, ID: conn.ID, Label: conn.Label, Method: conn.Method})
		}
		ints = append(ints, in)
	}
	slices.SortFunc(ints, func(a, b OpencodeIntegration) int { return cmp.Compare(a.ID, b.ID) })
	return ints, nil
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
	opencodeAuthVersionMemo.Drop()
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

// opencodeLoginsErr is listOpencodeLogins plus the read error, so a failed read is not read as logged out.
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

// OpencodeCopilotToken is the GitHub token behind opencode 1.x's own Copilot sign-in (auth.json), "" when it has none.
func OpencodeCopilotToken() string {
	// Token consumers: menu.opencodeAccountLine (GitHub lookup), menu.ocSignInPin (V1 re-login comparison).
	_, major, err := opencodeAuthVersion()
	if err != nil || major != 1 {
		// V2 exposes no tokens; its stale auth.json import must not supply one.
		return ""
	}
	data, err := os.ReadFile(opencodeAuthFile())
	if err != nil {
		return ""
	}
	var m map[string]struct {
		Refresh string `json:"refresh"`
	}
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	for k, v := range m {
		if strings.TrimSuffix(k, "/") == "github-copilot" && v.Refresh != "" {
			return v.Refresh
		}
	}
	return ""
}
