package memory

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

const (
	embedBatch     = 16
	embedWorkers   = 3
	embedTextRunes = 2000
	embedMaxRows   = 4000
	embedBodyLimit = 32 << 20
	embedCachePre  = "embeddings-" // prefix of the per-profile .backoff markers
	embedBackoff   = time.Minute   // after a failed query, keyword-only for this long
)

// embedRecallWait is the per-prompt embedding budget; past it recall is lexical only (D12). Tests shorten it.
var embedRecallWait = 150 * time.Millisecond

// evalMode is set only by RecallEval: no backoff marker or query-vector writes, backoff ignored, optionally no query cache.
var evalMode, evalFreshQuery bool

var safeProfile = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
})

// vectorRecord holds the content vectors of one embedding model, whichever workspace produced them.
type vectorRecord struct {
	Schema   int                  `json:"schema"`
	Model    string               `json:"model"`
	Dim      int                  `json:"dim,omitempty"`       // vector dimension of the endpoint's latest response
	DimAt    int64                `json:"dim_at,omitempty"`    // ns of the run that set Dim
	MintedAt int64                `json:"minted_at,omitempty"` // ns of the last full mint
	Rows     map[string]vectorRow `json:"rows"`
}

type vectorRow struct {
	Root      string `json:"root,omitempty"` // bank root whose index wrote the row; pruning never crosses roots
	Hash      string `json:"hash"`           // sha256 of the embedded text
	Vec       string `json:"-"`              // binary little-endian float32, L2-normalised
	BlockHash string `json:"block_hash,omitempty"`
}

// EmbedClient embeds texts with one named model; EmbedFunc honours ctx.
type EmbedClient struct {
	model     string // vectors are comparable only within one model
	embedFunc func(ctx context.Context, texts []string) ([][]float32, error)
}

// openEmbedClient builds a model client; an empty profile uses the agent record.
var openEmbedClient = openDatabricksEmbed

// entryEmbedText is what an entry is embedded as: its type and body, capped.
func entryEmbedText(e memoryEntry) string {
	return textutil.TruncateRunes(e.typ+": "+e.body, embedTextRunes)
}

// freshEmbedCache is an empty cache for c's model.
func freshEmbedCache(c *EmbedClient) vectorRecord {
	return vectorRecord{Model: c.model, Rows: map[string]vectorRow{}}
}

// embedChanged embeds changed live entries; a valid lease returns errEmbedValid without minting.
func embedChanged(ctx context.Context, root string, c *EmbedClient) (embedded, total int, err error) {
	return embedEntries(ctx, root, c, false)
}

// reembedEntries re-embeds every live entry once the override window opens, otherwise returning errReembedEarly.
func reembedEntries(ctx context.Context, root string, c *EmbedClient) (embedded, total int, err error) {
	return embedEntries(ctx, root, c, true)
}

// checkEmbedLease is nil when a mint may start on rec: expired or missing, or force inside the override window.
func checkEmbedLease(rec vectorRecord, now time.Time, force bool) error {
	if force {
		if at, open := reembedOpensAt(rec, now); !open {
			return fmt.Errorf("%w: opens at %s", errReembedEarly, at.Format("15:04"))
		}
		return nil
	}
	if embedValid(rec, now) {
		return fmt.Errorf("%w until %s", errEmbedValid, mintedTime(rec).Add(embedValidity).Format("15:04"))
	}
	return nil
}

// embedBase is the cache a mint starts from: the shared record, or a fresh one when forced or from another model.
func embedBase(c *EmbedClient, now time.Time, force bool) (vectorRecord, error) {
	rec, err := readEmbedCache()
	if err != nil {
		return vectorRecord{}, err
	}
	if rec.Model != c.model || rec.Rows == nil { // another model's record and lease do not bind this model
		rec = freshEmbedCache(c)
	}
	if err := checkEmbedLease(rec, now, force); err != nil {
		return vectorRecord{}, err
	}
	if force {
		rec = freshEmbedCache(c)
	}
	return rec, nil
}

