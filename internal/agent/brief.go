package agent

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/platform/severity"
)

// BriefInput supplies the authored task and the leaf's execution contract.
type BriefInput struct {
	Task       string
	Agent      string
	Role       string
	Owned      []string
	Objective  string
	Context    string
	Method     string
	Acceptance string
	Report     string
	Verify     string
	Mode       string
	// Workdir is the dispatch target dir the instruction index resolves against; "" uses the current dir.
	Workdir string
	// PlanTask is the plan task id the header's `Task:` line carries; Tier is one of TierNames.
	PlanTask, Tier string
	// Fix is the review fix bar the Fix: header line carries; zero omits the line.
	Fix severity.Bar
	// CodeMode is the target run's code mode; nil reads the rendering session's CODEMODE.
	CodeMode *bool
	// Handback is how the return contract is asked: "tool", "json" or "" (the tool for pi, none otherwise).
	Handback string
}

// BriefRole is one row of the embedded role table (internal/assets/brief/roles.json).
type BriefRole struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Mode      string   `json:"mode"`
	Method    string   `json:"method"`
	ReadOnly  bool     `json:"read_only"`
	Objective string   `json:"objective"`
	Rules     []string `json:"rules"`
	Extra     string   `json:"extra"`
}

var roleTable = sync.OnceValue(func() []BriefRole {
	var rs []BriefRole
	if err := json.Unmarshal(assets.RoleTable(), &rs); err != nil {
		panic("brief: role table: " + err.Error()) // an embedded file: a build defect, never user input
	}
	return rs
})

// RoleIDs lists the role ids `agents brief --role` accepts, in table order.
func RoleIDs() []string {
	table := roleTable()
	ids := make([]string, len(table))
	for i, r := range table {
		ids[i] = r.ID
	}
	return ids
}

// RoleByID returns the embedded role with id, or false when unknown.
func RoleByID(id string) (BriefRole, bool) {
	for _, r := range roleTable() {
		if r.ID == id {
			return r, true
		}
	}
	return BriefRole{}, false
}

// IsReadOnly reports whether input resolves to a read-only Mode: header.
func (input BriefInput) IsReadOnly() bool {
	mode := strings.TrimSpace(input.Mode)
	if mode == "" && input.Role != "" {
		if r, ok := RoleByID(input.Role); ok {
			mode = strings.TrimSpace(r.Mode)
		}
	}
	return strings.HasPrefix(mode, "read-only")
}

// ReviewLoopRule is the standing rule every code-writing dispatch carries.
var ReviewLoopRule = assets.ReviewLoop()

// reviewLoopBlock is what WithReviewLoop appends; a replayed prompt drops it so each run decides again.
var reviewLoopBlock = "\n\n" + ReviewLoopRule + "\n"

// WithoutReviewLoop is prompt minus the appended rule: what replay, cutoff keys and task classification read.
func WithoutReviewLoop(prompt string) string { return strings.ReplaceAll(prompt, reviewLoopBlock, "") }

// MarkReviewLoop flags a code-writing candidate by its typed inputs and adds the rule when the first hop can write.
func MarkReviewLoop(req RunOptions) RunOptions {
	req.ReviewLoop = reviewLoopCandidate(req)
	req.Prompt = WithReviewLoop(req)
	return req
}

// reviewLoopCandidate is a dispatch whose own flags and brief ask for code: tools, no read-only brief, no rubric.
func reviewLoopCandidate(req RunOptions) bool {
	p := WithoutReviewLoop(req.Prompt)
	return req.Tools && !req.NoTools && !IsReadOnlyBrief(p) && req.Rubric == "" &&
		!strings.HasPrefix(p, rubricLead) && !answerOnly(p) // a rubric run is a review, kept so on replay
}

// answerOnlyMax is the brief length under which a plain question or reply-style ask writes no code.
const answerOnlyMax = 200

var answerLeadRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^\W*(reply|say|answer|respond|echo|print|what|which|who|where|why|how many|explain|summari[sz]e)\b`)
})

// answerOnly is a short brief that opens as a question or a reply request and has no edit wording or file path.
func answerOnly(brief string) bool {
	b := strings.TrimSpace(brief)
	return len(b) < answerOnlyMax && answerLeadRe().MatchString(b) && !editRe().MatchString(b) && !fileTaskRe().MatchString(b)
}

// WithReviewLoop is req.Prompt plus ReviewLoopRule, once, when the run can write code.
func WithReviewLoop(req RunOptions) string {
	p := WithoutReviewLoop(req.Prompt)
	if strings.Contains(p, ReviewLoopRule) || !reviewLoopCandidate(req) || !writesCode(req) {
		return p
	}
	return p + reviewLoopBlock
}

// hopPrompt is the prompt with the rule iff ask marked it and this hop can write.
func hopPrompt(req RunOptions) string {
	p := WithoutReviewLoop(req.Prompt)
	if !req.ReviewLoop || !req.Tools || req.NoTools || strings.Contains(p, ReviewLoopRule) {
		return p
	}
	return p + reviewLoopBlock
}

// writesCode reports whether req has write tools.
func writesCode(req RunOptions) bool { return req.Tools && !req.NoTools }

func (input BriefInput) validate() error {
	if input.Role != "" {
		if _, ok := RoleByID(input.Role); !ok {
			return fmt.Errorf("role %q: want one of %s", input.Role, strings.Join(RoleIDs(), ", "))
		}
	}
	if len(input.Owned) == 0 && !input.IsReadOnly() {
		return errors.New("implementation brief requires at least one owned path")
	}
	for _, path := range input.Owned {
		if strings.TrimSpace(path) == "" {
			return errors.New("owned path cannot be blank")
		}
	}
	if err := validateHeaderLines(input); err != nil {
		return err
	}
	if input.Tier != "" && !slices.Contains(TierNames(), input.Tier) {
		return fmt.Errorf("tier %q: want one of %s", input.Tier, strings.Join(TierNames(), ", "))
	}
	return nil
}

func validateHeaderLines(input BriefInput) error {
	for _, field := range [][2]string{
		{"agent", input.Agent}, {"role", input.Role}, {"plan task", input.PlanTask}, {"mode", input.Mode},
		{"objective", input.Objective}, {"context", input.Context}, {"method", input.Method}, {"acceptance", input.Acceptance},
	} {
		if strings.ContainsAny(field[1], "\r\n") {
			return fmt.Errorf("%s must fit on one line", field[0])
		}
	}
	return nil
}

// RenderBrief resolves report paths against the memory bank.
func RenderBrief(input BriefInput) (string, error) {
	if err := input.validate(); err != nil {
		return "", err
	}
	var role BriefRole
	if input.Role != "" {
		role, _ = RoleByID(input.Role)
	}
	if input.Owned == nil {
		input.Owned = []string{}
	}
	owned, err := json.Marshal(input.Owned)
	if err != nil {
		return "", fmt.Errorf("encode brief ownership: %w", err)
	}
	codeMode := rtkwrap.CodeMode()
	if input.CodeMode != nil {
		codeMode = *input.CodeMode
	}
	task := input.Task
	if id := strings.TrimSpace(input.PlanTask); id != "" { // after the bare `Task:` so taskHead still reads the subject
		task = strings.TrimRight(task, "\n") + "\n\nTask: " + id
	}
	reports := paths.MemorySubDir("reports")
	if input.Report == "" {
		if input.Report, err = reportPath(reports, input.PlanTask); err != nil {
			return "", err
		}
	}
	body, err := assets.BriefBody(assets.BriefFrame{
		Agent: input.Agent, Role: role.ID, OwnedLine: string(owned), Objective: input.Objective, Context: input.Context,
		Method: cmp.Or(input.Method, role.Method), Acceptance: input.Acceptance, Verify: input.Verify,
		Report: input.Report, Task: task, ReportsDir: reports, RoleTitle: role.Title, RoleObjective: role.Objective,
		RoleRules: role.Rules, RoleExtra: role.Extra, Rtk: !codeMode, Handback: input.Handback,
	})
	if err != nil {
		return "", err
	}
	rendered := WithFix(WithTier(WithMode(body, cmp.Or(input.Mode, role.Mode)), input.Tier), input.Fix)
	return appendInstructionIndex(rendered, input.Workdir)
}

func appendInstructionIndex(brief, workdir string) (string, error) {
	block, err := instruction.Block(paths.ConfigDir(), workdir, brief)
	if err != nil {
		return "", fmt.Errorf("instruction index: %w", err)
	}
	return brief + block, nil
}

// WithMode replaces the brief header's default Mode: line when mode is non-empty.
func WithMode(brief, mode string) string {
	if strings.TrimSpace(mode) == "" {
		return brief
	}
	return strings.Replace(brief, "\nMode: implementation; edit only owned files\n", "\nMode: "+strings.TrimSpace(mode)+"\n", 1)
}

var reportSlugRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^a-z0-9]+`) })

