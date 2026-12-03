package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	verifyinspect "github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Hooks never link SQLite: a land appends to the spool; the auditq worker owns the table and publishes verdicts.json.

// defaultAuditCommand is the hand-run audit; only the worker's run of it reuses land-gate package stamps.
const defaultAuditCommand = "make audit"

// auditCommand is the full audit started on main after a promote; empty skips it (tests).
var auditCommand = defaultAuditCommand

// SwapAuditCommand sets the post-promote audit command ("" skips it) and returns a restore func, for tests.
func SwapAuditCommand(cmd string) (restore func()) {
	old := auditCommand
	auditCommand = cmd
	return func() { auditCommand = old }
}

// AuditCommandIn is the worker's audit command at dir, testing only packages without a fresh land-gate stamp.
func AuditCommandIn(ctx context.Context, dir string) string {
	if auditCommand != defaultAuditCommand {
		return auditCommand
	}
	pkgs, err := allGatePackages(ctx, dir)
	if err != nil || len(pkgs) == 0 {
		return auditCommand
	}
	key, err := verifyinspect.StampKeyer(dir, verifyinspect.GoStampGates) // one tree walk for every package
	if err != nil {
		return auditCommand
	}
	fresh := func(scope []string) bool { return verifyinspect.FreshPackageStamps(scope, key) }
	if fresh(pkgs) {
		note := fmt.Sprintf("audit: tests reused for %d packages (land gate)", len(pkgs))
		return "echo " + textutil.ShellQuote(note) + " && " + auditCommand + " SKIP_TESTS=1"
	}
	stale := slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool { return fresh([]string{p}) })
	if len(stale) == len(pkgs) {
		return auditCommand
	}
	note := fmt.Sprintf("audit: tests ran for %d packages, reused for %d (land gate)", len(stale), len(pkgs)-len(stale))
	return "echo " + textutil.ShellQuote(note) + " && " + auditCommand + " TEST_PKGS=" + textutil.ShellQuote(strings.Join(stale, " "))
}

// AuditStale is how long a queued audit with no run counts as in flight before it is reported hung.
const AuditStale = time.Hour

// AuditKeep is how long the worker keeps finished rows, markers and logs; reports skip rows within a day of it.
const AuditKeep = 7 * 24 * time.Hour

// auditHungAfter is how long a running audit's log may sit unchanged before it is reported hung.
var auditHungAfter = 20 * time.Minute

// AuditArg is the hidden verb (internal/cli/table.go) that runs the queue worker.
const AuditArg = "--internal-audit"

// auditSpawn starts the detached worker; .hookd hands the verb to claude-code beside it.
var auditSpawn = func() bool {
	self, err := paths.SelfBinary()
	return err == nil && proc.SpawnDetached(self, []string{AuditArg}, paths.StateDir(), nil)
}

// SwapAuditSpawn replaces the worker spawn and returns a restore func, for other packages' tests.
func SwapAuditSpawn(fn func() bool) (restore func()) {
	old := auditSpawn
	auditSpawn = fn
	return func() { auditSpawn = old }
}

// Audit row states.
const (
	AuditQueued  = "queued"
	AuditRunning = "running"
	AuditDone    = "done"
)

// AuditItem is one enqueued land; (SHA, Queued unix ns) is its token and the table's key, so a replay is a no-op.
type AuditItem struct {
	Repo   string `json:"repo"`
	Base   string `json:"base"`
	SHA    string `json:"sha"`
	Queued int64  `json:"queued"`
	Kind   string `json:"kind,omitempty"` // "": make audit; "test" rows were head tests (none are queued now)
	Pkgs   string `json:"pkgs,omitempty"` // a test row's space-separated go test patterns

	Lane    string `json:"lane,omitempty"`    // the landed lane, so a red run can name whose landing broke it
	Session string `json:"session,omitempty"` // the session that owned the lane: the one a culprit message goes to
}

// AuditRow is one enqueue's table row as the worker publishes it; times are unix seconds.
type AuditRow struct {
	AuditItem
	State   string   `json:"state"`
	Started int64    `json:"started,omitempty"`
	Ended   int64    `json:"ended,omitempty"`
	Log     string   `json:"log,omitempty"`
	With    []string `json:"with,omitempty"`
	Code    int      `json:"code"`
	Secs    int      `json:"secs"`
	RunHead string   `json:"run_head,omitempty"` // the commit the covering run tested (its fixed snapshot)
	Target  string   `json:"target,omitempty"`   // "": not analysed; AuditCleared: passes alone; else the culprit's failing target
}

