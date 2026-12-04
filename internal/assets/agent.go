package assets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"sync"
	"text/template/parse"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

type PersonaFrame struct{ Name, Description, Prompt string }

type RecoveryFrame struct {
	Prompt, ID, Status, Cutoff, Files, Log string
	HasFiles                               bool
}

type PackCoverage struct {
	Included, Total, KB, Skipped int
	Reasons                      string
}

func loadTemplates(globs ...string) func() map[string]*parse.ListNode {
	return sync.OnceValue(func() map[string]*parse.ListNode {
		roots := map[string]*parse.ListNode{}
		for _, glob := range globs {
			names, err := fs.Glob(files, glob)
			if err != nil {
				panic("assets: templates " + glob + ": " + err.Error())
			}
			for _, name := range names {
				for key, root := range parseTemplates(path.Base(name), read(name)) {
					if _, dup := roots[key]; dup {
						panic("assets: duplicate template " + key + " in " + glob)
					}
					roots[key] = root
				}
			}
		}
		return roots
	})
}

var (
	agentTemplates = loadTemplates("agent/*.tmpl", "brief/brief.tmpl")
	hookTemplates  = loadTemplates("hooks/*.tmpl")
)

func renderAgent(name string, input any) string { return renderFrom(agentTemplates(), name, input) }

func renderHook(name string, input any) string { return renderFrom(hookTemplates(), name, input) }

func renderFrom(set map[string]*parse.ListNode, name string, input any) string {
	return renderSet(set, "template", name, input)
}

// renderSet executes set[name]; kind labels the panic for a missing name.
func renderSet(set map[string]*parse.ListNode, kind, name string, input any) string {
	root, ok := set[name]
	if !ok {
		panic("assets: no " + kind + " " + name)
	}
	if renderedKey != nil {
		renderedKey(name)
	}
	if renderedFields != nil {
		renderedFields(name, input)
	}
	var out strings.Builder
	tmplExec{&out, set}.execTemplate(name, root, input, 0)
	return out.String()
}

func AgentPreamble(text string) string { return renderAgent("preamble.tmpl", text) }

func AgentWebViaCLI() string { return string(read("agent/web-via-cli.txt")) }

func AgentResumePrompt() string { return string(read("agent/resume.txt")) }

func AgentRubricLead() string { return string(read("agent/rubric-lead.txt")) }

func AgentRubricBody(standard, task string) string {
	return renderAgent("rubric.tmpl", tmplFields{"Standard": standard, "Task": task})
}

func AgentPersona(in PersonaFrame) string {
	return renderAgent("misc/persona", tmplFields{"Name": in.Name, "Description": in.Description, "Prompt": in.Prompt})
}

func AgentMidRun(who, partial, reconcile, prompt string, edit bool) string {
	return renderAgent("misc/mid-run", tmplFields{
		"Who": who, "Partial": partial, "Reconcile": reconcile, "Prompt": prompt, "Edit": edit,
	})
}

func AgentPartial(block string) string {
	return renderAgent("misc/partial", tmplFields{"Block": block})
}

func AgentReconcile(log string) string { return renderAgent("misc/reconcile", tmplFields{"Log": log}) }

func AgentHandoff(agentName, block string) string {
	return renderAgent("misc/handoff", tmplFields{"Agent": agentName, "Block": block})
}

func AgentRecovery(in RecoveryFrame) string {
	return renderAgent("recovery.tmpl", tmplFields{
		"Prompt": in.Prompt, "ID": in.ID, "Status": in.Status, "Cutoff": in.Cutoff,
		"HasFiles": in.HasFiles, "Files": in.Files, "Log": in.Log,
	})
}

// ContractFrame is ContractBlock's input: Terms and Report are ready text, Fleet adds the re-send notes.
type ContractFrame struct {
	Unit, Kind, Plan, PlanTask, Lane, Terms, Report string
	Tokens, Leaves, Depth                           int
	Fleet                                           bool
}

func ContractBlock(in ContractFrame) string {
	return renderAgent("misc/contract", tmplFields{
		"Unit": in.Unit, "Kind": in.Kind, "Plan": in.Plan, "PlanTask": in.PlanTask, "Lane": in.Lane, "Terms": in.Terms,
		"Report": in.Report, "Tokens": in.Tokens, "Leaves": in.Leaves, "Depth": in.Depth, "Fleet": in.Fleet,
	})
}