// reportPath is a unique dated report file under dir, named by the plan task id plus random hex.
func reportPath(dir, planTask string) (string, error) {
	var random [8]byte
	if _, err := io.ReadFull(briefRandom, random[:]); err != nil {
		return "", fmt.Errorf("report name randomness: %w", err)
	}
	slug := strings.Trim(reportSlugRe().ReplaceAllString(strings.ToLower(planTask), "-"), "-")
	if slug == "" {
		slug = "leaf"
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%s-%x.md", time.Now().Format("2006-01-02"), slug, random)), nil
}

// ParseOwned reads the first Owned: line, accepting rendered JSON or legacy whitespace-separated paths.
func ParseOwned(brief string) []string {
	for line := range strings.SplitSeq(brief, "\n") {
		value, ok := strings.CutPrefix(line, "Owned:")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "null" {
			return nil
		}
		if strings.HasPrefix(value, "[") {
			var owned []string
			if json.Unmarshal([]byte(value), &owned) != nil {
				return nil
			}
			return owned
		}
		return strings.Fields(value)
	}
	return nil
}

// IsReadOnlyBrief reports whether the brief's header (before its first blank line) has a Mode: read-only line.
func IsReadOnlyBrief(brief string) bool {
	for line := range strings.SplitSeq(strings.TrimSpace(brief), "\n") {
		if strings.TrimSpace(line) == "" {
			return false
		}
		if v, ok := strings.CutPrefix(line, "Mode:"); ok && strings.HasPrefix(strings.TrimSpace(v), "read-only") {
			return true
		}
	}
	return false
}

// BriefReport is the header's `Report:` path, "" when none.
func BriefReport(brief string) string {
	for l := range strings.SplitSeq(briefHeader(brief), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "Report:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// IsReviewBrief is a header Mode whose words include review (`Mode: review`, `Mode: read-only review`).
func IsReviewBrief(brief string) bool {
	for l := range strings.SplitSeq(briefHeader(brief), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.ToLower(strings.TrimSpace(v))
		if ok && k == "mode" && slices.Contains(strings.Fields(v), "review") {
			return true
		}
	}
	return false
}

// IsReadOnlyReviewBrief is one header Mode line both read-only and review (`Mode: read-only review`): no writes.
func IsReadOnlyReviewBrief(brief string) bool {
	for l := range strings.SplitSeq(briefHeader(brief), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && strings.EqualFold(strings.TrimSpace(k), "mode") {
			if words := strings.Fields(strings.ToLower(v)); len(words) > 0 && strings.HasPrefix(words[0], "read-only") &&
				slices.Contains(words, "review") {
				return true
			}
		}
	}
	return false
}

// ReadBrief returns the brief file's text; "" is an empty brief and "-" reads stdin.
func ReadBrief(path string) (string, error) {
	switch path {
	case "":
		return "", nil
	case "-":
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
	b, err := os.ReadFile(path)
	return string(b), err
}

var briefDir = os.TempDir
var briefRandom = rand.Reader
var briefAgent = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z0-9_-]*$`) })
var briefName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^claude-code-brief-[0-9]{8}(?:-[a-zA-Z0-9_-]+)?-[0-9a-f]{32}\.md$`)
})

// NewBriefPath reserves an empty private file before returning its absolute path.
func NewBriefPath(name string) (string, error) { return WriteBrief(name, "") }

