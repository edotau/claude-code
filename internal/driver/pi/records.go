package pi

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// workerRecord keeps one worker's coworker record on disk; every failure is logged and never returned.
type workerRecord struct {
	mu     sync.Mutex
	gone   bool
	dir    string
	rt     servers.ServerRuntime
	logger *logx.Logger
}

// newWorkerTag is the random instance part of a coworker id.
func newWorkerTag() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("pi pool: worker tag: %w", err)
	}
	return fmt.Sprintf("%x", b), nil
}

// holderSelf identifies this process as the holder of the workers it spawns.
func holderSelf() servers.Holder {
	start, _ := proc.StartTime(os.Getpid())
	return servers.Holder{PID: os.Getpid(), Start: start}
}

// newServerID is the id a pool gives a worker's environment before the worker starts; empty when records are off.
func (p *Pool) newServerID() servers.ServerID {
	if p.records == "" {
		return ""
	}
	tag, err := newWorkerTag()
	if err != nil {
		p.logger.Warn("pi coworker record skipped", "error", err)
		return ""
	}
	return servers.ProcCoworker.Instance(tag)
}

// recordWorker writes the record for a started worker and returns its handle, or nil when records are off.
func (p *Pool) recordWorker(id servers.ServerID, pid int, cwd string, tools bool) *workerRecord {
	if id == "" {
		return nil
	}
	start, _ := proc.StartTime(pid)
	holder := p.holder
	r := &workerRecord{dir: p.records, logger: p.logger, rt: servers.ServerRuntime{
		Schema: 1, ID: id, Kind: servers.ProcCoworker, PID: pid, Start: start, Started: time.Now().UTC(),
		Endpoints: []servers.Endpoint{{Link: servers.LinkStdio}}, Status: servers.ServerUp,
		SpecKey: AffinityKey(cwd, tools), Holder: &holder, Agent: poolAgent, Runner: "pi",
	}}
	r.write()
	return r
}

// poolAgent is the agent the pi pool serves today.
const poolAgent = "claude"

func (r *workerRecord) write() {
	if err := statefile.WriteCoworker(r.dir, r.rt); err != nil {
		r.logger.Warn("pi coworker record write failed", "id", r.rt.ID, "error", err)
	}
}

// lease rewrites the record with the dispatch the worker now serves, or without a lease when l is nil.
func (r *workerRecord) lease(l *servers.Lease) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return
	}
	r.rt.Lease = l
	r.write()
}

// remove deletes the record once the worker is gone.
func (r *workerRecord) remove() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = true
	if err := statefile.RemoveCoworker(r.dir, r.rt.ID); err != nil {
		r.logger.Warn("pi coworker record remove failed", "id", r.rt.ID, "error", err)
	}
}

// leaseFor describes the dispatch a worker is handed to.
func (w *worker) leaseFor(req PoolRequest, holder servers.Holder) *servers.Lease {
	if w.rec == nil {
		return nil
	}
	return &servers.Lease{
		ID: w.rec.rt.ID.Instance(), Slot: w.rec.rt.ID.Instance(), Dispatch: ids.DispatchID(req.Dispatch),
		Owner: req.Owner, Try: req.Try, AgentType: req.AgentType, Profile: req.TargetProfile, Holder: holder,
		Status: servers.LeaseLeased, Path: servers.PathLeased,
	}
}

// AffinityKey identifies the workdir and tool mode required to reuse a Pi worker.
func AffinityKey(cwd string, tools bool) string {
	key := "no-tools"
	if tools {
		if cwd == "" {
			return ""
		}
		key = "tools\x00" + canonicalDir(cwd)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}
