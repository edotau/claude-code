package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/router"
)

const (
	quotaTTL     = 10 * time.Minute // each read spawns agy, which signs in through the keychain
	quotaTimeout = 20 * time.Second
	// quotaStaleMax bounds how old a disk-cached /usage read CheckCached still serves.
	quotaStaleMax = 20 * time.Minute
	// LowQuotaPct is the remaining percent under which a pool or model limit draws a warning.
	LowQuotaPct   = 15.0
	googleAccount = "google·antigravity"
	// agy names its pools in /usage output; a model belongs to the pool its id prefix says.
	geminiPool = "Gemini Models"
	otherPool  = "Claude and GPT models"
)

// QuotaRow is one `agy -p "/usage"` line: a pool's or a single model's limit, percent remaining, and its reset.
type QuotaRow struct {
	Pool      string    `json:"pool"`
	Limit     string    `json:"limit"`
	Remaining float64   `json:"remaining_percent"`
	Reset     time.Time `json:"reset,omitzero"`
}

// quotaRun reads agy's /usage (spends no quota) through a quotaTTL file cache; a var so tests never reach agy.
var quotaRun = func(ctx context.Context) ([]byte, error) { return diskCached(ctx, runAgyUsage) }

func runAgyUsage(ctx context.Context) ([]byte, error) {
	bin, err := paths.AgentBin("agy")
	if err != nil {
		return nil, err
	}
	spec := agent.EnvSpec{Mode: agent.EnvAgent, Agent: "gemini", Keep: []string{"GOOGLE_APPLICATION_CREDENTIALS"}}
	return agent.ProbeCLI(agent.ProbeContext(ctx, "gemini"), bin, spec, false, "-p", "/usage", "--output-format", "json", "--print-timeout", "20s")
}

// diskCached shares one /usage read across short-lived processes (each hook run is one) for quotaTTL.
func diskCached(ctx context.Context, run func(context.Context) ([]byte, error)) ([]byte, error) {
	valid := func(b []byte) ([]byte, error) {
		if len(ParseQuotas(usageText(b))) == 0 {
			return nil, os.ErrInvalid
		}
		return b, nil
	}
	cache := paths.DiskTTL[[]byte]{
		Name: "gemini-usage", Path: usageCachePath(), TTL: quotaTTL,
		Decode: valid, Encode: valid,
	}
	return cache.Get(ctx, run)
}

// usageCachePath is the disk cache of agy's /usage reply.
func usageCachePath() string { return filepath.Join(paths.StateDir(), "agy-usage.json") }

// CheckCached is Check from the disk cache up to quotaStaleMax old, never spawning agy; an error means no usable read.
func CheckCached(_ context.Context, model string, now time.Time) (ModelQuota, error) {
	file := usageCachePath()
	st, err := os.Stat(file)
	if err != nil {
		return ModelQuota{}, errors.New("no recent agy usage cache")
	}
	// a future mtime (clock change) would otherwise pass the bound forever
	if age := quotaNow().Sub(st.ModTime()); age < 0 || age >= quotaStaleMax {
		return ModelQuota{}, errors.New("no recent agy usage cache")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return ModelQuota{}, err
	}
	rows := ParseQuotas(usageText(b))
	if len(rows) == 0 {
		return ModelQuota{}, errors.New("agy usage cache has no rows")
	}
	return statusFor(rows, model, now), nil
}

var (
	quotaNow  = time.Now
	quotaMemo = paths.NewMemo[struct{}, quotaRead]("gemini-quota")
	// quotaFetchMu serializes fetches with freshQuotas' invalidation, as the old cache mutex did.
	quotaFetchMu sync.Mutex
)

type quotaRead struct {
	rows   []QuotaRow
	out    []byte
	runErr error
}

// Quotas caches agy's /usage for quotaTTL, including failures so a dead binary costs one timeout per TTL.
func Quotas(ctx context.Context) ([]QuotaRow, error) {
	u, err := readUsage(ctx)
	return u.rows, err
}

// UsageOutput is agy's raw /usage JSON from the same cached read Quotas uses, so one run serves both.
func UsageOutput(ctx context.Context) ([]byte, error) {
	u, _ := readUsage(ctx)
	return u.out, u.runErr
}

