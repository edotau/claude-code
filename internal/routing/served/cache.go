package served

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/routing/models"
)

// CacheTTL is how long a cached workspace listing is trusted.
const CacheTTL = 24 * time.Hour

const (
	servedSchema = 1
	clockSkew    = 5 * time.Minute
)

var servedFormat = schemas.Register(schemas.Format{
	Name: "served-models", Owner: "internal/routing/served", Kind: schemas.Cache,
	Glob:    func() string { return filepath.Join(paths.StateDir(), "preflight", "*.json") },
	New:     func() any { return &Served{} },
	Version: servedSchema, Keep: "rebuildable cache; a version mismatch is a miss",
})

// EndpointFacts are one workspace endpoint's listing facts; an empty or zero field is unknown.
type EndpointFacts struct {
	APITypes        []string
	Context, Output int
}

// ServedModel is one serving endpoint the workspace lists.
type ServedModel struct {
	ID         string   `json:"id"`
	Task       string   `json:"task,omitempty"`
	Ready      string   `json:"ready,omitempty"`
	APITypes   []string `json:"api_types,omitempty"`
	ModelClass string   `json:"model_class,omitempty"`
	Context    int      `json:"context,omitempty"`
	Output     int      `json:"output,omitempty"`
}

// IsReady reports whether the endpoint serves: an unset state counts as READY.
func (m ServedModel) IsReady() bool { return m.Ready == "" || m.Ready == "READY" }

// Served is one Databricks profile's cached endpoint listing (no secrets).
type Served struct {
	Schema    int           `json:"schema"`
	Provider  string        `json:"provider,omitempty"`
	Profile   string        `json:"profile"`
	Host      string        `json:"host,omitempty"`
	FetchedAt time.Time     `json:"fetched_at"`
	Models    []ServedModel `json:"models"`
	idx       map[string]int
}

// MatchesHost reports whether s came from host; an unset cached or expected host matches, a different host misses.
func (s Served) MatchesHost(host string) bool {
	return host == "" || s.Host == "" || strings.EqualFold(s.Host, host)
}

// indexed returns s with the first-position index of every id, built once when a listing is read.
func (s Served) indexed() Served {
	s.idx = make(map[string]int, len(s.Models))
	for i, m := range s.Models {
		if _, dup := s.idx[m.ID]; !dup {
			s.idx[m.ID] = i
		}
		if rest, ok := strings.CutPrefix(m.ID, models.DatabricksPrefix); ok {
			if _, dup := s.idx[rest]; !dup {
				s.idx[rest] = i
			}
		}
	}
	return s
}

// Fresh reports whether s was fetched within CacheTTL of now; a timestamp beyond clockSkew in the future is stale.
func (s Served) Fresh(now time.Time) bool {
	return !paths.Stale(s.FetchedAt, CacheTTL, clockSkew, now)
}

// WireNamer maps a canonical or plain model id to a profile's wire id (satisfied by *providers.Provider).
type WireNamer interface {
	WireModel(string) string
}

// FindWire matches wire (or databricks-<wire>) in s.Models; false when unlisted.
func (s Served) FindWire(wire string) (ServedModel, bool) {
	if s.idx != nil {
		i, ok := s.idx[wire]
		if !ok {
			return ServedModel{}, false
		}
		return s.Models[i], true
	}
	for _, m := range s.Models {
		if m.ID == wire || m.ID == models.DatabricksPrefix+wire {
			return m, true
		}
	}
	return ServedModel{}, false
}

// Find is the listing's entry serving pin (the spelling the agents request); false when unlisted.
func (s Served) Find(p WireNamer, pin string) (ServedModel, bool) {
	return s.FindWire(p.WireModel(models.Strip1M(strings.TrimSpace(pin))))
}

// Has reports whether the listing serves pin as a READY endpoint; ready is false for a listed but unready one.
func (s Served) Has(p WireNamer, pin string) (listed, ready bool) {
	m, ok := s.Find(p, pin)
	return ok, ok && m.IsReady()
}

var nameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]+$`) })

// Path is profile's served-models cache path, or "" if profile is unsafe.
func Path(profile string) string {
	if !nameRE().MatchString(profile) || profile == "." || profile == ".." {
		return ""
	}
	return filepath.Join(paths.StateDir(), "preflight", "served-"+profile+".json")
}

type servedRead struct {
	s  Served
	ok bool
}

var servedCache = paths.NewStampCache[servedRead]("serving.served")

// recheckWindow is how long Shared trusts a path's last stamp check; far below any cross-process write round trip.
const recheckWindow = 2 * time.Millisecond

type checkedRead struct {
	gen uint64
	at  time.Time
	r   servedRead
}

var (
	checkedMu sync.Mutex
	checked   = map[string]checkedRead{}
	// saveGen counts this process's Saves, so a Save voids every recheck-window memo.
	saveGen atomic.Uint64
)

// Shared returns profile's cached listing without copying Models; callers must treat Models as read-only.
func Shared(profile string) (Served, bool) {
	path := Path(profile)
	if path == "" {
		return Served{}, false
	}
	checkedMu.Lock()
	c, ok := checked[path]
	checkedMu.Unlock()
	if ok && c.gen == saveGen.Load() && time.Since(c.at) < recheckWindow {
		return c.r.s, c.r.ok
	}
	return sharedChecked(path, profile)
}

// The save generation is read before the read, so a save racing it forces Shared to recheck.
func sharedChecked(path, profile string) (Served, bool) {
	gen, at := saveGen.Load(), time.Now()
	r, err := servedCache.Get(path, func() (servedRead, error) { return readServed(path, profile) })
	if err != nil {
		return Served{}, false
	}
	checkedMu.Lock()
	checked[path] = checkedRead{gen: gen, at: at, r: r}
	checkedMu.Unlock()
	return r.s, r.ok // readServed leaves s zero whenever ok is false
}

// Load returns profile's cached listing; false when absent, unreadable or another schema.
func Load(profile string) (Served, bool) {
	path := Path(profile)
	if path == "" {
		return Served{}, false
	}
	s, ok := sharedChecked(path, profile)
	s.Models = slices.Clone(s.Models)
	s.idx = nil // the caller owns this copy and may reorder it; only the read-only Shared listing keeps its index
	return s, ok
}

// SharedHost returns profile's cached listing when it matches host; callers must treat Models as read-only.
func SharedHost(profile, host string) (Served, bool) {
	s, ok := Shared(profile)
	if !ok || !s.MatchesHost(host) {
		return Served{}, false
	}
	return s, true
}

// FreshShared returns Shared when fresh and non-empty; callers must treat Models as read-only.
func FreshShared(profile string, now time.Time) (Served, bool) {
	s, ok := Shared(profile)
	return s, ok && s.Fresh(now) && len(s.Models) > 0
}

// FreshSharedHost returns SharedHost when fresh and non-empty; callers must treat Models as read-only.
func FreshSharedHost(profile, host string, now time.Time) (Served, bool) {
	s, ok := SharedHost(profile, host)
	return s, ok && s.Fresh(now) && len(s.Models) > 0
}

// Fresh returns profile's cached listing when fresh and non-empty; Models is a copy.
func Fresh(profile string, now time.Time) (Served, bool) {
	s, ok := Load(profile)
	return s, ok && s.Fresh(now) && len(s.Models) > 0
}

// FreshHost returns profile's cached listing when fresh, non-empty, and matching host; Models is a copy.
func FreshHost(profile, host string, now time.Time) (Served, bool) {
	s, ok := Load(profile)
	return s, ok && s.MatchesHost(host) && s.Fresh(now) && len(s.Models) > 0
}

func readServed(path, profile string) (servedRead, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return servedRead{}, nil
	}
	if err != nil {
		return servedRead{}, err
	}
	var s Served
	if !schemas.DecodeOK(servedFormat, b, &s) || s.Profile != profile {
		return servedRead{}, nil
	}
	return servedRead{s: s.indexed(), ok: true}, nil
}

// Save writes s with mode 0600; a keep predicate matching the on-disk file under lock skips the write.
func Save(s Served, keep ...func(cur Served) bool) error {
	path := Path(s.Profile)
	if path == "" {
		return os.ErrInvalid
	}
	s.Schema = servedSchema
	defer saveGen.Add(1)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return paths.WithFileLock(path, func() error {
		for _, k := range keep {
			if cur, _ := readServed(path, s.Profile); cur.ok && k(cur.s) {
				return nil
			}
		}
		return paths.WriteJSONNoSync(path, s)
	})
}

var (
	factsMu       sync.RWMutex
	factsOverride func(profile, wire string) (EndpointFacts, bool)
)

// SetFactsForTest overrides Facts for the duration of t and restores it on cleanup.
func SetFactsForTest(t interface {
	Helper()
	Cleanup(func())
}, fn func(profile, wire string) (EndpointFacts, bool)) {
	t.Helper()
	factsMu.Lock()
	prev := factsOverride
	factsOverride = fn
	factsMu.Unlock()
	t.Cleanup(func() {
		factsMu.Lock()
		factsOverride = prev
		factsMu.Unlock()
	})
}

// Facts reads wire's entry in profile's fresh served listing directly from the cache.
func Facts(profile, wire string) (EndpointFacts, bool) {
	factsMu.RLock()
	fn := factsOverride
	factsMu.RUnlock()
	if fn != nil {
		return fn(profile, wire)
	}
	s, ok := FreshShared(profile, time.Now())
	if !ok {
		return EndpointFacts{}, false
	}
	m, ok := s.FindWire(strings.TrimSpace(wire))
	return EndpointFacts{APITypes: m.APITypes, Context: m.Context, Output: m.Output}, ok
}
