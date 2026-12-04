package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/models"
)

// tierChainBudget caps one classifier chain; keywords decide after it (owner, 2026-12-03: was up to 5 s).
const tierChainBudget = 1500 * time.Millisecond

// tierMemoTTL is how long a classified brief's tier is reused across processes (plan 2026-12-03-ask-dispatch-cost).
const tierMemoTTL = 24 * time.Hour

type tierMemoEntry struct {
	Decision TierDecision `json:"decision"`
	At       int64        `json:"at"`
}

// tierMemoFile is the cross-process tier memo; "" (under go test) turns it off.
var tierMemoFile = func() string {
	if testing.Testing() {
		return ""
	}
	return filepath.Join(paths.StateDir(), "agent", "tier-memo.json")
}

func tierMemoKey(chain, cleaned string) string {
	sum := sha256.Sum256([]byte(chain + "\x00" + cleaned))
	return hex.EncodeToString(sum[:])
}

func readTierMemo(file string) map[string]tierMemoEntry {
	raw, err := os.ReadFile(file)
	if err != nil {
		return map[string]tierMemoEntry{}
	}
	var memo map[string]tierMemoEntry
	if json.Unmarshal(raw, &memo) != nil || memo == nil {
		return map[string]tierMemoEntry{} // a bad or null memo is an empty one
	}
	return memo
}

// memoTier is the remembered decision for key when it is under a day old.
func memoTier(key string) (TierDecision, bool) {
	file := tierMemoFile()
	if file == "" {
		return TierDecision{}, false
	}
	e, ok := readTierMemo(file)[key]
	if !ok || time.Since(time.Unix(e.At, 0)) >= tierMemoTTL {
		return TierDecision{}, false
	}
	e.Decision.Ms = 0 // no call was made for this ask
	return e.Decision, true
}

// rememberTier stores a decided tier under key and drops entries past the TTL; a lost write only costs a call.
func rememberTier(key string, d TierDecision) {
	file := tierMemoFile()
	if file == "" || models.TierAliases[d.Tier] == "" {
		return
	}
	memo := readTierMemo(file)
	now := time.Now()
	for k, e := range memo {
		if now.Sub(time.Unix(e.At, 0)) >= tierMemoTTL {
			delete(memo, k)
		}
	}
	memo[key] = tierMemoEntry{Decision: d, At: now.Unix()}
	raw, err := json.Marshal(memo)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(file), 0o700)
	_ = paths.AtomicWriteNoSync(file, raw, 0o600)
}
