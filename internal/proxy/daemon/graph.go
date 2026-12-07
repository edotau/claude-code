package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	graphSyncPath       = "/_graph/sync"
	defaultGraphDelay   = 3 * time.Second
	defaultGraphWorkers = 2
	graphSyncTimeout    = 2 * time.Minute
)

// GraphSyncFunc updates one repository's codegraph index and memory map in the background.
type GraphSyncFunc func(ctx context.Context, root string) error

type graphSyncRequest struct {
	Root string `json:"root"`
}

type graphEntry struct {
	timer   *time.Timer
	running bool
	dirty   bool
}

// graphScheduler debounces and runs per-repo codegraph syncs on background goroutines, never overlapping a repo.
type graphScheduler struct {
	fn      GraphSyncFunc
	delay   time.Duration
	logf    func(format string, args ...any)
	sem     chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	closed  bool
	entries map[string]*graphEntry
}

func newGraphScheduler(fn GraphSyncFunc, delay time.Duration, logf func(string, ...any)) *graphScheduler {
	if delay <= 0 {
		delay = defaultGraphDelay
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &graphScheduler{
		fn: fn, delay: delay, logf: logf,
		sem:     make(chan struct{}, defaultGraphWorkers),
		ctx:     ctx,
		cancel:  cancel,
		entries: make(map[string]*graphEntry),
	}
}

// Enqueue schedules a debounced background sync for root; bursts coalesce into one run.
func (g *graphScheduler) Enqueue(root string) bool {
	root = strings.TrimSpace(root)
	if g == nil || root == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	e, ok := g.entries[root]
	if !ok {
		e = &graphEntry{}
		g.entries[root] = e
	}
	if e.running {
		e.dirty = true // a sync is already running; mark dirty so one follow-up pass runs right after
		return true
	}
	if e.timer != nil {
		e.timer.Reset(g.delay)
		return true
	}
	e.timer = time.AfterFunc(g.delay, func() { g.dispatch(root) })
	return true
}

func (g *graphScheduler) dispatch(root string) {
	g.mu.Lock()
	e, ok := g.entries[root]
	if !ok || g.closed || e.running {
		g.mu.Unlock()
		return
	}
	e.timer = nil
	e.running = true
	e.dirty = false
	g.wg.Add(1)
	g.mu.Unlock()

	go g.run(root)
}

func (g *graphScheduler) run(root string) {
	defer g.wg.Done()
	select {
	case g.sem <- struct{}{}:
		defer func() { <-g.sem }()
	case <-g.ctx.Done():
		g.finish(root)
		return
	}
	runCtx, cancel := context.WithTimeout(g.ctx, graphSyncTimeout)
	err := g.fn(runCtx, root)
	cancel()
	if err != nil && g.ctx.Err() == nil {
		g.logf("proxy: graph sync %s: %v", root, err)
	}
	g.finish(root)
}

func (g *graphScheduler) finish(root string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[root]
	if !ok {
		return
	}
	e.running = false
	if g.closed {
		delete(g.entries, root)
		return
	}
	if e.dirty {
		e.dirty = false
		e.timer = time.AfterFunc(g.delay, func() { g.dispatch(root) })
		return
	}
	delete(g.entries, root)
}

// Stop cancels running background syncs, stops pending timers, and waits for active goroutines to exit.
func (g *graphScheduler) Stop() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	for _, e := range g.entries {
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
	}
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}

// serveGraphSync admits loopback POST /_graph/sync requests and queues a debounced background sync (202 Accepted).
func (s *Server) serveGraphSync(w http.ResponseWriter, r *http.Request) {
	if s.graph == nil {
		http.Error(w, "graph sync not configured", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req graphSyncRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.Root) == "" {
		http.Error(w, "root is required", http.StatusBadRequest)
		return
	}
	if !s.graph.Enqueue(req.Root) {
		http.Error(w, "daemon stopping", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
