package tailscale

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var (
	selfNames          = paths.NewMemo[struct{}, []string]("tailscale-self")
	selfLookup         sync.Mutex
	selfFailureBackoff = 30 * time.Second
)

// IsLocalHost reports whether host names this machine: localhost, its hostname, or its tailnet name/IPs.
func IsLocalHost(ctx context.Context, host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.Contains(h, "@") { // an explicit ssh user is a request to ssh, never to run here
		return false
	}
	if h == "localhost" || h == "127.0.0.1" || h == "::1" || isOwnHostname(h) {
		return true
	}
	if ctx.Err() != nil {
		// A canceled caller can read settled names, but must not wait behind a live lookup.
		if !selfLookup.TryLock() {
			return false
		}
	} else {
		selfLookup.Lock()
	}
	defer selfLookup.Unlock()
	names, _ := selfNames.Do(struct{}{}, func(_ []string, err error) time.Duration {
		if err != nil {
			return selfFailureBackoff
		}
		return 0
	}, func() ([]string, error) { return selfTailnetNames(ctx) })
	return slices.Contains(names, h)
}

// selfTailnetNames lists this node's tailnet IPs and names; an error discards any names.
func selfTailnetNames(ctx context.Context) ([]string, error) {
	st, err := CachedStatus(ctx)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(st.IPs)
	if dns := strings.ToLower(strings.TrimSuffix(st.DNSName, ".")); dns != "" {
		short, _, _ := strings.Cut(dns, ".")
		names = append(names, dns, short)
	}
	return names, nil
}

// isOwnHostname reports whether h is this machine's OS hostname or its short form.
func isOwnHostname(h string) bool {
	n, err := os.Hostname()
	if err != nil {
		return false
	}
	n = strings.ToLower(strings.TrimSuffix(n, "."))
	short, _, _ := strings.Cut(n, ".")
	return h != "" && (h == n || h == short)
}

// ResolveHost maps a short tailnet name to its MagicDNS name (cache first, then live); others pass through to ssh.
func ResolveHost(ctx context.Context, host string) (string, error) {
	if err := textutil.ValidHost(host); err != nil {
		return "", err
	}
	if host == "localhost" || strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return host, nil // FQDN, MagicDNS name or IP: nothing to resolve
	}
	if name, ok := matchMachine(CachedMachineNames(), host); ok {
		return name, nil
	}
	machines, err := Machines(ctx)
	if err != nil {
		return host, nil
	}
	names := make([]string, len(machines))
	for i, m := range machines {
		names[i] = m.Name
	}
	if name, ok := matchMachine(names, host); ok {
		return name, nil
	}
	return host, nil
}

// matchMachine returns the first name equal to host, or whose short (pre-dot) form is, ignoring case.
func matchMachine(names []string, host string) (string, bool) {
	for _, n := range names {
		if strings.EqualFold(n, host) {
			return n, true
		}
		if short, _, ok := strings.Cut(n, "."); ok && strings.EqualFold(short, host) {
			return n, true
		}
	}
	return "", false
}

// machinesCacheSchema is the cache's current schema version; a mismatch is a cache miss, never migrated.
const machinesCacheSchema = 1

var machinesCacheFormat = schemas.Register(schemas.Format{
	Name: "tailscale-machines", Owner: "internal/remote/tailscale", Kind: schemas.Cache,
	Glob:    func() string { return machinesCachePath() },
	New:     func() any { return &machinesCache{} },
	Version: machinesCacheSchema, Keep: "rebuildable cache; a version mismatch is a miss",
})

// machinesCachePath holds the last --machines listing for completion, which never calls the network.
func machinesCachePath() string { return filepath.Join(paths.StateDir(), "tailscale-machines.json") }

// machinesCacheTTL bounds how stale the cached machine list may be before completion ignores it.
const machinesCacheTTL = 10 * time.Minute

type machinesCache struct {
	Schema int       `json:"schema"`
	At     time.Time `json:"at"`
	Names  []string  `json:"names"`
}

// WriteMachinesCache records a successful --machines listing; best-effort, errors are dropped.
func WriteMachinesCache(names []string) {
	_ = paths.WriteJSONNoSync(machinesCachePath(), machinesCache{Schema: machinesCacheSchema, At: time.Now(), Names: names})
}

// CachedMachineNames reads the --machines cache when fresh, else nil: Tab completion has no budget for calls.
func CachedMachineNames() []string {
	data, err := os.ReadFile(machinesCachePath())
	if err != nil {
		return nil
	}
	var c machinesCache
	if !schemas.DecodeOK(machinesCacheFormat, data, &c) {
		return nil
	}
	if paths.Stale(c.At, machinesCacheTTL, 0, time.Now()) { // a future At (clock skew) is stale
		return nil
	}
	return c.Names
}

// statusCacheSchema is the status cache's schema version; a mismatch is a miss, never migrated.
const statusCacheSchema = 1

// statusCacheTTL is how long a Running status is shared across processes before the LocalAPI is asked again.
const statusCacheTTL = 30 * time.Second