func AgentSchemaInstruction(schema string) string { return renderAgent("misc/schema", schema) }

// AgentSchemaRepair asks once for a corrected typed answer; answer is the rejected text, clipped to its last 16 KiB.
func AgentSchemaRepair(err, answer string) string {
	if len(answer) > 16<<10 {
		answer = strings.ToValidUTF8(answer[len(answer)-16<<10:], "")
	}
	return renderAgent("misc/repair", tmplFields{"Err": err, "Answer": answer})
}

// RelayRow is one relay type's row in agent/relays.json: its agents/<name>.md and commands/<name>.md text.
type RelayRow struct {
	Name           string          `json:"name"`
	Description    []string        `json:"description"`
	Color          string          `json:"color"`
	MaxTurns       int             `json:"maxTurns"`
	BriefAgent     string          `json:"briefAgent"`
	Role           string          `json:"role,omitempty"`
	Invocation     string          `json:"invocation,omitempty"`
	Route          string          `json:"route"`
	Extra          string          `json:"extra,omitempty"`
	Owns           []string        `json:"owns"`
	Plain          bool            `json:"plain,omitempty"`
	Overlay        json.RawMessage `json:"overlay"`
	CommandOverlay json.RawMessage `json:"commandOverlay"`
	Command        string          `json:"command"`
}

// RenderPrompts renders every generated standalone prompt; Path is config-dir relative, Body unwrapped.
func RenderPrompts() ([]SkillFile, error) {
	rows, err := relayRows(read("agent/relays.json"))
	if err != nil {
		return nil, err
	}
	shape, err := handbackShape()
	if err != nil {
		return nil, err
	}
	const relaySrc = "internal/assets/agent/relays.json and relay.tmpl"
	out := []SkillFile{{Path: "agents/claude.md",
		Body: withMarker(renderAgent("claude.tmpl", tmplFields{"HandbackTool": false, "HandbackBlock": true, "HandbackShape": shape}), "internal/assets/agent/claude.tmpl")}}
	for _, r := range rows {
		f, err := relayFields(r)
		if err != nil {
			return nil, fmt.Errorf("agent/relays.json %s: %w", r.Name, err)
		}
		cmd := "relay/command"
		if r.Plain {
			cmd = "relay/plain-command"
		}
		out = append(out,
			SkillFile{Path: "agents/" + r.Name + ".md", Body: withMarker(renderAgent("relay/agent", pick(f, relayAgentKeys)), relaySrc)},
			SkillFile{Path: "commands/" + r.Name + ".md", Body: withMarker(renderAgent(cmd, pick(f, relayCommandKeys)), relaySrc)})
	}
	return out, nil
}

// relayRows decodes agent/relays.json; each exported caller reads the file itself so the inventory sees its readers.
func relayRows(raw []byte) ([]RelayRow, error) {
	var rows []RelayRow
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("agent/relays.json: %w", err)
	}
	return rows, nil
}

// RelayOverlayProviders maps each relay's brief agent name to its declared overlay provider ("" omitted).
func RelayOverlayProviders() map[string]string {
	rows, err := relayRows(read("agent/relays.json"))
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		var ov struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal(r.Overlay, &ov) == nil && ov.Provider != "" {
			out[r.BriefAgent] = ov.Provider
		}
	}
	return out
}

// RelayPrompt is a relay's fixed prompt on the brief file; over sets overlay keys ("" deletes); verify, owned quoted.
func RelayPrompt(name, briefPath, workdir string, over map[string]string, verify string, owned []string) (prompt string, ok bool) {
	rows, err := relayRows(read("agent/relays.json"))
	if err != nil {
		return "", false
	}
	for _, r := range rows {
		if r.Name != name {
			continue
		}
		f, err := relayFields(r)
		if err != nil {
			return "", false
		}
		overlay := f["Overlay"].(string)
		if overlay, err = withOverlay(overlay, over); err != nil {
			return "", false
		}
		ask := "claude-code agents dispatch --background --overlay " + textutil.QuoteSH(overlay)
		if workdir != "" {
			ask += " --workdir " + textutil.QuoteSH(workdir)
		}
		return renderAgent("relay/prompt", tmplFields{"Ask": ask + " - < " + textutil.QuoteSH(briefPath), "Marker": RelayPromptMarker, "Name": name, "Verify": verifyLine(workdir, verify), "Diff": diffLine(workdir), "Owned": ownedLine(owned)}), true
	}
	return "", false
}

