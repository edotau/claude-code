package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

const (
	proxyPlanCacheTTL = 2 * time.Second
	proxyPlanCacheCap = 256
)

type fileStamp struct {
	modNS int64
	size  int64
}

type proxyPlanStamp struct {
	bucket     int64
	vault      fileStamp
	quota      fileStamp
	loginState fileStamp
	training   fileStamp
	slots      fileStamp
	gwSlots    fileStamp
}

type proxyPlanKey struct {
	agent             route.AgentID
	model             string
	profile           string
	targetProfile     string
	firstClaimProfile string
	session           string
	multiProfile      bool
	interactive       bool
	noDispatch        bool
}

type proxyPlanCache struct {
	mu      sync.RWMutex
	stamp   proxyPlanStamp
	entries map[proxyPlanKey]route.RoutePlan
}

func newProxyPlanCache() *proxyPlanCache {
	return &proxyPlanCache{entries: make(map[proxyPlanKey]route.RoutePlan, 32)}
}

func statFileStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modNS: info.ModTime().UnixNano(), size: info.Size()}
}

func currentProxyPlanStamp(stateDir, vaultPath string) proxyPlanStamp {
	provDir := filepath.Join(stateDir, "providers")
	return proxyPlanStamp{
		bucket:     time.Now().UnixNano() / int64(proxyPlanCacheTTL),
		vault:      statFileStamp(vaultPath),
		quota:      statFileStamp(filepath.Join(provDir, "quota.json")),
		loginState: statFileStamp(filepath.Join(provDir, "login-state.json")),
		training:   statFileStamp(filepath.Join(provDir, "training.json")),
		slots:      statFileStamp(filepath.Join(provDir, "pool.json")),
		gwSlots:    statFileStamp(filepath.Join(provDir, "gateway", "pool.json")),
	}
}

func buildProxyPlanKey(
	agent route.AgentID, rf ResolveFlags, in daemon.PlanInput, multiProfile bool, gwEnv route.ProfileID,
) proxyPlanKey {
	interactive := in.Claims.Dispatch == ""
	session := rf.Session
	if interactive && rf.Profile == "" {
		session = ""
	}
	firstClaim := ""
	if multiProfile && len(in.Claims.Profiles) > 0 {
		firstClaim = string(in.Claims.Profiles[0])
	}
	return proxyPlanKey{
		agent:             agent,
		model:             rf.Model,
		profile:           rf.Profile,
		targetProfile:     string(gwEnv),
		firstClaimProfile: firstClaim,
		session:           session,
		multiProfile:      multiProfile,
		interactive:       interactive,
		noDispatch:        in.Dispatch == "",
	}
}

func (c *proxyPlanCache) get(stamp proxyPlanStamp, key proxyPlanKey) (route.RoutePlan, bool) {
	if c == nil {
		return route.RoutePlan{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.stamp != stamp {
		return route.RoutePlan{}, false
	}
	plan, ok := c.entries[key]
	if !ok {
		return route.RoutePlan{}, false
	}
	return cloneRoutePlan(plan), true
}

func (c *proxyPlanCache) put(stamp proxyPlanStamp, key proxyPlanKey, plan route.RoutePlan) {
	if c == nil || len(plan.Hops) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stamp != stamp || len(c.entries) >= proxyPlanCacheCap {
		c.entries = make(map[proxyPlanKey]route.RoutePlan, 32)
		c.stamp = stamp
	}
	c.entries[key] = cloneRoutePlan(plan)
}

func cloneRoutePlan(p route.RoutePlan) route.RoutePlan {
	p.Hops = slices.Clone(p.Hops)
	p.Skipped = slices.Clone(p.Skipped)
	return p
}