// WriteBrief reserves a private file and writes content through the exclusive-create handle, never reopening by path.
func WriteBrief(name, content string) (string, error) {
	if !briefAgent().MatchString(name) {
		return "", fmt.Errorf("invalid brief agent %q", name)
	}

	if len(content) > briefReadMax {
		return "", fmt.Errorf("brief is %d bytes, over the %d byte limit", len(content), briefReadMax)
	}
	dir, err := filepath.Abs(briefDir())
	if err != nil {
		return "", fmt.Errorf("brief directory: %w", err)
	}
	now := time.Now()
	if err := pruneBriefsAmortized(dir, now); err != nil {
		return "", err
	}
	prefix := "claude-code-brief-" + now.Format("20060102")
	if name != "" {
		prefix += "-" + name
	}
	return reserveBrief(dir, prefix, content)
}

func reserveBrief(dir, prefix, content string) (string, error) {
	for {
		var random [16]byte
		if _, err := io.ReadFull(briefRandom, random[:]); err != nil {
			return "", fmt.Errorf("brief randomness: %w", err)
		}
		path := filepath.Join(dir, fmt.Sprintf("%s-%x.md", prefix, random))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create brief: %w", err)
		}
		_, werr := file.WriteString(content)
		if cerr := file.Close(); werr != nil || cerr != nil {
			_ = os.Remove(path)
			return "", fmt.Errorf("write brief: %w", cmp.Or(werr, cerr))
		}
		return path, nil
	}
}

// briefReadMax bounds WriteBrief and ReadOwnBrief: a brief is a prompt, never megabytes.
const briefReadMax = 1 << 20

// briefOfSession: a brief name made by SessionBriefName for session.
func briefOfSession(base, session string) bool {
	stem := strings.TrimSuffix(base, ".md")
	return strings.HasSuffix(stem[:len(stem)-33], "-"+sessionTag(session)) // minus "-" and the 32 hex digits
}

// sessionTag is 16 hex digits of the session id's hash: fixed length, so no id's tag ends another's.
func sessionTag(session string) string {
	sum := sha256.Sum256([]byte(session))
	return hex.EncodeToString(sum[:8])
}

// SessionBriefName is the WriteBrief name that ties a brief to the session that wrote it.
func SessionBriefName(name, session string) string { return name + "-" + sessionTag(session) }

// ReadOwnBrief reads path only if WriteBrief made it for session: in the brief dir, a plain file, at most 1 MiB.
func ReadOwnBrief(path, session string) (string, bool) {
	dir, err := filepath.Abs(briefDir())
	if err != nil || filepath.Dir(path) != dir || !briefName().MatchString(filepath.Base(path)) {
		return "", false
	}
	if !briefOfSession(filepath.Base(path), session) {
		return "", false
	}
	// O_NOFOLLOW refuses a symlink and O_NONBLOCK keeps a FIFO from blocking; the Stat below rejects either non-file.
	file, err := paths.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer file.Close()
	if fi, err := file.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(file, briefReadMax+1))
	return string(b), err == nil && len(b) <= briefReadMax
}

// briefMaxAge is how old a brief file gets before the sweep removes it.
const briefMaxAge = 7 * 24 * time.Hour

// briefSweepEvery spaces the sweeps of one dir: a 7-day retention gains nothing from a listing on every write.
const briefSweepEvery = 10 * time.Minute

var briefSweeps = struct {
	sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

// pruneBriefsAmortized sweeps dir at most once per briefSweepEvery per process; a failed sweep is retried at once.
func pruneBriefsAmortized(dir string, now time.Time) error {
	briefSweeps.Lock()
	last, seen := briefSweeps.last[dir]
	if seen && now.Sub(last) < briefSweepEvery {
		briefSweeps.Unlock()
		return nil
	}
	briefSweeps.last[dir] = now
	briefSweeps.Unlock()
	err := pruneBriefs(dir, now)
	if err != nil {
		briefSweeps.Lock()
		delete(briefSweeps.last, dir)
		briefSweeps.Unlock()
	}
	return err
}

func pruneBriefs(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list briefs: %w", err)
	}
	for _, entry := range entries {
		if !briefName().MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat brief: %w", err)
		}
		if !info.ModTime().Before(now.Add(-briefMaxAge)) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("prune brief: %w", err)
		}
	}
	return nil
}

// SkillRequest is the typed input of `agents brief --shape skill`.
type SkillRequest struct {
	Name, Description, NotFor              string
	Triggers, Refs, NonTriggers, TaskCases []string
	Synthesis                              *assets.Synthesis
}