// verifyLine is the brief's verify command, run in its workdir, as one quoted Go string; "" for none.
func verifyLine(workdir, verify string) string {
	if verify = strings.TrimSpace(verify); verify == "" {
		return ""
	}
	if workdir != "" {
		verify = "cd " + textutil.QuoteSH(workdir) + " && bash -c " + textutil.QuoteSH(verify) // one argument: no parsing
	}
	return strconv.Quote(verify)
}

// diffLine is the diff check step 4 runs, in the brief's workdir when it has one (the relay's cwd is not the leaf's).
func diffLine(workdir string) string {
	if workdir == "" {
		return "rtk git diff --stat"
	}
	return "rtk git -C " + textutil.QuoteSH(workdir) + " diff --stat"
}

// ownedLine is the brief's owned paths as a JSON array of strings; "" for none.
func ownedLine(owned []string) string {
	if len(owned) == 0 {
		return ""
	}
	b, _ := json.Marshal(owned)
	return string(b)
}

// withOverlay is the compact overlay JSON with each over key set to its value, or deleted for "".
func withOverlay(overlay string, over map[string]string) (string, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(overlay), &m); err != nil {
		return "", err
	}
	for k, v := range over {
		if v == "" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	out, err := json.Marshal(m)
	return string(out), err
}

// RelayPromptMarker starts every RelayPrompt, so a hook can tell its own rewrite from a dispatcher's prompt.
const RelayPromptMarker = "RELAY ASK (written by the dispatch hook)"

// relayAgentKeys and relayCommandKeys are the fields relay.tmpl's agent and command defines declare.
var (
	relayAgentKeys   = []string{"BriefAgent", "Color", "Description", "Extra", "Invocation", "MaxTurns", "Name", "Overlay", "Owns", "Role", "Route"}
	relayCommandKeys = []string{"AskAgent", "BriefAgent", "Command", "CommandOverlay", "Name"}
)

// pick is f limited to keys, so a define receives only the fields it declares.
func pick(f tmplFields, keys []string) tmplFields {
	out := tmplFields{}
	for _, k := range keys {
		if v, ok := f[k]; ok {
			out[k] = v
		}
	}
	return out
}

// relayFields is a row's template input; the two overlays are compacted so the ask lines print as Go built them.
func relayFields(r RelayRow) (tmplFields, error) {
	var ov, cmd bytes.Buffer
	if err := json.Compact(&ov, r.Overlay); err != nil {
		return nil, err
	}
	if err := json.Compact(&cmd, r.CommandOverlay); err != nil {
		return nil, err
	}
	var who struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal(r.Overlay, &who); err != nil || who.Agent == "" {
		return nil, errors.New("overlay needs an agent")
	}
	return tmplFields{"Name": r.Name, "Description": r.Description, "Color": r.Color, "MaxTurns": r.MaxTurns,
		"BriefAgent": r.BriefAgent, "Role": r.Role, "Invocation": r.Invocation, "Route": r.Route, "Extra": r.Extra,
		"Owns": r.Owns, "Plain": r.Plain, "Command": r.Command, "AskAgent": who.Agent,
		"Overlay": ov.String(), "CommandOverlay": cmd.String()}, nil
}

// withMarker puts docs/INDEX.md's generated line, as a comment, after the frontmatter.
func withMarker(body, src string) string {
	head, rest, ok := strings.Cut(strings.TrimPrefix(body, "---\n"), "\n---\n")
	if !ok {
		panic("assets: " + src + ": a rendered prompt needs frontmatter")
	}
	return "---\n" + head + "\n---\n\n" + generatedMarker + src +
		"; edit the sources, never this file. -->\n\n" + strings.TrimLeft(rest, "\n")
}

const generatedMarker = "<!-- Generated by `claude-code index --write` from "

