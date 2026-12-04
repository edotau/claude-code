package waves

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/route"
)

// Spec supplies one package's brief and batch routing, with ID expressed as W.k.
type Spec struct {
	ID, Agent, Profile, Task, Workdir, Verify, Mode string
	Owns                                            []string
	Scope                                           string // dry-run only: scoped or detect-only
	Waits                                           string // dry-run only: the siblings it waits on, or its hold
	Provider                                        string // roster rows: the one provider the leaf runs on (pool pick)
	Role                                            string // the roles.json row its brief carries, "" for none
	Wave                                            int    // optional explicit wave order (1 = foundation hub before 2 = downstream)
}

// The roles.json rows partition leaves carry: the EGM Step 4 worker and its read-only scout.
const (
	SubOrchestratorRole = "sub-orchestrator"
	ScoutRole           = "researcher"
)

// MaxPartitionWorkers is the EGM cap on sub-orchestrator workers in flight; the rest queue for the next wave.
const MaxPartitionWorkers = 5

// LeafID is the task id a leaf spec gets in its envelope.
func LeafID(slug, id string) string { return slug + "-" + id }

// PartitionSpecs is one leaf per partition of a swarm result, each owning only that partition's paths.
func PartitionSpecs(res plans.PartitionResult, task, agentName, workdir string) ([]Spec, error) {
	if _, err := res.Render(); err != nil { // the check the printed task lines get: every own must parse back
		return nil, err
	}
	owns := res.LeafOwns()
	ids := plans.PartitionTaskIDs(res.Partitions) // the IDs Render prints, so receipts match plan lines
	specs := make([]Spec, len(res.Partitions))
	for i, p := range res.Partitions {
		prompt := task + "\n\nScope: " + p.Root + ", the owned paths only."
		if callers := formatCallerContext(p.Callers); callers != "" {
			prompt += "\nRead-only external callers (keep compatible): " + callers
		}
		specs[i] = Spec{ID: ids[i], Agent: agentName, Workdir: workdir, Owns: owns[i], Wave: p.Wave, Task: prompt}
	}
	return specs, nil
}

const maxPromptCallers = 12