func embedEntries(ctx context.Context, root string, c *EmbedClient, force bool) (embedded, total int, err error) {
	now := time.Now()
	rec, err := embedBase(c, now, force)
	if err != nil {
		return 0, 0, err
	}
	ids, texts, hashes, blocks, live, err := pendingEmbeds(rec)
	if err != nil {
		return 0, 0, err
	}
	total = len(live)
	started := now.UnixNano()
	owner, err := claimEmbed(ctx, c, now, force)
	if err != nil {
		return 0, total, err
	}
	run := &embedRun{c: c, root: root, force: force, fresh: map[string]vectorRow{}, started: started}
	embedded, embedErr := run.embed(ctx, ids, texts, hashes, blocks)
	_, _, _, _, current, cerr := pendingEmbeds(vectorRecord{}) // re-read: the corpus may have moved during the mint
	if cerr != nil {
		rerr := vectorStore().Release(owner) // nothing was stored, so the claim is still ours to drop
		return embedded, total, errors.Join(embedErr, cerr, rerr)
	}
	run.current = current
	stored, cerr := run.store(owner, embedErr == nil)
	if !stored && cerr == nil {
		embedded = 0
		cerr = errEmbedSuperseded
	}
	return embedded, total, errors.Join(embedErr, cerr)
}

// claimEmbed takes the cache's mint claim, then rechecks the base: a mint that landed before it must not be paid twice.
func claimEmbed(ctx context.Context, c *EmbedClient, now time.Time, force bool) (int64, error) {
	owner, err := newEmbedOwner()
	if err != nil {
		return 0, err
	}
	held, ok, err := vectorStore().Claim(owner, now, embedClaimExpiry(ctx, now))
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w until %s", errEmbedBusy, held.Format("15:04"))
	}
	if _, err := embedBase(c, now, force); err != nil {
		return 0, errors.Join(err, vectorStore().Release(owner))
	}
	return owner, nil
}

// store merges the run into the current record under owner's claim; complete starts the lease, a partial run does not.
func (r *embedRun) store(owner int64, complete bool) (stored bool, err error) {
	stored, err = vectorStore().Put(vectorWrite{Owner: owner, Started: r.started, Merge: func(cur vectorRecord) vectorRecord {
		out := r.merge(cur)
		if complete && r.covers(out) { // a partial or migrated-incomplete run keeps its rows but does not start the lease
			out.MintedAt = time.Now().UnixNano()
		}
		return out
	}})
	if err != nil {
		err = errors.Join(err, vectorStore().Release(owner)) // the tx rolled back, so the claim is still ours
	}
	return stored, err
}

// cacheRowCurrent reports whether row matches the entry's text and block hashes and decodes to the cache's dimension.
func cacheRowCurrent(row vectorRow, hash, blockHash string, cacheDim int) bool {
	if row.Hash != hash || row.BlockHash != blockHash {
		return false
	}
	dim, ok := vecDim(row.Vec)
	return ok && (cacheDim == 0 || dim == cacheDim)
}

// pendingEmbeds lists live entries whose cached vector is missing, stale or undecodable, and each live entry's hash.
func pendingEmbeds(cache vectorRecord) (ids, texts, hashes, blocks []string, live map[string]string, err error) {
	live = map[string]string{}
	cacheDim := cacheDimOf(cache)
	hits, err := corpusBlocks()
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	for _, h := range hits {
		e := entryFromHit(h)
		if _, dup := live[e.id]; e.archived || e.superseded || dup { // the first of a duplicated id wins
			continue
		}
		text := entryEmbedText(e)
		hash := textutil.SHA256Hex([]byte(text))
		live[e.id] = hash
		if cache.Rows == nil {
			continue // no cache: only the live hashes are wanted
		}
		if block := hitHash(h); !cacheRowCurrent(cache.Rows[e.id], hash, block, cacheDim) {
			ids, texts, hashes = append(ids, e.id), append(texts, text), append(hashes, hash)
			blocks = append(blocks, block)
		}
	}
	return ids, texts, hashes, blocks, live, nil
}

// embedRun is one mint's paid-for rows, merged into the record that is current at commit time.
type embedRun struct {
	c        *EmbedClient
	root     string
	force    bool // override: fresh rows replace the old ones even when their hash matches
	fresh    map[string]vectorRow
	freshDim int
	started  int64
	current  map[string]string // content hash of each embeddable entry in root right now
}

func (r *embedRun) merge(cur vectorRecord) vectorRecord {
	if cur.Model != r.c.model || cur.Rows == nil {
		cur = freshEmbedCache(r.c)
	}
	fresh := r.fresh
	if r.freshDim > 0 && cur.Dim != r.freshDim {
		if cur.DimAt > r.started { // a newer run already moved the dimension
			fresh = nil
		} else {
			r.moveDim(&cur)
		}
	}
	r.absorb(cur, fresh)
	r.shed(cur)
	return cur
}

// covers reports whether rec holds a row at the current hash for every live entry in the run's corpus.
func (r *embedRun) covers(rec vectorRecord) bool {
	for id, hash := range r.current {
		if row, ok := rec.Rows[id]; !ok || row.Hash != hash {
			return false
		}
	}
	return true
}

