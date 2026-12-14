package inventory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// DefaultServedTTL is how long a served listing stays fresh when the cache is built with no positive TTL.
const DefaultServedTTL = 24 * time.Hour

// servedSchema is the only served-cache document version this build reads or writes.
const servedSchema = 1

// Failed-fetch backoff: 1 minute, doubling per consecutive failure, capped at 5 minutes.
const (
	failedFetchStart = time.Minute
	failedFetchCap   = 5 * time.Minute
)

// ServedEntry is one cached listing; TTL is the freshness window recorded when the listing was written.
// Failures and RetryAt record consecutive failed fetches; the old Models stay served meanwhile.
type ServedEntry struct {
	Host      string              `json:"host,omitempty"`
	FetchedAt time.Time           `json:"fetched_at"`
	TTL       time.Duration       `json:"ttl_ns"`
	Models    []reach.ServedModel `json:"models"`
	Failures  int                 `json:"failures,omitempty"`
	RetryAt   time.Time           `json:"retry_at,omitzero"`
}

// CoolingDown reports whether a failed fetch asks the caller not to fetch again before RetryAt.
func (e ServedEntry) CoolingDown(now time.Time) bool {
	return e.Failures > 0 && now.Before(e.RetryAt)
}

// Fresh reports whether the listing is still inside its TTL at now; a listing dated in the future is not fresh.
func (e ServedEntry) Fresh(now time.Time) bool {
	if e.TTL <= 0 || now.Before(e.FetchedAt) {
		return false
	}
	return now.Before(e.FetchedAt.Add(e.TTL))
}

// errCorruptCache marks an undecodable cache; a rebuildable cache is replaced on the next Put rather than wedged.
var errCorruptCache = errors.New("served cache is corrupt")

// servedDoc is the on-disk cache document, keyed by host or login.
type servedDoc struct {
	Schema  int                    `json:"schema"`
	Entries map[string]ServedEntry `json:"entries"`
}

type cachedServedFile struct {
	modNS   int64
	size    int64
	entries map[string]ServedEntry
}

var (
	servedFilesMu sync.Mutex
	servedFiles   = map[string]cachedServedFile{}
)

// ServedCache stores served-model listings keyed by host or login; a stale listing is still returned, flagged.
type ServedCache struct {
	path string
	ttl  time.Duration
	mu   sync.Mutex
}

// NewServedCache returns a cache over path; a non-positive ttl selects DefaultServedTTL.
func NewServedCache(path string, ttl time.Duration) *ServedCache {
	if ttl <= 0 {
		ttl = DefaultServedTTL
	}
	return &ServedCache{path: path, ttl: ttl}
}

// TTL returns the freshness window applied to new listings.
func (c *ServedCache) TTL() time.Duration { return c.ttl }

// Get returns the models stored under key, whether any listing was found, and whether it is fresh at now.
func (c *ServedCache) Get(key string, now time.Time) ([]reach.ServedModel, bool, bool) {
	entry, ok := c.Entry(key)
	if !ok {
		return nil, false, false
	}
	return entry.Models, true, entry.Fresh(now)
}

// Entry returns the full cached listing under key; an unreadable cache file reads as no listing.
func (c *ServedCache) Entry(key string) (ServedEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := c.loadReadOnly()
	if err != nil {
		return ServedEntry{}, false
	}
	entry, ok := entries[key]
	if ok {
		entry.Models = slices.Clone(entry.Models)
	}
	return entry, ok
}

// VisitEntry passes the cached listing under key to fn without cloning Models; callers must not mutate entry.Models.
func (c *ServedCache) VisitEntry(key string, fn func(ServedEntry)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := c.loadReadOnly()
	if err != nil {
		return false
	}
	entry, ok := entries[key]
	if ok {
		fn(entry)
	}
	return ok
}

// Put stores models under key with no recorded host.
func (c *ServedCache) Put(key string, models []reach.ServedModel, now time.Time) error {
	return c.PutHost(key, "", models, now)
}