// AuditCleared is a red run's row whose own diff, applied alone onto the newest passed head, passes.
const AuditCleared = "-"

// PassedHead is the head of the newest finished audit run of repo that exited 0 ("" when none): computed, not stored.
func PassedHead(rows []AuditRow, repo string) string {
	var head string
	var ended int64
	for _, r := range rows {
		v, ok := auditVerdict(r)
		if ok && !v.Hung && v.Code == 0 && r.Repo == repo && r.Kind == "" && r.RunHead != "" && r.Ended >= ended {
			head, ended = r.RunHead, r.Ended
		}
	}
	return head
}

// auditTarget matches an `audit:` rule line, not an `audit :=` variable assignment.
var auditTarget = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^audit\s*:($|[^=])`) })

// hasAuditTarget reports whether the repo's Makefile defines an audit target.
func hasAuditTarget(repo string) bool {
	data, err := os.ReadFile(filepath.Join(repo, "Makefile"))
	return err == nil && auditTarget().Match(data)
}

// AuditDir holds the store, the spool, the published rows, report markers and run logs.
func AuditDir() string { return filepath.Dir(paths.AuditDBPath()) }

// AuditSpool is the append-only enqueue file; appends and the worker's import both hold its lock.
func AuditSpool() string { return filepath.Join(AuditDir(), "spool.jsonl") }

func auditSnapshot() string { return filepath.Join(AuditDir(), "verdicts.json") }

func auditReportedStamp() string { return filepath.Join(AuditDir(), ".reported.stamp") }

func auditStampToken(fi os.FileInfo) string {
	return strconv.FormatInt(fi.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(fi.Size(), 10)
}

func auditSpoolEmpty() (bool, error) {
	fi, err := os.Stat(AuditSpool())
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return fi.Size() == 0, nil
}

// auditQuietMatch reports spool is absent/empty and verdicts.json matches the last quiet-reported stamp.
func auditQuietMatch() bool {
	empty, err := auditSpoolEmpty()
	if err != nil || !empty {
		return false
	}
	vfi, err := os.Stat(auditSnapshot())
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(auditReportedStamp())
	return err == nil && strings.TrimSpace(string(raw)) == auditStampToken(vfi)
}

// syncAuditReportedStamp updates or removes .reported.stamp under the spool lock.
func syncAuditReportedStamp(pending bool) {
	if pending {
		_ = os.Remove(auditReportedStamp())
		return
	}
	empty, err := auditSpoolEmpty()
	if err != nil || !empty {
		_ = os.Remove(auditReportedStamp())
		return
	}
	vfi, err := os.Stat(auditSnapshot())
	if err != nil {
		return
	}
	_ = paths.AtomicWriteNoSync(auditReportedStamp(), []byte(auditStampToken(vfi)+"\n"), 0o600)
}

// startAudit queues the audit of sha (landed by lane, owned by session) for the one worker; returns the line to print.
func startAudit(main, sha, lane, session string, force bool) string {
	if auditCommand == "" {
		return ""
	}
	if !hasAuditTarget(main) {
		return "audit: skipped, no audit target in " + main
	}
	mb, err := proc.RunGit(context.Background(), main, "merge-base", "HEAD", sha)
	if err != nil {
		return "audit: not started: merge-base: " + err.Error()
	}
	item := AuditItem{Repo: main, Base: strings.TrimSpace(mb), SHA: sha, Queued: time.Now().UnixNano(), Lane: lane, Session: session}
	running, err := queueAudit(item, force)
	switch {
	case err != nil:
		return "audit: not started: " + err.Error()
	case running:
		ensureWorker() // its worker may have died with the row in flight
		return "audit: already running or passed on " + ShortOID(sha) + " (logs in " + AuditDir() + ")"
	}
	if auditSpawn() {
		return "audit: started on " + ShortOID(sha) + " (logs in " + AuditDir() + ")"
	}
	return "audit: queued on " + ShortOID(sha) + " (logs in " + AuditDir() + ")"
}

// StartAudit queues a fresh audit of main's current head and returns the line to print.
func StartAudit(main string) string {
	sha, err := proc.RunGit(context.Background(), main, "rev-parse", "HEAD")
	if err != nil {
		return "audit: not started: rev-parse: " + err.Error()
	}
	return startAudit(main, strings.TrimSpace(sha), "", "", true)
}

// queueAudit appends item unless its sha is in flight or (without force) already passed; running reports skips.
func queueAudit(item AuditItem, force bool) (running bool, err error) {
	line, err := json.Marshal(item)
	if err != nil {
		return false, err
	}
	spool := AuditSpool()
	err = paths.WithFileLock(spool, func() error {
		rows, err := auditRows()
		if err != nil {
			return err
		}
		if running = auditInFlight(item.SHA, item.Kind, rows) || (!force && item.Kind == "" && PassedHead(rows, item.Repo) == item.SHA); running {
			return nil
		}
		_ = os.Remove(auditReportedStamp())
		if err = paths.AppendLineRepair(spool, line); err != nil {
			return err
		}
		return syncFile(spool) // "started" promises the line survives a host crash
	})
	return running, err
}

// syncFile fsyncs path and, best effort (Windows cannot), its directory, which may have just gained it.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// auditRows is the published rows plus spool lines whose token the worker has not imported; hold the spool lock.
func auditRows() ([]AuditRow, error) {
	items, err := ReadAuditSpool(AuditSpool())
	if err != nil {
		return nil, err
	}
	rows, err := readAuditSnapshot()
	if err != nil {
		return nil, err
	}
	imported := map[AuditItem]bool{}
	for _, r := range rows {
		imported[r.AuditItem] = true
	}
	for _, r := range spooled(items) {
		if !imported[r.AuditItem] {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// auditInFlight reports whether sha has a queued or running row touched within AuditStale.
func auditInFlight(sha, kind string, rows []AuditRow) bool {
	for _, r := range rows {
		if r.SHA == sha && r.Kind == kind && r.State != AuditDone && time.Since(rowTouched(r)) < AuditStale {
			return true
		}
	}
	return false
}

// rowTouched is the latest of the row's enqueue, run start and end.
func rowTouched(r AuditRow) time.Time {
	return time.Unix(max(r.Queued/int64(time.Second), r.Started, r.Ended), 0)
}

// nearPrune is true within a day of the worker's prune, which may delete the row and its marker under a reader.
func nearPrune(r AuditRow) bool { return time.Since(rowTouched(r)) > AuditKeep-24*time.Hour }

// ReadAuditSpool returns the spool's complete lines (a torn last line waits); only a missing spool is empty.
func ReadAuditSpool(file string) ([]AuditItem, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []AuditItem
	for l := range bytes.SplitAfterSeq(data, []byte("\n")) {
		if len(l) == 0 || l[len(l)-1] != '\n' {
			break
		}
		var it AuditItem
		if json.Unmarshal(l, &it) == nil && it.Repo != "" && it.SHA != "" && it.Queued > 0 {
			items = append(items, it)
		}
	}
	return items, nil
}

// spooled is items as queued rows, for the reports and in-flight checks before the worker imports them.
func spooled(items []AuditItem) []AuditRow {
	rows := make([]AuditRow, len(items))
	for i, it := range items {
		rows[i] = AuditRow{AuditItem: it, State: AuditQueued}
	}
	return rows
}

// readAuditSnapshot reads the published rows; a missing file is empty, a corrupt one is an error naming it.
func readAuditSnapshot() ([]AuditRow, error) {
	data, err := os.ReadFile(auditSnapshot())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []AuditRow
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("corrupt %s: %w", auditSnapshot(), err)
	}
	return rows, nil
}

// WriteAuditSnapshot publishes the table's rows; the worker calls it under the spool lock, so writes never reorder.
func WriteAuditSnapshot(rows []AuditRow) error {
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_ = os.Remove(auditReportedStamp())
	return paths.AtomicWrite(auditSnapshot(), data, 0o600)
}

// AuditVerdict is one sha's audit state: hung, or finished with its exit code and seconds.
type AuditVerdict struct {
	Row        AuditRow
	Hung       bool
	Code, Secs int
}

// auditVerdict decides passed / FAILED / hung for one row; ok is false while it is still running normally.
func auditVerdict(r AuditRow) (v AuditVerdict, ok bool) {
	v.Row = r
	if r.State != AuditDone {
		v.Hung = auditHung(r)
		return v, v.Hung
	}
	v.Code, v.Secs = r.Code, r.Secs
	return v, true
}

// AuditReports returns one line per finished or hung audit not yet reported, marking each reported.
func AuditReports() []string {
	if !paths.FileExists(AuditDir()) || auditQuietMatch() {
		return nil
	}
	var lines []string
	pending := false
	// under the spool lock a publication never lands between the reads and the claims; busy: the next prompt retries
	_ = paths.WithFileLockWithin(AuditSpool(), reportLockWait, func() error {
		rows, err := auditRows()
		if err == nil {
			var complete bool
			lines, complete = reportLines(rows)
			pending = slices.ContainsFunc(rows, func(r AuditRow) bool { return r.State != AuditDone })
			syncAuditReportedStamp(pending || !complete)
		}
		return err
	})
	if pending { // work with no worker left (a crash, a spawn that failed): every prompt restarts it
		ensureWorker()
	}
	return lines
}

// RespawnUnimported spawns a successor worker (ignoring cooldown) when unimported spool lines remain after unlock.
func RespawnUnimported() bool {
	pending := false
	_ = paths.WithFileLock(AuditSpool(), func() error {
		items, err := ReadAuditSpool(AuditSpool())
		if err != nil {
			return err
		}
		rows, err := readAuditSnapshot()
		if err != nil {
			return err
		}
		imported := map[AuditItem]bool{}
		for _, r := range rows {
			imported[r.AuditItem] = true
		}
		pending = slices.ContainsFunc(items, func(it AuditItem) bool { return !imported[it] })
		return nil
	})
	return pending && auditSpawn()
}

// AuditWorkerLock is the flock the one draining worker process holds; nothing it starts inherits it.
func AuditWorkerLock() string { return filepath.Join(AuditDir(), "worker.lock") }

// spawnCooldown spaces restarts, so a worker that keeps failing is not respawned by every prompt of every session.
var spawnCooldown = 15 * time.Second

// ensureWorker spawns the worker when none holds its flock and none was restarted within spawnCooldown.
func ensureWorker() bool {
	f, err := os.OpenFile(AuditWorkerLock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	stamp := filepath.Join(AuditDir(), "worker.spawn")
	spawn := paths.TryLock(f) // held for an instant: the stamp check and touch are one step across sessions
	if fi, err := os.Stat(stamp); spawn && err == nil {
		age := time.Since(fi.ModTime())
		spawn = age < 0 || age >= spawnCooldown // a stamp from the future (clock step) never blocks
	}
	if spawn {
		spawn = os.WriteFile(stamp, nil, 0o600) == nil
	}
	_ = f.Close()
	return spawn && auditSpawn()
}

// reportLockWait bounds how long a prompt hook waits for the worker's publication.
const reportLockWait = 250 * time.Millisecond

func reportLines(rows []AuditRow) ([]string, bool) {
	existing := auditMarkers()
	complete := true
	var lines []string
	for _, r := range rows {
		v, ok := auditVerdict(r)
		if !ok || nearPrune(r) || existing[filepath.Base(AuditMarker(v.Row.AuditItem))+auditMarkerExt(v)] {
			continue
		}
		claimed, err := claimAuditReport(v)
		if err != nil {
			complete = false
			continue
		}
		if !claimed {
			continue
		}
		var line string
		what := "audit"
		switch {
		case v.Hung:
			line = fmt.Sprintf("%s of %s hung in %s (no log output for %s): %s", what, ShortOID(r.SHA), r.Repo, auditHungAfter, r.Log)
		case v.Code == 0:
			line = fmt.Sprintf("%s of %s passed (%ds)", what, ShortOID(r.SHA), v.Secs)
		case r.Target == AuditCleared:
			line = fmt.Sprintf("%s of %s failed with its run but passes alone: %s", what, ShortOID(r.SHA), r.Log)
		default:
			line = fmt.Sprintf("%s of %s FAILED (exit %d) in %s: %s — fix on main now", what, ShortOID(r.SHA), v.Code, r.Repo, r.Log)
			if r.Target != "" && r.Lane != "" { // a hand-started audit has no lane to name
				line += fmt.Sprintf(" (lane %s broke %s)", r.Lane, r.Target)
			}
		}
		lines = append(lines, line+runWith(r.With))
	}
	return lines, complete
}

// ReportAuditFailure files a failed audit once per sha; a culprit's row names its landing and messages its session.
func ReportAuditFailure(it AuditItem, code int, log, target string, culprit bool) {
	what := "audit"
	subject := filepath.Base(it.Repo) + "@" + it.SHA[:min(7, len(it.SHA))]
	summary := fmt.Sprintf("%s failed (exit %d)", what, code)
	if it.Lane != "" {
		summary += fmt.Sprintf(": lane %s, session %s, commit %s, target %s", it.Lane, it.Session, ShortOID(it.SHA), target)
	}
	_, _ = ReportFailure(FailuresDir(), Failure{Kind: FailAudit, Repo: it.Repo, Log: log, Subject: subject, Summary: summary})
	if culprit && it.Session != "" {
		text := fmt.Sprintf("your landing of lane %s (commit %s) broke %s: failure %s, log %s", it.Lane, ShortOID(it.SHA), target,
			FailureID(FailAudit, subject), log)
		_, _ = PostMsg("@"+msgMember(it.Session), "audit-queue", text, nil)
	}
}

// CloseAuditFailures marks done every open audit failure of repo: a newer head just passed.
func CloseAuditFailures(repo string) {
	recs, _ := ListFailures(FailuresDir())
	for _, r := range recs {
		// an old head-test failure stays open for the owner: no audit covers its tests
		if r.Kind != FailAudit || r.Repo != repo || strings.HasPrefix(r.Subject, "head test ") {
			continue
		}
		if _, done := FailureHolder(FailuresDir(), r.ID); !done {
			_ = DoneFailure(FailuresDir(), r.ID)
		}
	}
}

// msgMember is the chat member name of a ledger session (its id or name), else the id slugged.
func msgMember(session string) string {
	for _, e := range ReadSessions(paths.ConfigDir()) {
		if e.SessionID == session || e.memberName() == session {
			return e.memberName()
		}
	}
	return paths.Slug(session, "", 64, "")
}

// AuditMarker is one enqueue's report-marker stem: a token's result never changes, so a claim needs no undo.
func AuditMarker(it AuditItem) string {
	return filepath.Join(AuditDir(), ShortOID(it.SHA)+"-"+strconv.FormatInt(it.Queued, 10))
}

// unreportedVerdict is r's verdict when it is final, not near prune and has no marker in existing yet.
func unreportedVerdict(r AuditRow, existing map[string]bool) (AuditVerdict, bool) {
	v, ok := auditVerdict(r)
	if !ok || nearPrune(r) {
		return v, false
	}
	return v, !existing[filepath.Base(AuditMarker(v.Row.AuditItem))+auditMarkerExt(v)]
}

func auditMarkerExt(v AuditVerdict) string {
	if v.Hung {
		return ".hung"
	}
	return ".reported"
}

// auditMarkers lists existing .reported and .hung marker basenames in one ReadDir so reportLines skips EEXIST opens.
func auditMarkers() map[string]bool {
	entries, err := os.ReadDir(AuditDir())
	if err != nil {
		return nil
	}
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".reported") || strings.HasSuffix(name, ".hung") {
			out[name] = true
		}
	}
	return out
}

// claimAuditReport creates v's marker exclusively; only the first caller gets true, non-EEXIST returns an error.
func claimAuditReport(v AuditVerdict) (bool, error) {
	f, err := os.OpenFile(AuditMarker(v.Row.AuditItem)+auditMarkerExt(v), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// runWith is " (run with <short>, ...)" for an audit that covered other shas, else "".
func runWith(with []string) string {
	if len(with) == 0 {
		return ""
	}
	short := make([]string, len(with))
	for i, w := range with {
		short[i] = ShortOID(w)
	}
	return " (run with " + strings.Join(short, ", ") + ")"
}

// auditHung: a run whose log is idle past auditHungAfter, or no log and untouched for longer than AuditStale.
func auditHung(r AuditRow) bool {
	if fi, err := os.Stat(r.Log); r.Log != "" && err == nil {
		return time.Since(fi.ModTime()) > auditHungAfter
	}
	return r.Queued > 0 && time.Since(rowTouched(r)) > AuditStale
}