// absorb folds fresh rows for still-current entries into cur; an equal-hash, same-dimension row keeps its vector.
func (r *embedRun) absorb(cur vectorRecord, fresh map[string]vectorRow) {
	for id, row := range fresh {
		if want, ok := r.current[id]; !ok || row.Hash != want {
			continue
		}
		if old, have := cur.Rows[id]; have && !r.force && old.Hash == row.Hash && sameDim(old, row) {
			old.BlockHash = row.BlockHash
			cur.Rows[id] = old
			continue
		}
		cur.Rows[id] = row
	}
}

// moveDim handles the endpoint's dimension moving: drop vectors it cannot match and record the new dimension.
func (r *embedRun) moveDim(cur *vectorRecord) {
	for id, row := range cur.Rows {
		if dim, ok := vecDim(row.Vec); ok && dim > 0 && dim != r.freshDim {
			delete(cur.Rows, id)
		}
	}
	cur.Dim, cur.DimAt = r.freshDim, r.started
}

func sameDim(a, b vectorRow) bool {
	ad, aok := vecDim(a.Vec)
	bd, bok := vecDim(b.Vec)
	return aok && bok && ad == bd
}

// shed drops this root's rows whose entry is gone once the root holds more than embedMaxRows.
func (r *embedRun) shed(cur vectorRecord) {
	own := 0
	for _, row := range cur.Rows {
		if row.Root == r.root {
			own++
		}
	}
	if own <= embedMaxRows {
		return
	}
	for id, row := range cur.Rows {
		if _, ok := r.current[id]; row.Root == r.root && !ok {
			delete(cur.Rows, id)
		}
	}
}

// semanticQuery scores entries against one embedded query, from the cached entry vectors.
type semanticQuery struct {
	query  []float32
	rows   map[string]vectorRow
	blocks map[string]string
}

// embedQuery embeds a query with the first usable workspace's endpoint and scores it against the shared cache.
func embedQuery(parent context.Context, query string) (*semanticQuery, error) {
	if os.Getenv("CLAUDE_RECALL_SEMANTIC") == "0" {
		return nil, errors.New("disabled by CLAUDE_RECALL_SEMANTIC=0")
	}
	ctx, cancel := context.WithTimeout(parent, embedRecallWait)
	defer cancel()
	if sem, ok := cachedQuery(ctx, query); ok && !evalFreshQuery {
		return sem, nil
	}
	return embedQueryLive(ctx, parent, query)
}

// embedQueryLive is embedQuery's network path; parent tells a caller cancel from a slow endpoint.
func embedQueryLive(ctx, parent context.Context, query string) (*semanticQuery, error) {
	ctx = context.WithValue(ctx, linkKey{}, &linkFuture{done: make(chan struct{})})
	profile, head, rows, err := semanticCache(ctx)
	if err != nil {
		return nil, err
	}
	attempt := time.Now()
	backoff := embedBackoffPath(profile)
	pause := func() { // the caller's cancel or deadline says nothing about the endpoint
		if parent.Err() == nil {
			noteGiveUp(backoff)
		}
	}
	done := make(chan semanticResult, 1)
	var answered atomic.Bool
	parallel.Go(func() { done <- querySemantic(ctx, profile, query, head.Model, rows, &answered) }, func(err error) { done <- semanticResult{err: err} })
	select {
	case r := <-done:
		if r.err != nil {
			if r.endpointFault() {
				pause()
			}
			if ctx.Err() != nil {
				return nil, fmt.Errorf("query embedding exceeded %s", embedRecallWait)
			}
			return nil, r.err
		}
		noteAnswered(backoff, attempt)
		return newSemantic(r.vec, r.rows), nil
	case <-ctx.Done():
		if !answered.Load() { // an answered endpoint with a slow cache read is not a slow endpoint
			pause() // a slow endpoint costs one prompt the full wait, not every prompt
		}
		return nil, fmt.Errorf("query embedding exceeded %s", embedRecallWait)
	}
}

// backoffRec is a profile's marker: consecutive failures, plus recent attempts and give-ups for ordering.
type backoffRec struct {
	fails, attempts, giveUps int
	at                       time.Time // last write; an old bare marker holds only its size
}

// backoffCounterCap halves attempts and give-ups once attempts reach it, so the share tracks recent queries.
const backoffCounterCap = 32