func readUsage(ctx context.Context) (quotaRead, error) {
	return quotaMemo.Do(struct{}{}, func(quotaRead, error) time.Duration { return quotaTTL },
		func() (quotaRead, error) { return fetchUsage(ctx) })
}

func fetchUsage(ctx context.Context) (quotaRead, error) {
	quotaFetchMu.Lock()
	defer quotaFetchMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	out, runErr := quotaRun(ctx)
	rows := ParseQuotas(usageText(out))
	err := runErr
	switch {
	case len(rows) > 0:
		err = nil
	case NoAccountQuota(out, runErr):
		return quotaRead{out: out, runErr: runErr}, nil
	case err != nil:
		err = fmt.Errorf("agy usage unavailable: %s", textutil.FirstLine(err.Error()))
	default:
		err = errors.New("agy usage unavailable: " + textutil.TruncateRunes(textutil.FirstLine(strings.TrimSpace(string(usageText(out)))), 60))
	}
	return quotaRead{rows: rows, out: out, runErr: runErr}, err
}

// NoAccountQuota reports agy's exit-2 /usage or /quota response on an API key (no account quota, not a failure).
func NoAccountQuota(out []byte, err error) bool {
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 2 {
		return true
	}
	if err != nil && strings.HasSuffix(strings.TrimSpace(err.Error()), "exit status 2") && exitTwoBoundary(strings.TrimSpace(err.Error())) {
		return true
	}
	low := strings.ToLower(string(usageText(out)))
	return strings.Contains(low, "no account quota")
}

// exitTwoBoundary reports whether s, already ending in "exit status 2", has no text glued before it.
func exitTwoBoundary(s string) bool {
	p := strings.TrimSuffix(s, "exit status 2")
	return p == "" || strings.HasSuffix(p, " ") || strings.HasSuffix(p, ":")
}

// UsageBucket is one rate-limit bucket inside an agy usage group; disabled buckets carry no numbers.
type UsageBucket struct {
	Window        string  `json:"window"`
	RemainingFrac float64 `json:"remaining_fraction"`
	ResetTime     string  `json:"reset_time"`
	Disabled      bool    `json:"disabled"`
}

// UsageGroup is one named group of buckets ("Gemini Models", "Claude and GPT models", ...).
type UsageGroup struct {
	Name    string        `json:"name"`
	Buckets []UsageBucket `json:"buckets"`
}

// UsageReply is agy -p "/usage" --output-format json: the limits as tab-separated text and as typed groups.
type UsageReply struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Command  struct {
		Name string `json:"name"`
		Data struct {
			Groups []UsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// parseUsageLine decodes one JSON object; ok is false unless it is a SUCCESS reply.
func parseUsageLine(b []byte) (res UsageReply, ok bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &res) != nil || res.Status != "SUCCESS" {
		return UsageReply{}, false
	}
	return res, true
}

// ParseUsageReply is agy's SUCCESS usage reply, the whole output or a JSON line; a "usage" command beats a bare one.
func ParseUsageReply(out []byte) (UsageReply, bool) {
	var bare UsageReply
	found := false
	// consider reports a usage-command reply; a bare reply (no command block, text grid in "response") is remembered.
	consider := func(res UsageReply, ok bool) bool {
		if !ok {
			return false
		}
		if res.Command.Name == "usage" {
			return true
		}
		if !found && res.Command.Name == "" && res.Response != "" {
			bare, found = res, true
		}
		return false
	}
	res, ok := parseUsageLine(out)
	if consider(res, ok) {
		return res, true
	}
	if bytes.IndexByte(out, '\n') >= 0 {
		for line := range bytes.SplitSeq(out, []byte("\n")) {
			res, ok := parseUsageLine(line)
			if consider(res, ok) {
				return res, true
			}
		}
	}
	return bare, found
}

// usageText is the "response" text of agy's reply, any JSON object's as fallback; other output passes through.
func usageText(out []byte) []byte {
	if res, ok := ParseUsageReply(out); ok {
		return []byte(res.Response)
	}
	var lenient struct {
		Response string `json:"response"`
	}
	if t := bytes.TrimSpace(out); len(t) > 0 && t[0] == '{' && json.Unmarshal(t, &lenient) == nil && lenient.Response != "" {
		return []byte(lenient.Response)
	}
	return out
}

// ParseQuotas reads the tab-separated /usage lines; any line without a "NN%" third field is skipped.
func ParseQuotas(out []byte) []QuotaRow {
	var rows []QuotaRow
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		pool, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		limit, rest, ok := strings.Cut(rest, "\t")
		if !ok {
			continue
		}
		percent, reset, hasReset := strings.Cut(rest, "\t")
		pct, ok := strings.CutSuffix(strings.TrimSpace(percent), "%")
		v, err := strconv.ParseFloat(pct, 64)
		if !ok || err != nil || !(v >= 0 && v <= 100) {
			continue
		}
		r := QuotaRow{Pool: strings.TrimSpace(pool), Limit: strings.TrimSpace(limit), Remaining: v}
		if hasReset {
			reset, _, _ = strings.Cut(reset, "\t")
			r.Reset, _ = time.Parse(time.RFC3339, strings.TrimSpace(reset))
		}
		rows = append(rows, r)
	}
	return rows
}