// IsRenderedPrompt reports a prompt rendered from a template: its first line after the frontmatter is the marker.
func IsRenderedPrompt(body []byte) bool {
	fm, ok := strings.CutPrefix(string(body), "---\n") // no frontmatter: a later "---" is a horizontal rule
	if !ok {
		return false
	}
	_, rest, ok := strings.Cut(fm, "\n---\n")
	return ok && strings.HasPrefix(strings.TrimLeft(rest, "\n"), generatedMarker)
}

func PackPrompt(task, inventory, blocks string) string {
	return renderAgent("pack-prompt.tmpl", tmplFields{"Task": task, "Inventory": inventory, "Blocks": blocks})
}

func PackIndex(index string) string {
	return renderAgent("pack-index.tmpl", tmplFields{"Index": index})
}

func PackCoverageWarning(in PackCoverage) string {
	return renderAgent("misc/pack-coverage", tmplFields{
		"Included": in.Included, "Total": in.Total, "KB": in.KB, "Skipped": in.Skipped, "Reasons": in.Reasons,
	})
}

func InspectNoScope(files int) string {
	return renderAgent("inspect/no-scope", tmplFields{"Count": files})
}

func InspectAdvisory(files int) string {
	return renderAgent("inspect/advisory", tmplFields{"Count": files})
}

func InspectOutsideModified(path, dispatch string) string {
	return renderAgent("inspect/outside-modified", tmplFields{"Path": path, "Dispatch": dispatch})
}

func InspectNewDecls(count int) string {
	return renderAgent("inspect/new-decls", tmplFields{"Count": count})
}

// ToolsDryRun is the dry-run notice; what finishes "would …" without a closing period.
func ToolsDryRun(what string) string { return renderAgent("tools/dry-run", tmplFields{"What": what}) }

type LoopHeader struct {
	ID, Why, Took  string
	Rounds, Tokens int
}

func LoopReportHeader(in LoopHeader) string {
	return renderAgent("loop/header", tmplFields{
		"ID": in.ID, "Why": in.Why, "Took": in.Took, "Rounds": in.Rounds, "Tokens": in.Tokens,
	})
}

func LoopReportSummary(summary string) string { return renderAgent("loop/summary", summary) }

func LoopReportResume(id string) string { return renderAgent("loop/resume", id) }

// PackInventory lists the included and skipped file lines (each ends in a newline) and the omitted count.
func PackInventory(included, skipped []string, omitted int) string {
	return renderAgent("pack/inventory", tmplFields{"Included": included, "Skipped": skipped, "Omitted": omitted})
}

func PackNoFiles() string { return string(read("agent/pack-no-files.txt")) }

func HookSimplicityHeader(n int, rel string) string {
	return renderHook("simplicity/header", tmplFields{"N": n, "Rel": rel})
}

func HookSimplicityMore(count int) string {
	return renderHook("simplicity/more", tmplFields{"Count": count})
}

func HookPathFailed(path, err string) string {
	return renderHook("paths/failed", tmplFields{"Path": path, "Err": err})
}

func HookPathMapped(win, path, detail string) string {
	return renderHook("paths/mapped", tmplFields{"Win": win, "Path": path, "Detail": detail})
}

func HookPathDetail(path, detail string) string {
	return renderHook("paths/detail", tmplFields{"Path": path, "Detail": detail})
}

func HookPathsContext(lines, images string) string {
	return renderHook("paths/context", tmplFields{"Lines": lines, "Images": images})
}

func HookNoticeLine(who, text string) string {
	return renderHook("notice/line", tmplFields{"Who": who, "Text": text})
}

func HookNoticeDrainWarn(err string) string {
	return renderHook("notice/drain-warn", tmplFields{"Err": err})
}

func HookFailureLine(kind, body, holder string) string {
	return renderHook("notice/failure-line", tmplFields{"Kind": kind, "Body": body, "Holder": holder})
}

func HookFailureClaim(id string) string {
	return renderHook("notice/failure-claim", tmplFields{"ID": id})
}

func HookFailuresMore(more int) string {
	return renderHook("notice/failures-more", tmplFields{"More": more})
}

func HookFailuresWarn(err string) string {
	return renderHook("notice/failures-warn", tmplFields{"Err": err})
}