// readBackoff reads the marker at path; a missing one is zero, an idle hour clears it, a bare one counts its size.
func readBackoff(path string) backoffRec {
	st, err := os.Stat(path)
	if err != nil {
		return backoffRec{}
	}
	rec := backoffRec{at: st.ModTime()}
	b, _ := os.ReadFile(path)
	if n, _ := fmt.Sscanf(string(b), "%d %d %d", &rec.fails, &rec.attempts, &rec.giveUps); n != 3 {
		rec = backoffRec{fails: max(int(st.Size()), 1), at: st.ModTime()}
	}
	if time.Since(rec.at) > time.Hour { // an idle profile starts over, so one bad spell cannot demote it for good
		rec.fails, rec.attempts, rec.giveUps = 0, 0, 0
	}
	rec.fails = min(rec.fails, embedBackoffDoublings+1)
	return rec
}

func (rec backoffRec) save(path string) {
	if rec.attempts >= backoffCounterCap {
		rec.attempts, rec.giveUps = rec.attempts/2, rec.giveUps/2
	}
	_ = paths.AtomicWriteNoSync(path, fmt.Appendf(nil, "%d %d %d\n", rec.fails, rec.attempts, rec.giveUps), 0o600)
}

// backoffPause is an error naming when semantic resumes while a backoff marker is still fresh.
func backoffPause(backoff string) error {
	if evalMode {
		return nil
	}
	rec := readBackoff(backoff)
	if rec.fails == 0 {
		return nil
	}
	wait := embedBackoff << min(rec.fails-1, embedBackoffDoublings)
	if time.Since(rec.at) < wait {
		return fmt.Errorf("endpoint failed recently; semantic paused until %s", rec.at.Add(wait).Format("15:04"))
	}
	return nil
}

// embedBackoffDoublings caps the pause at 16x embedBackoff: each consecutive failed query doubles it.
const embedBackoffDoublings = 4

// backoffGiveUpShare is the profile's recent share of queries it gave up on; 0 with no history.
func backoffGiveUpShare(profile string) float64 {
	if evalMode {
		return 0
	}
	if !safeProfile().MatchString(profile) {
		return 0
	}
	rec := readBackoff(embedBackoffPath(profile))
	return float64(rec.giveUps) / float64(rec.attempts+4) // the prior keeps one give-up from dominating
}

// noteGiveUp counts a failed query against the marker, lengthening the pause.
func noteGiveUp(backoff string) {
	if evalMode {
		return
	}
	rec := readBackoff(backoff)
	rec.fails, rec.attempts, rec.giveUps = min(rec.fails+1, embedBackoffDoublings+1), rec.attempts+1, rec.giveUps+1
	rec.save(backoff)
}

// noteAnswered ends the pause for an endpoint that just answered, unless a failure landed after attempt began.
func noteAnswered(backoff string, attempt time.Time) {
	if evalMode {
		return
	}
	rec := readBackoff(backoff)
	if !rec.at.Before(attempt) || rec.giveUps == 0 && rec.fails == 0 {
		return
	}
	rec.fails, rec.attempts = 0, rec.attempts+1
	rec.save(backoff)
}

// dominantDim returns the most frequent decoded vector dimension, with ties going to the larger dimension.
func dominantDim(rows map[string]vectorRow) int {
	counts := map[int]int{}
	for _, r := range rows {
		if dim, ok := vecDim(r.Vec); ok {
			counts[dim]++
		}
	}
	best, frequency := 0, 0
	for dim, n := range counts {
		if n > frequency || n == frequency && dim > best {
			best, frequency = dim, n
		}
	}
	return best
}

// cacheDimOf is the endpoint dimension recorded in the cache, else the dominant row dimension.
func cacheDimOf(c vectorRecord) int {
	if c.Dim > 0 {
		return c.Dim
	}
	return dominantDim(c.Rows)
}

// cacheDimMatches reports whether the cache's vector dimension is dim.
func cacheDimMatches(c vectorRecord, dim int) bool {
	cacheDim := cacheDimOf(c)
	return cacheDim > 0 && cacheDim == dim
}

func normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	n := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * n
	}
	return out
}

func encodeVec(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return string(b)
}

// vecDim is the dimension of an encoded vector; false when its length is not a whole number of float32s.
func vecDim(s string) (int, bool) { return len(s) / 4, len(s)%4 == 0 }

// pickEmbeddingModel chooses a ready embeddings endpoint from a live catalog, preferring gte then bge.
func pickEmbeddingModel(infos []providers.ModelInfo) (string, bool) {
	var ids []string
	for _, m := range infos {
		if strings.Contains(m.Task, "embed") && (m.Ready == "" || m.Ready == "READY") {
			ids = append(ids, m.ID)
		}
	}
	for _, want := range []string{"gte-large", "bge-large", "gte", "bge", ""} {
		if id := firstContaining(ids, want); id != "" {
			return id, true
		}
	}
	return "", false
}