// perModel is a limit named for one model ("Gemini 4 Argon Weekly Limit" under pool "Gemini 4 Argon").
func (r QuotaRow) perModel() bool { return r.Pool != "" && strings.HasPrefix(r.Limit, r.Pool+" ") }

// Model is the one catalog model a per-model limit names; false for a pool limit or an unknown model.
func (r QuotaRow) Model() (string, bool) {
	if !r.perModel() {
		return "", false
	}
	id, _, ok := models.Resolve(strings.ReplaceAll(strings.ToLower(r.Pool), " ", "-"))
	return id, ok
}

// Line is the row as one terminal line of at most 80 characters, the reset in local time.
func (r QuotaRow) Line() string {
	limit := strings.TrimSuffix(strings.TrimPrefix(r.Limit, r.Pool+" "), " Remaining")
	reset := "no reset time"
	if !r.Reset.IsZero() {
		reset = "resets " + r.Reset.Local().Format("2006-01-02 15:04")
	}
	return textutil.TruncateRunes(fmt.Sprintf("%-39s %3.0f%% left  %s", r.Pool+" · "+limit, r.Remaining, reset), 80)
}

// quotaKey is model's catalog id without an effort suffix, wire prefix or [1m].
func quotaKey(model string) string {
	if base, _, ok := agentid.SplitNativeEffort(model); ok {
		model = base
	}
	return models.ModelKey(model)
}

func poolOf(key string) string {
	switch {
	case strings.HasPrefix(key, "gemini-"):
		return geminiPool
	case strings.HasPrefix(key, "claude-"), strings.HasPrefix(key, "gpt-"):
		return otherPool
	}
	return ""
}

// rowsFor are the limits model draws on: its own per-model limits plus its pool's.
func rowsFor(rows []QuotaRow, model string) []QuotaRow {
	key := quotaKey(model)
	var own, pool []QuotaRow
	for _, r := range rows {
		if m, ok := r.Model(); ok {
			if m == key {
				own = append(own, r)
			}
		} else if !r.perModel() && r.Pool == poolOf(key) {
			pool = append(pool, r)
		}
	}
	return append(own, pool...)
}

// ModelQuota is what the limits say about one model: its pool, the lowest percent left, a hold, the closest warning.
type ModelQuota struct {
	Pool      string
	Left      float64
	HeldUntil time.Time
	Low       *QuotaRow
	HoldErr   error // the mark could not be written; the status itself stands
}

func statusFor(rows []QuotaRow, model string, now time.Time) ModelQuota {
	limits := rowsFor(rows, model)
	if len(limits) == 0 {
		return ModelQuota{}
	}
	q := ModelQuota{Pool: limits[0].Pool, Left: 100}
	for _, r := range limits {
		q.Left = min(q.Left, r.Remaining)
		switch {
		case r.Remaining == 0 && r.Reset.After(now):
			if r.Reset.After(q.HeldUntil) {
				q.HeldUntil = r.Reset
			}
		case r.Remaining > 0 && r.Remaining < LowQuotaPct && (q.Low == nil || r.Remaining < q.Low.Remaining):
			q.Low = &r
		}
	}
	return q
}