// FixNow is one fix-now directive; Present picks investigate-and-ask over apply-and-log.
type FixNow struct {
	ID, Kind, Subject, Summary, Report, Idle string
	Present                                  bool
}

func HookFixNow(d FixNow) string {
	return renderHook("notice/fixnow", tmplFields{"ID": d.ID, "Kind": d.Kind, "Subject": d.Subject,
		"Summary": d.Summary, "Report": d.Report, "Idle": d.Idle, "Present": d.Present})
}

func HookNoticeDivergeWarn(err string) string {
	return renderHook("notice/diverge-warn", tmplFields{"Err": err})
}

func HookDiverged(branch, up string, ahead, behind int, rewritten bool) string {
	return renderHook("misc/diverged", tmplFields{
		"Branch": branch, "Up": up, "Ahead": ahead, "Behind": behind, "Rewritten": rewritten,
	})
}

func HookClaimHowTo() string { return renderHook("claim/how-to", nil) }

func HookClaimLaneHint() string { return string(read("hooks/claim-lane-hint.txt")) }

// The file stores one trailing newline (git diff --check); the preamble ends with a blank line.
func AgyToolLessPreamble() string { return string(read("agent/agy-toolless.txt")) + "\n" }

func PiStdinTask() string { return string(read("agent/stdin-task.txt")) }

func ClaudeAttachImage(path string) string { return renderAgent("attach/image", path) }

// AttachFilesNote is the untrusted-data sentence, printed once ahead of the AttachFile blocks.
func AttachFilesNote() string { return renderAgent("attach/files-note", nil) }

// AttachFile frames one inline attachment; quotedPath is the path already Go-quoted.
func AttachFile(quotedPath, content string) string {
	return renderAgent("attach-file.tmpl", tmplFields{"Path": quotedPath, "Data": content})
}

func AttachRef(path string) string { return renderAgent("attach/ref", path) }

// The file stores one trailing newline (git diff --check); the head ends with a blank line.
func PlanTasksHead() string { return string(read("agent/plan-tasks-head.txt")) + "\n" }

func PlanTasksEmpty() string { return string(read("agent/plan-tasks-empty.txt")) }

// PlanCloseout is the closing lines of every plan: `- ` lines are Notes bullets, the rest checklist tasks.
func PlanCloseout() []string {
	return strings.Split(strings.TrimRight(string(read("agent/plan-closeout.txt")), "\n"), "\n")
}

func HookPlanPathChoose(err string) string { return renderHook("plan/path-choose", err) }

func HookPlanPathRedirect(from, quotedDest string) string {
	return renderHook("plan/path-redirect", tmplFields{"From": from, "Dest": quotedDest})
}

func HookPlanPathMoved(from, dest string) string {
	return renderHook("plan/path-moved", tmplFields{"From": from, "Dest": dest})
}

// HookPlanTemplateBlock names the headings a draft lacks; tpl is the user's template path, "" for the repo's.
func HookPlanTemplateBlock(name, missing, tpl, headings string) string {
	return renderHook("plan/template-block", tmplFields{
		"Name": name, "Missing": missing, "Tpl": tpl, "Headings": headings,
	})
}

func HookPlanAgentWrite(home string) string { return renderHook("plan/agent-write", home) }

type DocsPlacement struct{ Base, Where, Dest, Home, Reports, Handoffs string }

func HookDocsPlacement(in DocsPlacement) string {
	return renderHook("docs/placement", tmplFields{
		"Base": in.Base, "Where": in.Where, "Dest": in.Dest, "Home": in.Home, "Reports": in.Reports, "Handoffs": in.Handoffs,
	})
}

func HookDocsWhere(dir string, docs bool) string {
	return renderHook("docs/where", tmplFields{"Dir": dir, "Docs": docs})
}

func HookDocsRetired(dir string) string { return renderHook("docs/retired", dir) }

func HookMemoryNotePath(from, dest string) string {
	return renderHook("memory/note-path", tmplFields{"From": from, "Dest": dest})
}

func HookMemoryStoreName(from, dest string) string {
	return renderHook("memory/store-name", tmplFields{"From": from, "Dest": dest})
}

func HookReviewFixHead() string { return string(read("hooks/review-fix-head.txt")) }

func HookReviewNoLine() string { return string(read("hooks/review-no-line.txt")) }