// firstContaining is the name-first id containing want, or "".
func firstContaining(ids []string, want string) string {
	best := ""
	for _, id := range ids {
		if strings.Contains(id, want) && (best == "" || id < best) {
			best = id
		}
	}
	return best
}

// postEmbeddings POSTs {"input": texts} and decodes the OpenAI-shaped {"data":[{"index","embedding"}]} reply.
func postEmbeddings(ctx context.Context, url string, texts []string, authorize func(http.Header) error) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"input": texts})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := authorize(req.Header); err != nil {
		return nil, err
	}
	resp, err := embedClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, embedBodyLimit))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings: %s", resp.Status)
	}
	return decodeEmbeddings(raw)
}

// decodeEmbeddings places each reply vector at its index; a gap, bad index or empty vector is malformed.
func decodeEmbeddings(raw []byte) ([][]float32, error) {
	var doc struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("embeddings: decode: %w", err)
	}
	out := make([][]float32, len(doc.Data))
	for _, d := range doc.Data {
		if d.Index < 0 || d.Index >= len(out) || len(d.Embedding) == 0 {
			return nil, errors.New("embeddings: malformed reply")
		}
		out[d.Index] = d.Embedding
	}
	for _, v := range out {
		if v == nil {
			return nil, errors.New("embeddings: malformed reply")
		}
	}
	return out, nil
}

func (r *embedRun) embed(ctx context.Context, ids, texts, hashes, blocks []string) (embedded int, embedErr error) {
	vecs, embedErr := r.embedBatches(ctx, texts)
	for batch, vectors := range vecs {
		if vectors == nil {
			break
		}
		i := batch * embedBatch
		for k, v := range vectors {
			r.freshDim = len(v)
			r.fresh[ids[i+k]] = vectorRow{Root: r.root, Hash: hashes[i+k], BlockHash: blocks[i+k], Vec: encodeVec(normalize(v))}
		}
		embedded += len(vectors)
	}
	return embedded, embedErr
}

func (r *embedRun) embedBatches(parent context.Context, texts []string) ([][][]float32, error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	vecs := make([][][]float32, (len(texts)+embedBatch-1)/embedBatch)
	sem := make(chan struct{}, embedWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var dim int
	for batch := range vecs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return vecs, context.Cause(ctx)
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			i := batch * embedBatch
			j := min(i+embedBatch, len(texts))
			vectors, err := r.c.embedFunc(ctx, texts[i:j])
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				err = checkEmbedBatch(vectors, j-i, &dim)
			}
			if err != nil {
				cancel(err)
				return
			}
			vecs[batch] = vectors
		})
	}
	wg.Wait()
	return vecs, context.Cause(ctx)
}

func checkEmbedBatch(vecs [][]float32, want int, dim *int) error {
	if len(vecs) != want {
		return fmt.Errorf("embedding endpoint returned %d vectors for %d texts", len(vecs), want)
	}
	for _, v := range vecs {
		if *dim == 0 {
			*dim = len(v)
		}
		if len(v) == 0 || len(v) != *dim {
			return fmt.Errorf("embedding endpoint returned dimension %d, want %d", len(v), *dim)
		}
	}
	return nil
}

// embedProfiles yields embedCandidates' order, with profiles that recently gave up held back, least give-ups first.
func embedProfiles(ctx context.Context) iter.Seq[string] {
	return func(yield func(string) bool) {
		type held struct {
			name  string
			share float64
		}
		var rest []held
		for name := range embedCandidates(ctx) {
			if share := backoffGiveUpShare(name); share > 0 {
				rest = append(rest, held{name, share})
			} else if !yield(name) {
				return
			}
		}
		slices.SortStableFunc(rest, func(a, b held) int {
			if a.share == b.share {
				return 0
			}
			return int(math.Copysign(1, a.share-b.share))
		})
		for _, h := range rest {
			if !yield(h.name) {
				return
			}
		}
	}
}

// embedCandidates yields the session profile, the claude record's, then each Databricks workspace, only if reached.
func embedCandidates(ctx context.Context) iter.Seq[string] {
	return func(yield func(string) bool) {
		name := providers.SessionProfileContext(ctx)
		if name != "" && !yield(name) {
			return
		}
		other := claudeRecordProfile(ctx)
		if other != "" && other != name && !yield(other) {
			return
		}
		for _, db := range databricksProfiles() { // any workspace serves the same embedding model
			if db != name && db != other && !yield(db) {
				return
			}
		}
	}
}