// PutHost stores models under key, recording the host they were fetched from, and atomically rewrites the file.
func (c *ServedCache) PutHost(key, host string, models []reach.ServedModel, now time.Time) error {
	if key == "" {
		return errors.New("put served listing: empty key")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	doc, err := c.load()
	if errors.Is(err, errCorruptCache) {
		doc, err = servedDoc{Schema: servedSchema, Entries: make(map[string]ServedEntry)}, nil
	}
	if err != nil {
		return err
	}
	doc.Entries[key] = ServedEntry{Host: host, FetchedAt: now.UTC(), TTL: c.ttl, Models: slices.Clone(models)}
	return c.save(doc)
}

// PutFailure records a failed fetch under key, keeping any old listing, and returns the updated entry.
func (c *ServedCache) PutFailure(key, host string, now time.Time) (ServedEntry, error) {
	if key == "" {
		return ServedEntry{}, errors.New("put served failure: empty key")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	doc, err := c.load()
	if errors.Is(err, errCorruptCache) {
		doc, err = servedDoc{Schema: servedSchema, Entries: make(map[string]ServedEntry)}, nil
	}
	if err != nil {
		return ServedEntry{}, err
	}
	entry := doc.Entries[key]
	if entry.Host == "" {
		entry.Host = host
	}
	entry.Failures++
	entry.RetryAt = now.UTC().Add(min(failedFetchStart<<min(entry.Failures-1, 3), failedFetchCap))
	doc.Entries[key] = entry
	return entry, c.save(doc)
}

// PurgeLegacyDatabricks drops retired ai-gateway·*, databricks·ai-gateway, and unconfigured Databricks login keys.
func (c *ServedCache) PurgeLegacyDatabricks(keep map[route.ProfileID]bool) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	doc, err := c.load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	for k := range doc.Entries {
		drop := strings.HasPrefix(k, string(route.ProviderAIGateway)+"·") || k == string(route.ProviderDatabricks)+"·ai-gateway"
		if !drop {
			if prof, ok := strings.CutPrefix(k, string(route.ProviderDatabricks)+"·"); ok && len(keep) > 0 && !keep[route.ProfileID(prof)] {
				drop = true
			}
		}
		if drop {
			delete(doc.Entries, k)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	return removed, c.save(doc)
}

func (c *ServedCache) loadReadOnly() (map[string]ServedEntry, error) {
	info, err := os.Stat(c.path)
	if errors.Is(err, os.ErrNotExist) {
		dropCachedServedFile(c.path)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat served cache %q: %w", c.path, err)
	}
	modNS, size := info.ModTime().UnixNano(), info.Size()
	servedFilesMu.Lock()
	if hit, ok := servedFiles[c.path]; ok && hit.modNS == modNS && hit.size == size {
		servedFilesMu.Unlock()
		return hit.entries, nil
	}
	servedFilesMu.Unlock()
	doc, err := decodeServedFile(c.path)
	if err != nil {
		return nil, err
	}
	storeCachedServedFile(c.path, modNS, size, doc.Entries)
	return doc.Entries, nil
}

func (c *ServedCache) load() (servedDoc, error) {
	entries, err := c.loadReadOnly()
	if err != nil {
		return servedDoc{}, err
	}
	cloned := make(map[string]ServedEntry, len(entries))
	for k, v := range entries {
		v.Models = slices.Clone(v.Models)
		cloned[k] = v
	}
	return servedDoc{Schema: servedSchema, Entries: cloned}, nil
}

func decodeServedFile(path string) (servedDoc, error) {
	empty := servedDoc{Schema: servedSchema, Entries: make(map[string]ServedEntry)}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return servedDoc{}, fmt.Errorf("read served cache %q: %w", path, err)
	}
	var doc servedDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return servedDoc{}, fmt.Errorf("decode served cache %q: %w: %w", path, errCorruptCache, err)
	}
	if doc.Schema > servedSchema {
		return servedDoc{}, fmt.Errorf("served cache %q schema %d: %w", path, doc.Schema, ErrNewerSchema)
	}
	if doc.Entries == nil {
		doc.Entries = empty.Entries
	}
	doc.Schema = servedSchema
	return doc, nil
}

func storeCachedServedFile(path string, modNS, size int64, entries map[string]ServedEntry) {
	servedFilesMu.Lock()
	servedFiles[path] = cachedServedFile{modNS: modNS, size: size, entries: entries}
	servedFilesMu.Unlock()
}

func dropCachedServedFile(path string) {
	servedFilesMu.Lock()
	delete(servedFiles, path)
	servedFilesMu.Unlock()
}

func (c *ServedCache) save(doc servedDoc) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode served cache: %w", err)
	}
	if err := fsx.WriteAtomic(c.path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write served cache: %w", err)
	}
	if info, err := os.Stat(c.path); err == nil {
		cloned := make(map[string]ServedEntry, len(doc.Entries))
		for k, v := range doc.Entries {
			v.Models = slices.Clone(v.Models)
			cloned[k] = v
		}
		storeCachedServedFile(c.path, info.ModTime().UnixNano(), info.Size(), cloned)
	} else {
		dropCachedServedFile(c.path)
	}
	return nil
}
