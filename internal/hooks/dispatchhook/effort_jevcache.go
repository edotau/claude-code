package dispatchhook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentpkg "github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/routing/jev"
)

// jevFillArg starts the detached fill: `<fill key>`; the hook exits before Jev answers, so a goroutine would be lost.
const jevFillArg = "--internal-jev-fill"

const (
	jevKindTier  = "tier"
	jevKindAgent = "agent"
	jevKindFill  = "fill" // the marker key: one Jev classification answers tier and agent
	jevCacheTTL  = time.Hour
	jevFillStale = 2 * time.Minute // an older marker is a dead fill, replaced by the next miss
)

// jevEntry is Jev's answer for one brief; an empty Alias or Pick records "no Jev answer" so a miss spawns one fill.
type jevEntry struct {
	Alias  string `json:"alias,omitempty"`
	Signal string `json:"signal,omitempty"`
	Pick   string `json:"pick,omitempty"`
	At     int64  `json:"at"`
}

func init() {
	if len(os.Args) == 3 && os.Args[1] == jevFillArg {
		runJevFill(os.Args[2])
		os.Exit(0)
	}
}

func jevCacheDir() string { return filepath.Join(paths.StateDir(), "jev-hook") }

// jevKey hashes the brief text with its kind: content-derived, never a session decision.
func jevKey(kind, brief string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + brief))
	return hex.EncodeToString(sum[:])
}

func jevEntryPath(key string) string { return filepath.Join(jevCacheDir(), key+".json") }
func jevBriefPath(key string) string { return filepath.Join(jevCacheDir(), key+".brief") }

func readJevEntry(key string, now time.Time) (jevEntry, bool) {
	var e jevEntry
	b, err := os.ReadFile(jevEntryPath(key))
	if err != nil || json.Unmarshal(b, &e) != nil || now.Sub(time.Unix(e.At, 0)) > jevCacheTTL {
		return jevEntry{}, false
	}
	return e, true
}

func writeJevEntry(key string, e jevEntry) {
	if b, err := json.Marshal(e); err == nil {
		_ = paths.AtomicWriteNoSync(jevEntryPath(key), b, 0o600)
	}
}

// claimJevFill makes the exclusive marker holding the brief for the fill; false when one is in flight or it failed.
func claimJevFill(key, brief string) bool {
	if os.MkdirAll(jevCacheDir(), 0o755) != nil {
		return false
	}
	f, err := os.CreateTemp(jevCacheDir(), key+".claim*")
	if err != nil {
		return false
	}
	own := f.Name()
	defer func() { _ = os.Remove(own) }()
	_, err = f.WriteString(brief)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false
	}
	marker := jevBriefPath(key)
	if os.Link(own, marker) == nil { // link fails when a marker exists, and the content is complete on arrival
		return true
	}
	return takeOverStaleMarker(own, marker)
}

// takeOverStaleMarker replaces a dead fill's marker with own; an O_EXCL lock per stale version admits one claimant.
func takeOverStaleMarker(own, marker string) bool {
	fi, err := os.Stat(marker)
	if err != nil || time.Since(fi.ModTime()) <= jevFillStale {
		return false
	}
	lock, err := os.OpenFile(fmt.Sprintf("%s.%d.take", marker, fi.ModTime().UnixNano()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = lock.Close()
	taken := fmt.Sprintf("%s.%d.%x", marker, os.Getpid(), rand.Uint64())
	if os.Rename(marker, taken) != nil { // ENOENT: another hook took the marker
		return false
	}
	defer func() { _ = os.Remove(taken) }()
	if fi, err := os.Stat(taken); err != nil || time.Since(fi.ModTime()) <= jevFillStale {
		_ = os.Link(taken, marker) // took a live marker a peer just wrote: put it back
		return false
	}
	return os.Link(own, marker) == nil
}

// pruneJevCache deletes expired .json entries and stale .brief markers, reading at most jevPruneMax dir entries.
func pruneJevCache(now time.Time) {
	stamp := filepath.Join(jevCacheDir(), ".pruned") // a full scan at most once per TTL, not once per fill
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < jevCacheTTL {
		return
	}
	_ = os.WriteFile(stamp, nil, 0o600)
	d, err := os.Open(jevCacheDir())
	if err != nil {
		return
	}
	defer d.Close()
	des, _ := d.ReadDir(-1)
	for _, de := range des {
		name := de.Name()
		var ttl time.Duration
		switch filepath.Ext(name) {
		case ".json":
			ttl = jevCacheTTL
		case ".brief":
			ttl = jevFillStale
		default:
			continue
		}
		if fi, err := de.Info(); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > ttl {
			_ = os.Remove(filepath.Join(jevCacheDir(), name))
		}
	}
}

// jevFillSpawn starts the detached fill; a seam, and proc refuses to relaunch the test binary.
var jevFillSpawn = func(key string) bool {
	self, err := paths.SelfBinary()
	return err == nil && proc.SpawnDetached(self, []string{jevFillArg, key}, paths.StateDir(), nil)
}

// jevCached is the cached Jev answer; a miss starts the one detached fill for this brief and returns false.
func jevCached(kind, brief string) (jevEntry, bool) {
	if strings.TrimSpace(brief) == "" {
		return jevEntry{}, false
	}
	key := jevKey(kind, brief)
	if e, ok := readJevEntry(key, time.Now()); ok {
		return e, true
	}
	if fill := jevKey(jevKindFill, brief); claimJevFill(fill, brief) { // one fill answers every kind for the brief
		if !jevFillSpawn(fill) {
			_ = os.Remove(jevBriefPath(fill))
		}
	}
	return jevEntry{}, false
}

// hookTier is Jev's cached tier tagged "cached-", else the keyword tier; a miss never starts a Jev call in the hook.
func hookTier(task string) (alias, signal string) {
	if e, ok := jevCached(jevKindTier, task); ok && e.Alias != "" {
		return e.Alias, "cached-" + e.Signal
	}
	return agentpkg.KeywordTier(agentpkg.WithoutReviewLoop(task))
}

// hookAgent is Jev's cached confident agent pick; "" on a miss, which starts the fill.
func hookAgent(prompt string) string {
	e, _ := jevCached(jevKindAgent, prompt)
	return e.Pick
}

// jevSourced reports whether a TaskTier signal came from Jev or a helper (source:tier), not from keyword rules.
func jevSourced(signal string) bool {
	src, _, _ := strings.Cut(signal, ":")
	return src == "jev" || src == "jev-qwen" || src == "haiku"
}

// runJevFill asks Jev with the normal budget and stores the answer; it always clears the marker.
func runJevFill(key string) {
	defer func() { _ = os.Remove(jevBriefPath(key)) }()
	defer pruneJevCache(time.Now()) // the detached fill, never the hook, walks the whole cache dir
	b, err := os.ReadFile(jevBriefPath(key))
	if err != nil {
		return
	}
	brief := string(b)
	ctx, cancel := context.WithTimeout(context.Background(), jev.Budget(jevHookBudget))
	defer cancel()
	tier := jevEntry{At: time.Now().Unix()}
	if alias, signal := agentpkg.TaskTierCtx(ctx, brief); jevSourced(signal) {
		tier.Alias, tier.Signal = alias, signal
	}
	writeJevEntry(jevKey(jevKindTier, brief), tier)
	writeJevEntry(jevKey(jevKindAgent, brief), jevEntry{Pick: agentpkg.JevAgentCtx(ctx, brief), At: tier.At})
}