// embedCapable is false only for a profile the registry knows as a non-Databricks provider, which cannot embed.
func embedCapable(name string) bool {
	reg, err := providers.LoadShared()
	if err != nil || reg.Providers[name] == nil {
		return true
	}
	return reg.Providers[name].Preset == providers.PresetDatabricks
}

// databricksProfiles lists the registry's Databricks workspaces least-loaded first, ties in name order.
func databricksProfiles() []string {
	reg, err := providers.LoadShared()
	if err != nil {
		return nil
	}
	return orderedProfiles(reg)
}

// workspaceLoadWait bounds how long a query embedding waits on the load ranking before it takes name order.
var workspaceLoadWait = 50 * time.Millisecond

// loadRankTTL is how long one process reuses a load ranking: hedgeFunc and embedCandidates share one scan.
const loadRankTTL = 30 * time.Second

// orderedProfiles is reg's ranked workspaces when the ranking lands within workspaceLoadWait, else name order.
func orderedProfiles(reg *providers.Registry) []string {
	var names []string
	for name, p := range reg.Providers {
		if p != nil && p.Preset == providers.PresetDatabricks {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	r := rankByLoad(reg)
	select {
	case <-r.done:
		if r.out != nil {
			return r.out
		}
	case <-time.After(workspaceLoadWait):
	}
	return names
}

// loadRanking is one background load ranking of reg; out is set before done closes.
type loadRanking struct {
	reg  *providers.Registry
	at   time.Time
	done chan struct{}
	out  []string
}

var (
	rankMu  sync.Mutex
	ranking *loadRanking
)

// rankByLoad starts one background ranking of reg's workspaces, or reuses this process's for loadRankTTL.
func rankByLoad(reg *providers.Registry) *loadRanking {
	rankMu.Lock()
	defer rankMu.Unlock()
	if r := ranking; r != nil && r.reg == reg && time.Since(r.at) < loadRankTTL {
		return r
	}
	r := &loadRanking{reg: reg, at: time.Now(), done: make(chan struct{})}
	ranking = r
	live := workspaceLive // read here: the ranking goroutine never touches the test seam
	parallel.Go(func() { r.out = rankWorkspaces(reg, live); close(r.done) }, func(error) { close(r.done) })
	return r
}

// rankWorkspaces orders reg's Databricks workspaces by the router: dead and cooling last, then live load.
func rankWorkspaces(reg *providers.Registry, live func([]*providers.Provider) map[string]int) []string {
	st := router.LoadState()
	q := router.WorkspaceQuery[struct{}]{
		Findings: func(*providers.Provider, string, string, time.Time) []struct{} { return nil },
		Cooling: func(p *providers.Provider, now time.Time) bool {
			return st.CoolingUntil(router.AccountOf(p)).After(now)
		},
		Live: live,
	}
	out, _, err := router.RankWorkspaces(reg, q, time.Now())
	if err != nil {
		return nil
	}
	return out
}

// workspaceLive overrides the router's live load per workspace when set; nil reads in-flight markers and records.
var workspaceLive func([]*providers.Provider) map[string]int

// claudeRecord looks up the claude record's profile; a var so tests can block it.
var claudeRecord = func() string { return providers.RecordProfile("claude") }

// claudeRecordProfile reads the vault record within ctx; the abandoned read ends on the vault's own timeout.
func claudeRecordProfile(ctx context.Context) string {
	if ctx.Err() != nil {
		return ""
	}
	done := make(chan string, 1)
	parallel.Go(func() { done <- claudeRecord() }, func(error) { done <- "" })
	select {
	case p := <-done:
		return p
	case <-ctx.Done():
		return ""
	}
}

func embedBackoffPath(profile string) string {
	return filepath.Join(paths.MemoryStateDir(), embedCachePre+profile+".backoff")
}

// embedEndpoint is the first candidate workspace whose endpoint is not backing off; err says why none is.
func embedEndpoint(ctx context.Context) (string, error) {
	var paused error
	for name := range embedProfiles(ctx) { // lazy: the claude record's profile loads only if the session one is paused
		if !safeProfile().MatchString(name) || !embedCapable(name) {
			continue
		}
		if err := backoffPause(embedBackoffPath(name)); err != nil {
			paused = err
			continue
		}
		return name, nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("query embedding exceeded %s", embedRecallWait)
	}
	if paused == nil {
		paused = errors.New("no embedding profile")
	}
	return "", paused
}

// within starts f now; the join waits for it or ctx, and an abandoned run ends on its own lock timeout.
func within[T any](ctx context.Context, f func() (T, error)) func() (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	parallel.Go(func() {
		v, err := f()
		done <- result{v, err}
	}, func(err error) { done <- result{err: err} })
	return func() (T, error) {
		select {
		case r := <-done:
			return r.v, r.err
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
}

// semanticCache pairs the endpoint profile that will embed the query with the cache's header; the rows load meanwhile.
func semanticCache(ctx context.Context) (string, vectorHead, func() (vectorRecord, error), error) {
	stop := RecallStage("embed-endpoint")
	profile, err := embedEndpoint(ctx)
	stop()
	if err != nil {
		return "", vectorHead{}, nil, err
	}
	if vectorStore().Present() { // no cache store means no semantic query, so no probe
		if f, _ := ctx.Value(linkKey{}).(*linkFuture); f != nil {
			f.start(ctx) // the secret read (a keyring exec) runs while the cache loads
		}
	}
	stop = RecallStage("embed-head")
	head, err := within(ctx, vectorStore().Head)()
	stop()
	switch {
	case ctx.Err() != nil:
		return "", vectorHead{}, nil, fmt.Errorf("query embedding exceeded %s", embedRecallWait)
	case err != nil:
		return "", vectorHead{}, nil, fmt.Errorf("embedding cache unreadable: %w", err)
	case head.Model == "" || !head.Rows:
		return "", vectorHead{}, nil, errors.New("no embedding cache")
	}
	return profile, head, within(ctx, readEmbedCache), nil
}

// errEmbedMismatch marks a query that cannot use the cache (model or dimension): local config, not an endpoint failure.
var errEmbedMismatch = errors.New("embedding cache mismatch")

type semanticResult struct {
	vec   []float32
	rows  map[string]vectorRow
	err   error
	local bool // the failure is the cache's, not the endpoint's
}

// endpointFault is false for a local config or cache fault, which says nothing about the endpoint.
func (r semanticResult) endpointFault() bool {
	return r.err != nil && !r.local && !errors.Is(r.err, errEmbedMismatch)
}

// embedHedgeFloor is the least a second workspace needs to answer; with less budget left a hedge only adds a 499.
var embedHedgeFloor = 300 * time.Millisecond

// hedgeRoom reports whether a second request started now still has embedHedgeFloor before ctx ends.
func hedgeRoom(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) >= embedHedgeFloor
}

type embedFn = func(ctx context.Context, texts []string) ([][]float32, error)

// hedgeFunc embeds with the next Databricks workspace after profile, or is nil when there is none.
func hedgeFunc(profile, model string) embedFn {
	for _, name := range databricksProfiles() {
		if name == profile || !safeProfile().MatchString(name) {
			continue
		}
		return func(ctx context.Context, texts []string) ([][]float32, error) {
			c, err := openEmbedClient(ctx, name, model)
			if err != nil {
				return nil, err
			}
			if c.model != model {
				return nil, fmt.Errorf("%w: built with another model", errEmbedMismatch)
			}
			return c.embedFunc(ctx, texts)
		}
	}
	return nil
}

// hedgedEmbed runs primary; when it fails with room left, secondary gets the same request (no stall timer).
func hedgedEmbed(ctx context.Context, texts []string, primary, secondary embedFn) ([][]float32, error) {
	vecs, err := primary(ctx, texts)
	if err == nil || secondary == nil || !hedgeRoom(ctx) {
		return vecs, err
	}
	if vecs, err2 := secondary(ctx, texts); err2 == nil {
		return vecs, nil
	}
	return nil, err
}

// querySemantic embeds query with the cache's model, then joins the rows load and checks them against the answer.
func querySemantic(ctx context.Context, profile, query, model string, rows func() (vectorRecord, error), answered *atomic.Bool) semanticResult {
	stop := RecallStage("embed-open")
	c, err := openEmbedClient(ctx, profile, model)
	stop()
	if err != nil {
		return semanticResult{err: err}
	}
	if model == "" || c.model != model { // checked first: no prompt text leaves on a mismatch
		return semanticResult{err: fmt.Errorf("%w: built with another model", errEmbedMismatch)}
	}
	stop = RecallStage("embed-call")
	vecs, err := hedgedEmbed(ctx, []string{query}, c.embedFunc, hedgeFunc(profile, model))
	stop()
	if err == nil && len(vecs) != 1 {
		err = errors.New("embedding endpoint returned no query vector")
	}
	if err != nil {
		return semanticResult{err: err}
	}
	answered.Store(true)
	writeQueryVec(model, query, normalize(vecs[0]))
	stop = RecallStage("embed-rows")
	cacheRows, bad := joinRows(model, len(vecs[0]), rows)
	stop()
	if bad.err != nil {
		return bad
	}
	return semanticResult{vec: normalize(vecs[0]), rows: cacheRows}
}

// joinRows waits for the rows load and checks it still matches the model and the query's dimension.
func joinRows(model string, dim int, rows func() (vectorRecord, error)) (map[string]vectorRow, semanticResult) {
	cache, err := rows()
	switch {
	case err != nil:
		return nil, semanticResult{err: fmt.Errorf("embedding cache unreadable: %w", err), local: true}
	case cache.Model == "" || len(cache.Rows) == 0:
		return nil, semanticResult{err: errors.New("no embedding cache"), local: true}
	case cache.Model != model: // a re-mint between the header and rows reads
		return nil, semanticResult{err: fmt.Errorf("%w: cache re-minted with another model", errEmbedMismatch)}
	case !cacheDimMatches(cache, dim):
		return nil, semanticResult{err: fmt.Errorf("%w: dimension differs", errEmbedMismatch)}
	}
	return cache.Rows, semanticResult{}
}

// routerLink reads the running loopback router address and client secret without starting it.
var routerLink = func(ctx context.Context) (base, secret string, ok bool) {
	st, up := proxy.Running(ctx)
	if !up {
		return "", "", false
	}
	secret, err := proxy.ClientSecret()
	return proxy.ViaBaseContext(ctx, proxy.Base(st.Port)), secret, err == nil
}

type linkKey struct{}

// linkFuture is the router address and secret, resolved once in the background and read by embedDatabricks.
type linkFuture struct {
	once         sync.Once
	done         chan struct{}
	base, secret string
	ok           bool
}

func (f *linkFuture) start(ctx context.Context) {
	f.once.Do(func() {
		parallel.Go(func() {
			f.base, f.secret, f.ok = routerLink(ctx)
			close(f.done)
		}, func(error) { close(f.done) })
	})
}

// routerLinkFor is routerLink, or the started future's result when ctx carries one.
func routerLinkFor(ctx context.Context) (base, secret string, ok bool) {
	f, _ := ctx.Value(linkKey{}).(*linkFuture)
	if f == nil {
		return routerLink(ctx)
	}
	f.start(ctx)
	select {
	case <-f.done:
		return f.base, f.secret, f.ok
	case <-ctx.Done():
		return "", "", false
	}
}

// embeddingModelFor picks p's embeddings endpoint from the models it serves.
func embeddingModelFor(ctx context.Context, p *providers.Provider) (string, error) {
	infos, err := providers.ListModels(ctx, p)
	if err != nil {
		return "", err
	}
	model, ok := pickEmbeddingModel(infos)
	if !ok {
		return "", fmt.Errorf("profile %s serves no embeddings endpoint", p.Name)
	}
	return model, nil
}

// openDatabricksEmbed is profile's embeddings client; credentials come only from providers.Authorize.
func openDatabricksEmbed(ctx context.Context, profile, model string) (*EmbedClient, error) {
	reg, err := providers.LoadShared()
	if err != nil {
		return nil, err
	}
	sel, err := providers.Select(reg, profile) // "" = the agent record, then the registry default
	if err != nil {
		return nil, err
	}
	p := sel.Provider
	if p.Preset != providers.PresetDatabricks || p.Host == "" {
		return nil, fmt.Errorf("profile %s is not a databricks workspace", p.Name)
	}
	if model == "" {
		if model, err = embeddingModelFor(ctx, p); err != nil {
			return nil, err
		}
	}
	return &EmbedClient{model: model, embedFunc: func(ctx context.Context, texts []string) ([][]float32, error) {
		return embedDatabricks(ctx, p, model, texts)
	}}, nil
}

func embedDatabricks(ctx context.Context, p *providers.Provider, model string, texts []string) ([][]float32, error) {
	url := served.DirectURL(p.Host, served.ProtocolInvocations, model, false)
	if base, secret, ok := routerLinkFor(ctx); ok { // the daemon holds the warm credential and upstream connections
		via := base + "/p/" + p.Name + "/" + providers.ProtocolOpenAI + "/" + model + "/invocations"
		vecs, err := postEmbeddings(ctx, via, texts, func(h http.Header) error { h.Set(proxy.ClientHeader, secret); return nil })
		if err == nil || ctx.Err() != nil {
			return vecs, err
		}
	}
	return postEmbeddings(ctx, url, texts, func(h http.Header) error { return providers.Authorize(ctx, p, h) })
}

// embedClient is the default client with a same-origin redirect policy, so the credential never leaves its host.
func embedClient() *http.Client {
	c := *http.DefaultClient
	c.CheckRedirect = httpx.SameOriginRedirect
	return &c
}