// ReadSynthesis fills r.Synthesis from the record at path ("-" is stdin); an empty path leaves it unset.
func (r *SkillRequest) ReadSynthesis(path string) error {
	if path == "" {
		return nil
	}
	raw, err := ReadBrief(path)
	if err != nil {
		return err
	}
	syn, err := assets.ParseSynthesis([]byte(raw))
	if err != nil {
		return err
	}
	r.Synthesis = &syn
	return nil
}

// SynthesisExample is the record `agents brief --shape skill --synthesis-schema` prints for a model to fill.
func SynthesisExample() string { return assets.SynthesisExample() }

// ShapeIDs lists the prompt shapes `agents brief --shape` knows.
func ShapeIDs() []string {
	ids := make([]string, len(assets.Shapes))
	for i, s := range assets.Shapes {
		ids[i] = s.ID
	}
	return ids
}

// ScaffoldSkill renders a skill, checks it against its shape in a scratch dir, then writes it when write is set.
func ScaffoldSkill(root string, in SkillRequest, write bool) (string, error) {
	if err := checkSkillWrite(in, write); err != nil {
		return "", err
	}
	sk, err := assets.RenderSkill(assets.SkillInput(in))
	if err != nil {
		return "", err
	}
	if err := checkSkillScaffold(sk, write); err != nil {
		return "", err
	}
	if !write {
		return sk.Entry.Body + "\n--- evals.md ---\n\n" + sk.Evals.Body, nil
	}
	dir := filepath.Join(root, filepath.Dir(sk.Entry.Path))
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o755); err != nil { // exclusive: an existing skill is never overwritten
		return "", fmt.Errorf("refusing to write: %w", err)
	}
	if err := writeSkillFiles(root, sk); err != nil {
		return "", err
	}
	return "wrote " + filepath.Join(root, sk.Entry.Path) + "\n", nil
}

func checkSkillWrite(in SkillRequest, write bool) error {
	if write && len(in.NonTriggers) == 0 {
		return errors.New("--write requires at least one --non-trigger")
	}
	if write && len(in.Triggers) == 0 {
		return errors.New("--write requires at least one --trigger")
	}
	return nil
}

func checkSkillScaffold(sk assets.SkillScaffold, write bool) error {
	shape, _ := assets.ShapeByID("skill")
	scratch, err := os.MkdirTemp("", "skill-scaffold-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	check := sk
	if !write {
		check.Evals = assets.SkillFile{}
	}
	if err := writeSkillFiles(scratch, check); err != nil {
		return err
	}
	if fs := shape.Validate(filepath.Join(scratch, sk.Entry.Path), []byte(sk.Entry.Body)); len(fs) > 0 {
		return fmt.Errorf("skill scaffold breaks its own shape (a template bug): %s", fs[0].Msg)
	}
	return nil
}

// The entry is written last so its load table never names a missing file.
func writeSkillFiles(root string, sk assets.SkillScaffold) error {
	files := slices.Clone(sk.Refs)
	if sk.Evals.Path != "" {
		files = append(files, sk.Evals)
	}
	for _, f := range append(files, sk.Entry) {
		p := filepath.Join(root, f.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(f.Body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ScaffoldContract renders a package contract README, checks it against its shape, and writes it when write is set.
func ScaffoldContract(root, name, description string, write bool) (string, error) {
	cf, err := assets.RenderContract(name, description)
	if err != nil {
		return "", err
	}
	shape, _ := assets.ShapeByID("contract")
	if fs := shape.Validate(cf.Path, []byte(cf.Body)); len(fs) > 0 {
		return "", fmt.Errorf("contract scaffold breaks its own shape: %s", fs[0].Msg)
	}
	if !write {
		return cf.Body, nil
	}
	cwd, _ := os.Getwd()
	top, _ := paths.CheckoutOf(cwd)
	dst := filepath.Join(cmp.Or(top, root), filepath.FromSlash(cf.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", fmt.Errorf("refusing to write: %w", err)
	}
	_, writeErr := f.WriteString(cf.Body)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return "", err
	}
	return "wrote " + dst + "\n", nil
}