var statusCacheFormat = schemas.Register(schemas.Format{
	Name: "tailscale-status", Owner: "internal/remote/tailscale", Kind: schemas.Cache, Version: statusCacheSchema,
	Glob: statusCachePath,
	New:  func() any { return &statusCache{} },
	Keep: "rebuildable cache; a version mismatch is a miss",
})

func statusCachePath() string { return filepath.Join(paths.StateDir(), "tailscale", "status.json") }

type statusCache struct {
	Schema int       `json:"schema"`
	At     time.Time `json:"at"`
	Status Local     `json:"status"`
}

// CachedStatus is Status for read-only lookups, sharing a Running status under 30s old; errors are never cached.
func CachedStatus(ctx context.Context) (Local, error) {
	var live Local
	var liveErr error
	cache := paths.DiskTTL[Local]{
		Name: "tailscale-status", Path: statusCachePath(), TTL: statusCacheTTL,
		Decode: func(raw []byte) (Local, error) {
			var c statusCache
			if !schemas.DecodeOK(statusCacheFormat, raw, &c) || paths.Stale(c.At, statusCacheTTL, 0, time.Now()) {
				return Local{}, os.ErrInvalid
			}
			return c.Status, nil
		},
		Encode: func(st Local) ([]byte, error) {
			return json.Marshal(statusCache{Schema: statusCacheSchema, At: time.Now(), Status: st})
		},
	}
	st, err := cache.Get(ctx, func(ctx context.Context) (Local, error) {
		live, liveErr = Status(ctx)
		return live, liveErr
	})
	if liveErr != nil {
		return live, liveErr
	}
	return st, err
}

// ownerHostsBudget bounds all of OwnerHosts' ssh lookups together, so a slow ssh config cannot stall a launch.
const ownerHostsBudget = 2 * time.Second

// OwnerHosts names each online peer the tailnet says this node's user owns: its addresses, then its ssh aliases.
func OwnerHosts(ctx context.Context) []string {
	st, err := CachedStatus(ctx)
	if err != nil {
		return nil // tailscale down or absent: no host is verified
	}
	var owned [][]string // per peer: the tailnet identities (DNS name, IPs), then the short name
	var lookups []string
	for _, p := range st.Peers {
		dns := strings.ToLower(strings.TrimSuffix(p.DNSName, "."))
		short, _, _ := strings.Cut(dns, ".")
		if !p.SameUser || !p.Online || short == "" {
			continue
		}
		ids := []string{dns}
		for _, ip := range p.IPs {
			ids = append(ids, strings.ToLower(ip))
		}
		owned = append(owned, append(ids, short))
		lookups = append(lookups, owned[len(owned)-1]...)
	}
	if len(owned) == 0 {
		return nil
	}
	var conf []byte
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		conf, _ = os.ReadFile(filepath.Join(home, ".ssh", "config")) // a missing config names no alias
	}
	aliases := sshHostLiterals(string(conf))
	ctx, cancel := context.WithTimeout(ctx, ownerHostsBudget)
	defer cancel()
	dest := sshEffectiveHosts(ctx, append(lookups, aliases...))
	var out []string
	for _, ids := range owned {
		var names []string
		for _, n := range ids { // a name counts only while ssh still sends it to this peer, not to a config redirect
			if to := dest[n]; to != "" && (to == n || slices.Contains(ids[:len(ids)-1], to)) && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		for _, h := range aliases {
			if to := dest[h]; to != "" && slices.Contains(names, to) && !slices.Contains(names, h) {
				names = append(names, h)
			}
		}
		if len(names) > 0 {
			out = append(out, strings.Join(names, ", "))
		}
	}
	return out
}

// sshEffectiveHosts maps each distinct name to sshEffectiveHost's answer, resolved in parallel.
func sshEffectiveHosts(ctx context.Context, names []string) map[string]string {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	found := make([]string, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Go(func() { found[i] = sshEffectiveHost(ctx, n) })
	}
	wg.Wait()
	dest := make(map[string]string, len(names))
	for i, n := range names {
		dest[n] = found[i]
	}
	return dest
}

// sshHostLiterals lists the distinct non-pattern Host names in the top ssh config (no Include), lower-cased.
func sshHostLiterals(conf string) []string {
	var hosts []string
	for line := range strings.SplitSeq(conf, "\n") {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(strings.Replace(line, "=", " ", 1))
		if len(f) < 2 || !strings.EqualFold(f[0], "Host") {
			continue
		}
		for _, h := range f[1:] {
			h = strings.ToLower(h)
			if !strings.ContainsAny(h, "*?!") && !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

// sshEffectiveHost resolves alias through `ssh -G` (first-match-wins, wildcards, Include); "" when ssh fails.
func sshEffectiveHost(ctx context.Context, alias string) string {
	ctx, cancel := context.WithTimeout(ctx, defaultExecTimeout)
	defer cancel()
	out, err := execCommandContext(ctx, "ssh", "-G", "--", alias).Output()
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "hostname "); ok {
			return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(v), "."))
		}
	}
	return ""
}