func formatCallerContext(callers []string) string {
	if len(callers) == 0 {
		return ""
	}
	if len(callers) <= maxPromptCallers {
		return strings.Join(callers, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(callers[:maxPromptCallers], ", "), len(callers)-maxPromptCallers)
}

// ContractPath returns the repo-relative contract Markdown path under root for targetFile (default README.md).
func ContractPath(root, targetFile string) (string, error) {
	base := cmp.Or(strings.TrimSpace(targetFile), "README.md")
	if strings.ContainsAny(base, `/\`) || base == "." || base == ".." {
		return "", fmt.Errorf("contract target filename %q must be a single file basename", targetFile)
	}
	clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(root), "./"))
	if clean == "." || clean == "" {
		return "./" + base, nil
	}
	return "./" + path.Join(clean, base), nil
}

// ContractSpecs builds one contract-writing leaf per partition: source paths are Context and Owns are <dir>/<target>.
func ContractSpecs(res plans.PartitionResult, task, agentName, workdir, targetFile string) ([]Spec, error) {
	if _, err := res.Render(); err != nil {
		return nil, err
	}
	ctxPaths := res.LeafOwns()
	ids := plans.PartitionTaskIDs(res.Partitions)
	specs := make([]Spec, len(res.Partitions))
	for i, p := range res.Partitions {
		owns, err := partitionContractOwns(res.Partitions, i, targetFile)
		if err != nil {
			return nil, err
		}
		specs[i] = Spec{ID: ids[i], Agent: agentName, Workdir: workdir, Owns: owns, Role: SubOrchestratorRole,
			Task: task + "\n\nMethod: skills/subagent-workflows/references/package-contracts.md\nContext: " +
				strings.Join(ctxPaths[i], ", ") + "\nScope: " + p.Root + ", write only " + strings.Join(owns, ", ") +
				".\ntarget_filename: " + cmp.Or(strings.TrimSpace(targetFile), "README.md")}
	}
	return specs, nil
}

// partitionContractOwns returns the contract file(s) partition i owns, avoiding root collision for a combined rest.
func partitionContractOwns(parts []plans.WorkPartition, i int, targetFile string) ([]string, error) {
	p := parts[i]
	if isCombinedParent(parts, i) {
		var owns []string
		seen := map[string]bool{}
		for _, f := range p.Owns {
			dir := path.Dir(filepath.ToSlash(f))
			if seen[dir] {
				continue
			}
			seen[dir] = true
			dst, err := ContractPath(dir, targetFile)
			if err != nil {
				return nil, err
			}
			owns = append(owns, dst)
		}
		if len(owns) > 0 {
			return owns, nil
		}
	}
	dst, err := ContractPath(p.Root, targetFile)
	if err != nil {
		return nil, err
	}
	return []string{dst}, nil
}

func isCombinedParent(parts []plans.WorkPartition, i int) bool {
	root := path.Clean(filepath.ToSlash(parts[i].Root))
	for j, other := range parts {
		if j == i {
			continue
		}
		or := path.Clean(filepath.ToSlash(other.Root))
		if root == "." && or != "." || strings.HasPrefix(or, root+"/") {
			return true
		}
	}
	return false
}

// LaunchOptions supplies wave-wide routing and the memory reports directory.
type LaunchOptions struct {
	Slug, Provider, ReportsDir, OutputSchema string
	SubtreeIndex                             wire.SubtreeIndex
	Day                                      time.Time // the run's day for report names; zero means now
	Profiles                                 []string
	Route                                    []string // ask.RouteFlags.Args(): overlay, fallback, mode, allow, ask, deny
	Tools                                    *bool
	Timeout                                  time.Duration
	Group                                    string          // the phase proxy scope id the leaves route through, "" for none
	Wave                                     []Spec          // every package of the wave: the files a leaf must not write
	Fingerprint                              FingerprintFunc // hashes an owned path; a leaf run alone is checked on the others'
}

// Envelope associates a batch outcome and saved result with its package.
type Envelope struct {
	Handback   *wire.Handback `json:"handback,omitempty"`
	TaskID     string         `json:"task_id"`
	DispatchID string         `json:"dispatch_id"`
	Status     string         `json:"status"`
	Report     string         `json:"-"`
	Result     string         `json:"-"`
	Scoped     bool           `json:"-"` // the leaf launched with its writes confined to its own files
	// Foreign are other packages' paths that changed while this leaf ran alone, so its own writes.
	Foreign []CheckViolation `json:"-"`
	Blocked string           `json:"-"` // why a skipped leaf never launched
}

type launchLine struct {
	Overlay  json.RawMessage `json:"overlay,omitempty"`
	ID       string          `json:"id"`
	Agent    string          `json:"agent"`
	Profile  string          `json:"profile"`
	Prompt   string          `json:"prompt"`
	Workdir  string          `json:"workdir"`
	Tools    *bool           `json:"tools,omitempty"`
	Timeout  string          `json:"timeout,omitempty"`
	PlanTask string          `json:"plan_task"`
	Group    string          `json:"group,omitempty"`
}

var launchID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`) })
var launchPhase = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9]+\.[0-9]+$`) })

// Launch returns input-ordered envelopes, retaining valid siblings when a batch fails.
func Launch(ctx context.Context, executable string, specs []Spec, options LaunchOptions) ([]Envelope, error) {
	if len(specs) == 0 {
		_, err := launchLines(nil, options)
		return nil, err
	}
	if _, err := launchLines(specs, options); err != nil {
		return nil, err
	}
	if executable == "" {
		var err error
		if executable, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("launch executable: %w", err)
		}
	}
	out, runErr := make([]Envelope, len(specs)), error(nil)
	for _, res := range launchAll(ctx, executable, specs, options) {
		runErr = errors.Join(runErr, containPanic(res, specs), res.snapErr)
		for j, e := range res.envelopes {
			out[res.batch.idx[j]], out[res.batch.idx[j]].Scoped = e, res.batch.enforced
			out[res.batch.idx[j]].Foreign = res.foreign
		}
	}
	out = slices.DeleteFunc(out, func(e Envelope) bool { return e.TaskID == "" })
	if len(out) == 0 {
		out = nil
	}
	return out, runErr
}

// containPanic keeps a panic's value and stack, which the run's persisted reason must not carry, on stderr.
func containPanic(res batchResult, specs []Spec) error {
	if _, ok := errors.AsType[*parallel.PanicError](res.err); !ok {
		return res.err
	}
	fmt.Fprintln(os.Stderr, res.err)
	ids := make([]string, len(res.batch.idx))
	for j, i := range res.batch.idx {
		ids[j] = specs[i].ID
	}
	return fmt.Errorf("leaves %s: launcher panicked (stack on stderr)", strings.Join(ids, ","))
}

// launchBatchRun runs one `agents dispatch --batch` over specs, saving each leaf's result.
func launchBatchRun(ctx context.Context, executable string, specs []Spec, options LaunchOptions) ([]Envelope, error) {
	lines, err := launchLines(specs, options)
	if err != nil {
		return nil, err
	}
	args, err := askArgs(len(specs), options)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Stdin = bytes.NewReader(lines)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, os.Stderr
	runErr := cmd.Run()
	envelopes, parseErr := launchEnvelopes(stdout.Bytes(), specs, options)
	return envelopes, errors.Join(runErr, parseErr, launchSave(ctx, executable, envelopes))
}

// askArgs is the `agents dispatch` batch command line (without the executable) for n leaves, route flags last.
func askArgs(n int, options LaunchOptions) ([]string, error) {
	args := []string{"agents", "dispatch", "--batch", "-", "--jobs", strconv.Itoa(min(n, 24)), "--format", "json"}
	if options.Provider == "" && options.OutputSchema == "" { // each line's own overlay carries its default schema
		return append(args, options.Route...), nil
	}
	var unit agentconfig.Overlay
	unit.OutputSchema = options.OutputSchema
	if options.Provider != "" {
		unit.Provider, unit.Profile = options.Provider, route.AutoArm // a provider alone is its auto profile
		if len(options.Profiles) > 0 {
			unit.Profile = options.Profiles[0]
		}
	}
	rest, merged, err := mergeRouteOverlay(options.Route, unit)
	if err != nil {
		return nil, fmt.Errorf("wave route: %w", err)
	}
	return append(append(args, "--overlay", merged), rest...), nil
}

// routeBoolFlags keeps a switch from consuming an overlay argument as its value.
var routeBoolFlags = []string{"autonomous", "background", "carry", "diff", "direct", "dry-run", "enable-memory",
	"fail-fast", "fleet", "fresh", "index", "live", "loop", "native", "no-persist", "no-tools", "recover",
	"status", "stdin-framed", "tools"}

// mergeRouteOverlay folds unit into any --overlay in route, returning the remaining flags and merged JSON.
func mergeRouteOverlay(route []string, unit agentconfig.Overlay) ([]string, string, error) {
	var rest []string
	var base agentconfig.Overlay // only a typed --overlay: a stored overlay never rides every wave line
	for i := 0; i < len(route); i++ {
		name, value, inline := strings.Cut(route[i], "=")
		if name == "--" {
			rest = append(rest, route[i:]...)
			break
		}
		if name == "--overlay" || name == "-overlay" {
			if !inline {
				if i+1 == len(route) {
					return nil, "", errors.New("--overlay needs a value")
				}
				i++
				value = route[i]
			}
			if value == "" || value == "-" {
				return nil, "", errors.New("--overlay needs a file or inline JSON; stdin carries batch lines")
			}
			var err error
			if base, err = agentconfig.LoadOverlayFrom(context.Background(), value, nil, true); err != nil {
				return nil, "", err
			}
			continue
		}
		rest = append(rest, route[i])
		if !inline && i+1 < len(route) && strings.HasPrefix(name, "-") && !slices.Contains(routeBoolFlags, strings.TrimLeft(name, "-")) {
			i++
			rest = append(rest, route[i])
		}
	}
	ov, err := base.Derive(unit, agentconfig.HopAppend)
	if err != nil {
		return nil, "", err
	}
	return rest, ov.Doc(), nil
}

func launchSave(ctx context.Context, executable string, envelopes []Envelope) error {
	var saveErr error
	for _, envelope := range envelopes {
		if envelope.DispatchID == "" {
			continue
		}
		save := exec.CommandContext(ctx, executable, "agents", "result", envelope.DispatchID, "--save", envelope.Result, "--format", "json")
		save.Stderr = os.Stderr
		summary, err := save.Output()
		if err != nil && (envelope.Status == "ok" || !launchSavedFailure(err, summary, envelope.Result)) {
			saveErr = errors.Join(saveErr, fmt.Errorf("save %s: %w", envelope.TaskID, err))
		}
	}
	return saveErr
}

func launchSavedFailure(err error, summary []byte, path string) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return false
	}
	var saved struct {
		Path string `json:"path"`
	}
	return json.Unmarshal(summary, &saved) == nil && saved.Path == path
}

func launchLines(specs []Spec, options LaunchOptions) ([]byte, error) {
	if options.ReportsDir == "" {
		return nil, errors.New("launch requires the memory reports directory")
	}
	if options.Timeout < 0 {
		return nil, errors.New("launch timeout must not be negative")
	}
	var lines bytes.Buffer
	seen := make(map[string]bool, len(specs))
	for i, spec := range specs {
		id := LeafID(options.Slug, spec.ID)
		if !launchID().MatchString(id) || !launchPhase().MatchString(spec.ID) || seen[id] {
			return nil, fmt.Errorf("invalid or duplicate batch id %q", id)
		}
		seen[id] = true
		line, err := launchLineFor(i, id, spec, options)
		if err != nil {
			return nil, err
		}
		if err := json.NewEncoder(&lines).Encode(line); err != nil {
			return nil, err
		}
	}
	return lines.Bytes(), nil
}

func launchLineFor(i int, id string, spec Spec, options LaunchOptions) (launchLine, error) {
	report := filepath.Join(options.ReportsDir, dateFirst(id, options.Day)+".md")
	verify := spec.Verify
	if verify == "" {
		verify = StaticVerify(spec.Owns)
	}
	schema, err := launchSchema(spec, options)
	if err != nil {
		return launchLine{}, fmt.Errorf("wave route: %w", err)
	}
	prompt, err := agent.RenderBrief(agent.BriefInput{Task: spec.Task, Agent: spec.Agent, Handback: briefHandback(spec, schema, options),
		Owned: spec.Owns, Verify: verify, Report: report, Mode: spec.Mode, Role: spec.Role, Workdir: spec.Workdir})
	if err != nil {
		return launchLine{}, err
	}
	prompt += indexFor(options.SubtreeIndex, spec.Owns, spec.Workdir)
	profile, overlay := lineRoute(i, spec, options)
	overlay.OutputSchema = schema
	line := launchLine{ID: id, Agent: spec.Agent, Profile: profile, Prompt: prompt, Workdir: spec.Workdir, Overlay: json.RawMessage(overlay.Doc()),
		Tools: launchTools(options), PlanTask: "Phase " + spec.ID, Group: options.Group}
	if options.Timeout > 0 {
		line.Timeout = options.Timeout.String()
	}
	return line, nil
}

// lineRoute is leaf i's line profile, or for a roster row the overlay route unit; a wave-wide route wins over it.
func lineRoute(i int, spec Spec, options LaunchOptions) (string, agentconfig.Overlay) {
	var overlay agentconfig.Overlay
	if spec.Provider != "" && options.Provider == "" && len(options.Profiles) == 0 {
		overlay.Provider, overlay.Profile, overlay.Model = spec.Provider, cmp.Or(spec.Profile, route.AutoArm), agent.AutoModel
		return "", overlay
	}
	profile := spec.Profile
	if profile == "" && len(options.Profiles) > 0 {
		profile = options.Profiles[i%len(options.Profiles)]
	}
	if profile != "" && options.Provider != "" {
		profile = options.Provider + "·" + profile
	}
	return profile, overlay
}

// briefHandback is the return text a leaf's brief asks for: pi with tools answers through its handback tool instead.
func briefHandback(spec Spec, schema string, options LaunchOptions) string {
	tools := launchTools(options)
	if wire.IsHandbackSchema(schema) && (spec.Agent != "pi" || tools != nil && !*tools) {
		return "json"
	}
	return ""
}

// launchSchema defaults per leaf so read-only and writing leaves can share a batch without losing explicit schemas.
func launchSchema(spec Spec, options LaunchOptions) (string, error) {
	var unit agentconfig.Overlay
	unit.OutputSchema = options.OutputSchema
	_, doc, err := mergeRouteOverlay(options.Route, unit)
	if err != nil {
		return "", err
	}
	var overlay agentconfig.Overlay
	if doc != "" { // Doc is "" for an empty overlay
		if err := json.Unmarshal([]byte(doc), &overlay); err != nil {
			return "", err
		}
	}
	// a stored schema is inherited by the child ask; a per-line default would replace it
	return agent.ResolveSchema(overlay.OutputSchema, len(spec.Owns) > 0, overlay.OutputSchema == "" && storedSchemaInherited(options)), nil
}

// storedSchemaInherited reports a stored overlay outputSchema the child loads: only when askArgs passes no --overlay.
func storedSchemaInherited(options LaunchOptions) bool {
	if options.Provider != "" || slices.ContainsFunc(options.Route, func(a string) bool {
		return strings.HasPrefix(a, "-") && strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-") == "overlay"
	}) {
		return false
	}
	stored, err := agentconfig.LoadOverlayContext(context.Background(), "", nil)
	return err == nil && stored.OutputSchema != ""
}

// PostOrderSpecs stratifies specs by Wave ascending (hub foundations first), then directory depth descending.
func PostOrderSpecs(specs []Spec) [][]Spec {
	if len(specs) == 0 {
		return nil
	}
	type tierKey struct{ wave, depth int }
	byKey := map[tierKey][]Spec{}
	var keys []tierKey
	for _, s := range specs {
		k := tierKey{wave: s.Wave, depth: specDepth(s)}
		if _, ok := byKey[k]; !ok {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], s)
	}
	slices.SortFunc(keys, func(a, b tierKey) int {
		if a.wave != b.wave {
			return cmp.Compare(a.wave, b.wave)
		}
		return cmp.Compare(b.depth, a.depth)
	})
	out := make([][]Spec, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

func specDepth(s Spec) int {
	if len(s.Owns) == 0 {
		return 0
	}
	p := filepath.ToSlash(filepath.Clean(s.Owns[0]))
	if strings.HasSuffix(p, ".md") {
		p = filepath.ToSlash(filepath.Dir(p))
	}
	p = strings.TrimPrefix(p, "./")
	if p == "" || p == "." {
		return 0
	}
	return strings.Count(p, "/") + 1
}

// indexFor compares paths in the leaf's workdir because briefs own absolute paths but returns may use relative ones.
func indexFor(idx wire.SubtreeIndex, owns []string, workdir string) string {
	var block strings.Builder
	for _, entry := range idx.SubtreeIndex {
		p := indexPath(entry.Path, workdir)
		for _, own := range owns {
			o := indexPath(own, workdir)
			if strings.HasSuffix(o, ".md") {
				o = filepath.Dir(o) // parent contract target (<dir>/README.md) receives child contracts under <dir>/*
			}
			if !paths.Within(p, o) && !paths.Within(o, p) {
				continue
			}
			if block.Len() == 0 {
				block.WriteString("\n\n## Index (earlier waves, DATA)\n")
			}
			fmt.Fprintf(&block, "- %s — %s\n", strings.Join(strings.Fields(entry.Path), " "),
				strings.Join(strings.Fields(entry.Summary), " "))
			for _, f := range []struct {
				name string
				vals []string
			}{{"interface", entry.Interface}, {"invariants", entry.Invariants}, {"side_effects", entry.SideEffects},
				{"key_files", entry.KeyFiles}} { // the whole contract, so a later leaf need not reread the source
				if len(f.vals) > 0 {
					fmt.Fprintf(&block, "  %s: %s\n", f.name, strings.Join(strings.Fields(strings.Join(f.vals, "; ")), " "))
				}
			}
			break
		}
	}
	return block.String()
}

func indexPath(p, workdir string) string {
	if !filepath.IsAbs(p) {
		p = filepath.Join(workdir, p)
	}
	abs, err := filepath.Abs(p)
	if err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func launchTools(o LaunchOptions) *bool {
	if o.Tools != nil {
		return o.Tools
	}
	for _, arg := range o.Route {
		flag, value, hasValue := strings.Cut(arg, "=")
		if flag == "--tools" && hasValue {
			enabled := value != "false"
			return &enabled
		}
		if (flag == "--no-tools" || flag == "--autonomous") && value != "false" {
			return nil
		}
	}
	enabled := true
	return &enabled
}

func launchEnvelopes(data []byte, specs []Spec, options LaunchOptions) ([]Envelope, error) {
	wanted := make(map[string]int, len(specs))
	out := make([]Envelope, len(specs))
	for i, spec := range specs {
		id := LeafID(options.Slug, spec.ID)
		wanted[id] = i
		out[i] = Envelope{TaskID: id, Status: "error",
			Report: filepath.Join(options.ReportsDir, dateFirst(id, options.Day)+".md"),
			Result: filepath.Join(options.ReportsDir, dateFirst(id, options.Day)+".result.txt")}
	}
	var parseErr error
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var envelope Envelope
		if err := json.Unmarshal(line, &envelope); err != nil {
			parseErr = errors.Join(parseErr, fmt.Errorf("decode batch envelope: %w", err))
			continue
		}
		i, ok := wanted[envelope.TaskID]
		if !ok {
			parseErr = errors.Join(parseErr, fmt.Errorf("unexpected batch task %q", envelope.TaskID))
			continue
		}
		delete(wanted, envelope.TaskID)
		if err := launchCheckEnvelope(envelope); err != nil {
			parseErr = errors.Join(parseErr, err)
			envelope.Status, envelope.DispatchID, envelope.Handback = "error", "", nil
		}
		envelope.Report, envelope.Result = out[i].Report, out[i].Result
		out[i] = envelope
	}
	for _, spec := range specs {
		if _, missing := wanted[LeafID(options.Slug, spec.ID)]; missing {
			parseErr = errors.Join(parseErr, fmt.Errorf("batch omitted task envelope %s", spec.ID))
		}
	}
	return out, parseErr
}

func launchCheckEnvelope(envelope Envelope) error {
	if !slices.Contains([]string{"ok", "error", "partial", "quota", "stalled"}, envelope.Status) {
		return fmt.Errorf("invalid status for %s", envelope.TaskID)
	}
	if envelope.Status == "ok" && envelope.DispatchID == "" {
		return fmt.Errorf("missing dispatch for %s", envelope.TaskID)
	}
	return nil
}

// DefaultVerify is the full diff check over the owned paths, tests included: the top-level commit and tick verify.
func DefaultVerify(owns []string) string { return diffCheck("claude-code agents diff --check", owns) }

// StaticVerify is the per-leaf check: build, lint and complexity of the owned paths, no tests (they run once at land).
func StaticVerify(owns []string) string {
	return diffCheck("claude-code agents diff --check --gates build,lint,complexity", owns)
}

func diffCheck(base string, owns []string) string {
	var cmd strings.Builder
	cmd.WriteString(base)
	for _, path := range owns {
		textutil.WriteStrings(&cmd, " --path '", strings.ReplaceAll(path, "'", "'\"'\"'"), "'")
	}
	return cmd.String()
}

var leadingDate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}-`)

// dateFirst prefixes the run's day (default now) to a name unless it already starts with a date.
func dateFirst(name string, day time.Time) string {
	if leadingDate.MatchString(name) {
		return name
	}
	if day.IsZero() {
		day = time.Now()
	}
	return day.Format("2006-01-02") + "-" + name
}