// Note is the resolve note: the pool's remaining percent and, on a 0% limit, when the hold ends.
func (q ModelQuota) Note() string {
	if q.Pool == "" {
		return ""
	}
	s := fmt.Sprintf("%s %.0f%% left", q.Pool, q.Left)
	if !q.HeldUntil.IsZero() {
		s += "; held until " + q.HeldUntil.Local().Format("2006-01-02 15:04")
	}
	return s
}

// Warning is one line when a 5-hour or weekly limit of the model is under LowQuotaPct, else "".
func (q ModelQuota) Warning() string {
	if q.Low == nil {
		return ""
	}
	return "warning: google quota low: " + q.Low.Line()
}

// Check holds each 0% limit's models (model's pool, each per-model limit's own) and returns model's status.
func Check(ctx context.Context, model string, now time.Time) (ModelQuota, error) {
	rows, err := Quotas(ctx)
	if err != nil {
		return ModelQuota{}, err
	}
	if len(resetHolds(rows, now)) > 0 && !usageNewerThanState() {
		// A cached read cannot release a hold that may be newer than it: read usage again, once.
		if fresh, ferr := freshQuotas(ctx); ferr == nil {
			rows = fresh
		}
	}
	q := statusFor(rows, model, now)
	q.HoldErr = errors.Join(releaseResetHolds(rows, now), holdZeroLimits(rows, model, now))
	return q, nil
}

// freshQuotas drops the process and disk caches and reads agy's /usage again.
func freshQuotas(ctx context.Context) ([]QuotaRow, error) {
	quotaFetchMu.Lock() // waits out a fetch in flight, whose disk write would otherwise land after the removal
	quotaMemo.Drop()
	_ = os.Remove(usageCachePath())
	quotaFetchMu.Unlock()
	return Quotas(ctx)
}

// resetHolds are the live holds whose model the limits now show above 0% with no reset pending.
func resetHolds(rows []QuotaRow, now time.Time) map[string]time.Time {
	out := map[string]time.Time{}
	for key, held := range router.LoadState()[googleAccount].ModelDead {
		if q := statusFor(rows, key, now); held.After(now) && q.Pool != "" && q.Left > 0 && q.HeldUntil.IsZero() {
			out[key] = held
		}
	}
	return out
}

// releaseResetHolds drops each live hold whose model the limits now show above 0%: the limit reset early.
func releaseResetHolds(rows []QuotaRow, now time.Time) error {
	if !usageNewerThanState() { // a hold written after this usage read (a fresh 429) must stand
		return nil
	}
	var errs []error
	for key, held := range resetHolds(rows, now) {
		ran, err := router.ClearModelDead(googleAccount, key, held)
		if err == nil && !ran {
			err = errors.New("route state lock busy")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("release %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// usageNewerThanState reports the cached /usage read postdating every route-state write, so no hold is newer than it.
func usageNewerThanState() bool {
	usage, err := os.Stat(usageCachePath())
	if err != nil {
		return false
	}
	state, err := os.Stat(router.StatePath())
	return err != nil || usage.ModTime().After(state.ModTime())
}

// holdZeroLimits marks quota-dead each model whose limits are at 0% with a reset time ahead, a pool's models all.
func holdZeroLimits(rows []QuotaRow, model string, now time.Time) error {
	keys := map[string]bool{quotaKey(model): true}
	for _, id := range models.AgentModels("gemini") {
		keys[id] = true
	}
	for _, r := range rows {
		if m, ok := r.Model(); ok {
			keys[m] = true
		}
	}
	var errs []error
	state := router.LoadState()
	for key := range keys {
		until := statusFor(rows, key, now).HeldUntil
		if until.IsZero() || state[googleAccount].ModelDead[key].Compare(until) >= 0 {
			continue
		}
		ran, err := router.MarkModelDead(googleAccount, key, until, now)
		if err == nil && !ran {
			err = errors.New("route state lock busy")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("hold %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}
