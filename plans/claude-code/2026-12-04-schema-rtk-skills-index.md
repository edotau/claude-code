# Plan: Schema catalog for the shell-output wrapper, skills as typed documents, and the instruction index

Suggested slug: schema-shellwrap-skills-index

Date: 2026-12-04. Snapshot: `6b3960350` (line numbers drift; type and function names are the contract).

Status: design catalog, not yet merged with the other catalogs. Rebuild rulings apply (see [2026-12-04-rulings.md](2026-12-04-rulings.md)): the new harness is
written from an empty directory, nothing is ported, and no test is written until a feature is finished. Citations to
`internal/...` point at the old repo at `/Users/edotau/.claude` and are reference only.

Design only. No code changes and no task detail yet: approval stop 1 covers sections 0–8 and the decisions in
section 8. Paths are relative to `/Users/edotau/.claude/`; `I/` = `internal/`. Types owned by the finished catalogs
are reused by name: orchestration (`2026-12-04-schema-orchestration.md`: `Trace`, `Order`, `Stage`, `Step`, `Gate`,
`Handback`, `Check`, `Verdict`, `WorkStatus`, `Runner`, `BriefRole`, `StageKey`, `StepKey`, `DispatchID`), access
(`2026-12-04-schema-access.md`: `Capability`, `CapabilityID`, `vendorcfg.Config`, `Codec`, `FileSpec`, `Format`,
`FileOwner`, `Delivery`, `Report`, `Loss`, `AgentDef`), memory and hooks (`2026-12-04-schema-memory-hooks.md`:
`core.PreToolUse`, `core.ToolInput`, `core.Result`, `settings.Spec`, `hooktelemetry.Run`, `session.ID`).

## Context

**Goal.** Owner, 2026-12-04: "we want essentially this shape as a hybrid with the schema we have for each stage";
"the parts where it might be less structured become structured, all of this becomes pi (or perhaps opencode) RPC;
you then have all your templated output and input structured"; "tool/plugin/cli/mcp/api/skills all describe a set of
processes that agents have access to ... the key thing is the reusability"; "what Markdown or YAML you would consider
and why". The owner builds a fresh tree on these schemas and ports packages across, so each type says what it replaces.

**Three linked things.** (A) the shell-output wrapper decides how a command an agent typed is run and how its output
reaches the model; (B) a skill is the document that tells an agent how to do a piece of work, and a workflow is a
skill whose steps are typed stages; (C) the instruction index decides which rule, reference or skill section reaches
a prompt, a brief or an edit. They link in one place: a dispatch brief for one stage is built from (B) the step's
prose and typed block, (C) the sections selected for it, and (A) the shell rules its tool shell runs under.

**Out of scope.** The orchestration engine itself (run log, scheduler), credentials and vendor config codecs beyond
the two sections added here, memory recall, the review system, safety-scan rules (`gate-rules.json` is inventoried
because it shares the shell vocabulary; its policy is not redesigned).

**Target shape, checked against the code.**

| Assumption | Verdict | Evidence |
| --- | --- | --- |
| The wrap decision is data | **Wrong** | 95 rule rows are a Go literal (`I/platform/rtkwrap/rewrite_rules.go:46-142`); 13 exception rows are Go closures (`veto.go:65-80`); 5 shim line reasons are a `switch` (`shim.go:83-97`) |
| The harness filters output itself | **Wrong** | no filter code; the hook and shim only put `rtk` in front (`I/hooks/safety/rtk.go:323-349`, `shim.go:234`); the 62 `tomlFilters` patterns exist only to predict what rtk matches (`rewrite_rules.go:184-200`) |
| Every surface logs its decision the same way | **Wrong** | only the shim writes `decisions.jsonl` (`log.go:22-31`); the hook surface reports through hook telemetry (`core.VerdictRewrite`, `rtk.go:56`); `decisions.jsonl` has no schema version and no row in `I/platform/schemas` |
| `guards.json` has a version and a registration | **Wrong** | top level is a bare map of 33 sections, 360 words (`I/assets/shell/guards.json`); `guardExclusive` pairs live in Go (`I/platform/shell/guards.go:24-31`) |
| A skill's frontmatter is typed | **Wrong** | `Shape.Fields` checks only `name` and `description` (`I/assets/shape.go:63-66`); `metadata.scope` and `metadata.paths` are read by `skillScope`, `skillGlobs` (`I/agent/instruction/index.go:264-279`); `allowed-tools`, `argument-hint`, `metadata.version` occur and are read by no Go code found |
| A skill step is addressable | **Wrong** | steps are prose list items under `## Workflow` (`I/assets/skill/skill.tmpl`); no step key anywhere |
| "Phase" in `phases.json` is typed | **Wrong** | five free-text strings per row: `id`, `name`, `agent`, `output`, `gate` (`I/assets/agent/phases.json`) |
| A YAML decoder is a direct dependency | Holds | `go.yaml.in/yaml/v4` (`go.mod:15`) |
| A JSON Schema validator is a direct dependency | **Wrong** | `github.com/google/jsonschema-go v0.4.2 // indirect` (`go.mod:31`); `handback.schema.json` is generated and embedded in prompts, validation is by struct decode |
| The index has typed kinds and tiers | Holds | `Kind` `always\|rule\|ref\|skill\|verb` (`I/agent/instruction/index.go:27-35`); `Tier` `core\|path\|path-only\|recall` (`manifest.go:96-103`) |
| A selection is one typed request | **Wrong** | five entry points with positional arguments: `QueryPrompt`, `QueryPath`, `QueryCommand`, `QueryPathUsed`, `QueryBrief` (`query.go:394-514`); the brief is parsed back by `Owned:`/`Role:`/`Task:` prefixes (`query.go:516-535`) |
| Budgets live in one place | **Wrong** | manifest `budgets` (4000/4000/9000/6 in `rules/manifest.json`) plus constants `maxPathSections = 24`, `minCutChars = 600`, `maxLexicalPerFile = 2`, `lexicalFloor = 0.5`, 150 ms read and 300 ms refresh (`query.go:27-29,217,355-358,409`) |
| Projection to vendors is a codec | **Wrong** | a private struct of five closures per vendor (`I/routing/agentconfig/project/targets.go:20-36`); commands are not projected at all |
| The guidance database is registered | Holds | `guidance-db`, `Derived`, version 1 (`store.go:25-34`); `projections`, `Derived`, version 1 (`targets.go:13-17`) |
| The injection log is registered | **Wrong** | `state/harness/instruction/injections.jsonl` (`query.go:584`), `logRecord` has no `schema` key (`query.go:586-594`) |
| The docs gate accepts frontmatter and fenced YAML | Holds (narrowly) | `.mdsmith.yml`: `front-matter: true`, `fenced-code-language: true`, `line-length.exclude: [code-blocks, …]`; `mdsmith check` on this plan's parent (11 fenced `yaml`/`bash` blocks) and on `skills/subagent-workflows/SKILL.md` + `rules/rtk.md` (frontmatter) reported `failures=0`. Not verified: a fenced YAML block inside a tracked `skills/**` file (none exists), whether mdsmith ever parses the YAML inside a fence, and VS Code's markdownlint (config read only: `MD013.code_blocks: false`, `MD040` not disabled so a language is required) |

**Approaches.**

- DECISION: three small packages, one per thing, each stdlib plus YAML plus the shared id package:
  `I/platform/shellwrap` (rule, decision), `I/platform/skilldoc` (frontmatter, stage block, `when`, scenarios,
  lifecycle), `I/instruction` (rows, sections, selection). Projection adds two sections to `vendorcfg.Config` rather
  than a second codec family.
- DECISION: the authored stage block (`skilldoc.StageDef`) is a document type; it lowers to the orchestration
  catalog's `orch.Stage` by one function. Where the two disagree, this catalog names the amendment to `orch` (§1.9)
  instead of keeping two spellings.
- DECISION: the harness carries the wrap decision as data and leaves output filtering to the rtk binary (§1.2, D1).
- Rejected: one package for all three — (A) must stay importable by the tiny shim binary (`bin/.rtkwrap`), which
  cannot pull YAML decoding of skills or sqlite.
- Rejected: stage blocks in a sidecar `workflow.yaml` — the owner chose the EGM shape (prose and contract under one
  heading), and a sidecar lets prose and contract drift, which is the defect named in the close-out.
- Rejected: adopting snip's 20-action pipeline now — nothing in the harness filters output today, so every action
  would be new code with no caller (D1 gives the counts).

## 0. Inventory as found

### 0.A Shell-output wrapper

| What | Where | Facts |
| --- | --- | --- |
| Rewrite rule table | `I/platform/rtkwrap/rewrite_rules.go:22-27,46-142` | `rtkRule{name, pattern, safety, prefixes}`; 95 rows ported from rtk v1.1.0 `rules.rs`; "the last row whose pattern matches decides" (`:45`) |
| Pipe safety | `rewrite_rules.go:13-19` | `pipeNone`, `pipeProducer`, `pipeBoth` |
| Built-in filter patterns | `rewrite_rules.go:184-200` | 62 regexes of rtk's embedded TOML filters; `filterReserved{pnpm}` (`:203`) |
| Ignored and transparent prefixes | `rewrite_rules.go:282-298` | `ignoredPrefixes`, `ignoredExact`, `transparentPrefixes` |
| Rewriter | `rewrite.go:25-61`, `rewrite_lex.go:9-60` | own lexer (`tokKind`, `nlMode`), compound and multi-line handling, `maxPrefixDepth = 10` |
| Fast path | `fastpath.go:20-43` | answers `rtk rewrite` without exec when certain; undecided when any of 21 `RTK_*` variables is set (`:74-77`), a user `filters.toml` exists (`:46-58`), or the rtk config holds anything but `[hooks] exclude_commands` and `[telemetry] enabled` (`:104-136`) |
| Exceptions (veto gate) | `veto.go:39-80` | `Surface` bit set `ClaudeHook`, `AgentHook`, `ModelOutput`, `Shim`; `Call{Cmd, CWD, Bin, Session}`; 13 rows, first match wins: `codemode`, `no-rtk`, `empty`, `wrapped`, `linked-worktree`, `commit`, `value-git`, `branch-mutate`, `machine-flag`, `go-raw`, `file-output`, `ls-all`, `env-altered` |
| Exception data | `veto.go:16-17,34-37,188` | 16 machine-readable flags, 18 git value subcommands, 4 go test raw flags |
| Shim | `shim.go:22-106`, `rtkwrap.go:59-135` | 21 shimmed names (`Names`), dir `state/harness/rtkwrap/bin`, binary `bin/.rtkwrap`, `BASH_ENV` file; `call.gate` reasons `codemode`, `not-pipe`, `line-unseen`, `not-tool-shell`, `fd-redirect`, `pipeline-output`, `substitution`, `source-in-line`, `env-altered`, `veto:<rule>`; `call.wraps` adds `rtk-missing`, `rtk-declined` (`shim.go:272-283`); the shim always asks the binary (`rtk rewrite`, `rewriteTimeout = 2s`), never the Go port |
| `rtk` stand-in | `shim.go:342-383` | the shim dir also holds `rtk`; under code mode `rtk <shim tool> …` and `rtk bypass <cmd>` run the command without rtk (verdict `stripped`), any other `rtk` verb runs rtk and logs `raw` / `rtk-verb` |
| Model-facing form | `form.go:22,76,120,129` | `ForModel`, `ArgvForModel`, `PinRTK`, `PinnedFastPath` |
| Code mode | `rtkwrap.go:19-56`, `session.go:13-64` | env `CODEMODE` `off\|on\|only`, vendor variables; per-session flag file `state/harness/rtkwrap/sessions/<session>` holding `on` or `off` (text, no schema; an explicit `off` beats the env) |
| Decision log | `log.go:14-81` | `state/harness/rtkwrap/decisions.jsonl`, `decision{t, name, verdict, reason, dispatch, cwd, flags, argc}`; verdict `wrapped`, `raw` or `stripped`; flags only, never values; rotates at 16 MiB to `.1`; no schema key |
| Hook | `I/platform/settings/hookspec.go:140`; `I/hooks/safety/rtk.go:28-57,323-377` | `rtk-rewrite`, PreToolUse, matcher `Bash`, 5 s, agents codex, plugin opencode; Claude: `UpdatedInput` plus a `miss` note; codex and opencode: only when both forms pass the other gates (`rtkGatesAllow`) and codex exec-policy files agree (`rtkCodexFilesDiffer`); copilot and gemini: none |
| Notes | `I/assets/rtk/notes.tmpl` | templates `miss`, `note`, `shadow-found`, `shadow-none`; `claude-print-hint.txt` |
| Word lists | `I/assets/shell/guards.json`; `I/platform/shell/guards.go:17-66,195-218` | 33 sections `{purpose, words \| tools}`; accessors `GuardWords`, `GuardSet`, `GuardTools`, `GuardToolSets`; strict token decode, duplicate and exclusivity checks |
| Advice rules | `I/assets/shell/gate-rules.json`; `I/hooks/safety/rules.go:22-47` | 2 rows `GateRule{id, match{git{verbs, flags, dirs}, in_place}, decision: advise, reason, source}`; `ruleReasonMax = 120` |
| Rule text | `rules/rtk.md` | 16 lines; the prefixed command list is hand-kept beside `Names` |

### 0.B Skills as documents

| What | Where | Facts |
| --- | --- | --- |
| Skills | `skills/<name>/SKILL.md` | 11 hand-written; frontmatter keys in use: `name` 11, `metadata` 7 (`scope` 5, `paths` 5, `version` 2), `allowed-tools` 2, `argument-hint` 1; `metadata.paths` is one comma-joined string |
| Synced skills | `skills/synced/<uuid>_<uuid>/manifest.json` | from claude.ai; excluded from the shape and the index (`shape.go:62`, `manifest.go:169`) |
| Shape rules | `I/assets/shape.go:19-109` | `Field{Name, Required, Max, Stem, Any}`, `Section{Heading, Required, Ordered, Why, MinItems}`, `Companion`, `Shape`; rows `skill` (name ≤ 64 = dir, description ≤ 1024 containing "use for"/"use when", ordered `When to use`, `Workflow`, `Verify`, `Report`, required `Gotchas` with why-markers, ≤ 150 lines, `references/` one-to-one, companion `evals.md`), `command` (four required keys, ≤ 60 lines), `rule` (≤ 200 lines, one H1), `instruction-index`, `contract` |
| Findings | `shape.go:56,165-185` | `Finding{Shape, Path, Rule, Msg}`; rules `max-lines`, `h1-count`, `companion-read`, field and section rules; reported by `claude-code doctor prompts` |
| Scaffold | `I/assets/skill/skill.tmpl`, `evals.tmpl`; `shape.go:374-438` | `SkillInput`, `SkillScaffold`, `RenderSkill`; `agents brief --shape skill` |
| Template page | `docs/templates/skill.md` | points at the embedded scaffold |
| Commands | `commands/*.md` (8) | frontmatter `description`, `argument-hint`, `disable-model-invocation`, `allowed-tools` |
| Agents | `agents/*.md` (7) | frontmatter `name`, `description`, `color`, `tools`, `model`, plus `agent`, `profile`, `effort`, `maxTurns` (A4) |
| Roles | `I/assets/brief/roles.json` | 5 rows `{id, title, objective, method, mode, read_only, rules, extra}`: `implementer`, `researcher`, `plan-reviewer`, `lane-leaf`, `sub-orchestrator` |
| Lenses | `I/assets/brief/lenses.json` | 8 rows `{id, title, objective, questions, extra, any_file?}`: `contrarian`, `cost`, `ergonomics`, `migration`, `maintenance`, `inventive`, `drift`, `comprehension` |
| Brief | `I/assets/brief/brief.tmpl:1,47-55`; `I/agent/brief.go:228-244` | 19 template fields; header lines `Agent:`, `Role:`, `Owned:`, `Mode:`, `Tier:`, `Fix:`, `Task:`; the instruction block is appended after render |
| Hand-back schema | `I/assets/brief/handback.schema.json` | generated; required `status`, `summary`, `unfixed`, `subtree_index`, `changes`; no `$id` or `title` |
| Lifecycle | `I/assets/agent/phases.json` | 10 rows, ids `"1"`…`"10"` |
| Pipeline stage | `I/agent/pipeline/pipeline.go:20-29` | `Stage{id, skill XOR builtin, prompt, readOnly, overlay, routes XOR fanOut, onFail}` |

### 0.C Instruction index

| What | Where | Facts |
| --- | --- | --- |
| Index rows | `I/agent/instruction/index.go:27-82` | `Row{kind, need, file, globs, scope}`; `Build` = rule rows + always rows from `project.PortableCore` + ref rows + skill rows + `VerbRows` (set by `I/cli/index.go:95`) |
| Manifest | `rules/manifest.json`; `manifest.go:28-149` | `version 1`, `enabled`, `budgets{main_chars 4000, brief_chars 4000, path_chars 9000, max_sections 6}`, `sources[20]{glob, tier, scope, priority, exclude, native, domain}`, `role_topics{5 roles}`, `overrides{file → tier, scope, priority, tags, paths, skip, domain, sections}`, `triggers[3]{commands, sections}`, `migrations[16]{from, to, note}` |
| Rule frontmatter | `rules/*.md` | keys in use: `paths` 11, `when` 11, `scope` 10 (`harness`); `tier` is not a frontmatter key, it comes from the manifest source or override |
| Section store | `store.go:37-49,418-441` | `Section{file, heading, title, tier, scope, globs, tags, when_text, body, chars, priority}`; sqlite `state/harness/instruction/guidance.db`: `sections`, `sections_fts` (fts5, porter), `meta`; rebuilt whole when the source stamp moves |
| Queries | `query.go:36-58,360-514` | `QueryOptions` (11 fields), `Hit{Section, reason, score}`, key `file#heading`; reasons `path`, `lexical`, `path+lexical`; `rankAndPack` cuts the last section to the room left, minimum 600 chars |
| Render | `query.go:31-32,537-553`; `index.go:85,446` | `<system-guidance>` block, sections joined by `---`; brief block header `Instruction index:` listing rows matched by `Owned:` |
| Hooks | `hookspec.go:168,170`; `I/hooks/docs/guidance.go:19-114` | `guidance-recall` (UserPromptSubmit, 2 s) and `guidance-path` (PreToolUse `Bash\|Write\|Edit\|MultiEdit`, 2 s); per-session seen file `guidance/seen`; Claude skips `native` sources on a path hit |
| Injection log | `query.go:584-613` | `state/harness/instruction/injections.jsonl`, `logRecord{ts, event (inject\|used), session, key, rank, score, source}`; `ReplayEval` → `ReplayStats` |
| Links | `links.go:14-27,163` | `LinkEdge{from, to, terms}`, `Orphans` |
| Verb | `I/cli/index.go:17-338` | `index --write [--migrate] [--sync] [--dry-run]`, `index search <q> [--path] [--replay] [--orphans]`, `index migrate` |
| Generated index | `docs/INDEX.md` (96 lines) | written by `index --write`; `Stale` also re-renders `handback.schema.json` and prompts (`index.go:90-100`) |
| Projection | `I/routing/agentconfig/project/{targets,docs,render,skills,sync,discover}.go` | `projectionTarget{ext, home, render, skills, docs}` for gemini, codex, copilot, opencode (`targets.go:29-36`); docs = first of `CLAUDE.md`, `AGENTS.md`, copilot's two (`docs.go:31-32`) plus unscoped rules, minus `externalDrops`; skills are directory symlinks into `~/.agents/skills` and, for gemini and copilot, their own skills dir (`targets.go:59-68`); rendered copies under `state/projections/<agent>/` |

## 1. Type catalog

Notation: `field  GoType  req|opt — meaning`. JSON and YAML keys are the snake_case field name. Every `time.Time`
is RFC3339 UTC. Every persisted file has `schema int`.

### 1.1 Ids

| Type | Format | Example | Parent it references | Replaces |
| --- | --- | --- | --- | --- |
| `shellwrap.Tool` | `[a-z0-9][a-z0-9+._-]*`, a command head | `git`, `golangci-lint` | — | entries of `rtkwrap.Names`, `rtkRule.prefixes[0]` |
| `shellwrap.RuleID` | `<Tool>.<slug>`, slug `[a-z][a-z0-9-]*` | `git.read`, `git.value-subcommand`, `any.machine-flag` (`any` = every tool) | the rule file `<Tool>.yaml` | `rtkRule.name` (`"rtk git"`), `exception.name` (`"value-git"`), `GateRule.ID` |
| `shellwrap.WordSetName` | `[a-z][a-z0-9_]*` (today's section names, unchanged) | `git_valueless_global_flags` | `words.json` | map keys of `guards.json` |
| `skilldoc.SkillName` | `[a-z0-9][a-z0-9-]{0,63}`, equal to the directory name | `bootstrap-contracts` | — | frontmatter `name` (checked by `Field.Stem`) |
| `skilldoc.StageRef` | `<SkillName>#<StageKey>` or, nested, `<SkillName>#<StageKey>/<StageKey>` | `bootstrap-contracts#verify`, `bootstrap-contracts#document/scout` | the skill | "Step 4.2" numbering |
| `orch.StageKey` (reused) | `[a-z][a-z0-9-]*`, unique among siblings | `scout`, `drift-ask` | the order | — (the close-out wrote `drift_ask`; D6) |
| `skilldoc.InputName` | `[a-z][a-z0-9_]*` | `target_filename` | the skill | EGM `## Inputs` bullets |
| `skilldoc.ScenarioID` | `<SkillName>/<scenario_id>`, `scenario_id` `[a-z0-9][a-z0-9-]*` | `bootstrap-contracts/scout-cites` | the skill | EGM `scenario_id` alone |
| `skilldoc.PhaseKey` | `[a-z][a-z0-9-]*`, unique in a lifecycle | `plan`, `lane-gate` | the lifecycle file | `phases.json` `id` `"1"`…`"10"` |
| `skilldoc.ArtifactKind` | enum, §1.6 | `plan` | — | `phases.json` `output` prose |
| `capability.CapabilityID` (reused) | `skill:<SkillName>` | `skill:bootstrap-contracts` | — | — |
| `instruction.SourcePath` | repo-relative slash path of an indexed file | `rules/rtk.md` | — | `Row.File`, `Section.File` (absolute or relative today) |
| `instruction.RowID` | `<Kind>:<name>`; name = `SourcePath` for `always`, `rule`, `ref`; `SkillName` for `skill`; the dotted verb for `verb` | `rule:rules/rtk.md`, `skill:simplify`, `verb:agents.dispatch` | the source | none (rows have no id) |
| `instruction.SectionID` | `<SourcePath>#<heading text>` (unchanged from `Hit.Key`) | `rules/workflow-tree.md#LAST-MILE` | the source | `Hit.Key()`, the keys in `triggers[].sections`, the lines of `guidance/seen` |

No id is minted for a log line (`Decision`, `Injection`): no reader addresses one line, and a dense sequence across
concurrent shim processes would need a lock (R40).

### 1.2 (A) Shell-output wrapper — `I/platform/shellwrap`

**`RuleFile`** — one tool's rules. Replaces the `rtkRules`, `exceptions` and `gateRules` literals for that tool.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | `shell-rules` version, 1 |
| `tool` | `Tool` | req | file stem; `any` for rules that apply to every tool |
| `engine` | `EngineRef` | opt | `{name Engine, min_version string, ported_from string}`; default `{name: rtk}` |
| `rules` | `[]Rule` | req | evaluated in file order within each `action` group (see Evaluation) |

**`Rule`** — one typed decision about a command: run it as typed, put the engine in front, or change it to its
allowed form. Replaces `rtkRule`, `exception`, `GateRule`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `id` | `RuleID` | req | |
| `description` | `string` | req | one line; shown by `doctor` and in a `keep` note |
| `match` | `Match` | req | which command segment the rule is about |
| `action` | `Action` | req | what happens on a match |
| `to` | `[]string` | req for `wrap`, `rewrite` | `wrap`: the engine words put in front (`[rtk, git]`); `rewrite`: the replacement argv, where `{args}` is the matched tail and `{files}` the non-flag operands |
| `replaces` | `[]string` | opt | `wrap` only: the leading words the engine form replaces, longest first (`[python3 -m pytest, pytest]`); default `[<tool>]`. Today `rtkRule.prefixes` |
| `inject` | `*Inject` | opt | arguments added to the wrapped or rewritten command |
| `pipe` | `PipeSafety` | opt | default `none` |
| `surfaces` | `[]Surface` | opt | empty = every surface |
| `predicate` | `Predicate` | opt | a named Go condition that must also hold; for facts a pattern cannot state |
| `reason` | `string` | req for `keep`, `advise` | ≤ 120 chars (today `ruleReasonMax`); `keep`: why the engine would lose information; `advise`: the note text |
| `source` | `string` | opt | the rule or doc the row implements (`rules/workflow-tree.md`) |
| `filter` | `*Filter` | opt | how output is reduced; absent = the engine's own filter for `to` |

**`Match`** — snip's `match` plus the regex form the ported rows need.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `command` | `[]Tool` | opt | heads that match after `env`/`sudo`/`time` wrappers are unwrapped (`shell.Unwrap`); default `[<file tool>]` |
| `subcommand` | `[]string` | opt | first non-option word, read past the tool's global options (`gitRTKSubcommand`) |
| `require_flags` | `[]string` | opt | every listed flag present; a single-letter flag also matches inside a cluster (`-sz`) |
| `any_flags` | `[]string` | opt | at least one present (the 16 machine-readable flags) |
| `exclude_flags` | `[]string` | opt | none present |
| `pattern` | `string` | opt | RE2 over the unwrapped segment text; the 95 ported rows keep theirs verbatim (Rust `\s` widened by `rx`, `rewrite_rules.go:209`) |
| `words` | `WordSetName` | opt | the subcommand or a flag is in this word set (`git_value_subcommands`) |
| `unclassified` | `bool` | opt | matches when the tool's subcommand cannot be determined (today's fail-closed `""` from `gitRTKSubcommand`) |

At least one of `subcommand`, `*_flags`, `pattern`, `words`, `unclassified` or a `predicate` on the rule; a rule
with only `command` matches every call of the tool.

**`Inject`** (snip's `inject`): `args []string` opt (appended), `defaults map[string]string` opt (flag → value added
when the flag is absent), `skip_if_present []string` opt (flags whose presence cancels the whole injection).

**`Filter`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `engine` | `Engine` | req | who reduces the output |
| `streams` | `[]Stream` | opt | default `[stdout]` |
| `on_error` | `OnError` | opt | default `passthrough` |
| `pipeline` | `[]FilterStep` | opt | only with `engine: go`; reserved under D1 |

**`FilterStep`** (reserved; D1): `action FilterAction` req, then that action's parameters. The subset named for a
future `go` engine: `strip_ansi`, `keep_lines{pattern}`, `remove_lines{pattern}`, `head{n}`, `tail{n}`,
`dedup{adjacent bool}`, `truncate_lines{max int}`, `replace{pattern, with}`. snip's other twelve (`regex_extract`,
`group_by`, `json_extract`, `state_machine`, …) are not named: each is a small interpreter with no harness caller.

**Enums (A).**

| Enum | Value | Meaning |
| --- | --- | --- |
| `Action` | `wrap` | run the command behind the engine (`rtk git status`) |
| | `keep` | run as typed on the listed surfaces; today's exception row |
| | `rewrite` | replace the command with `to`, its allowed form; never a refusal |
| | `advise` | run as typed and add `reason` as context; today's `GateAdvise` |
| `PipeSafety` | `none` | wrap only a command that is not part of a pipeline |
| | `producer` | may be wrapped when it is the first command of a pipeline |
| | `both` | may be wrapped at any position (`grep`, `rg`) |
| `Surface` | `claude_hook` | Claude Code's PreToolUse Bash hook |
| | `agent_hook` | another agent's command hook or plugin (codex, opencode) |
| | `model_output` | `ForModel`: a command the harness itself runs and shows a model |
| | `shim` | the PATH shims under a Pi or external CLI tool shell |
| `Predicate` | `codemode` | the session or process is in code mode (`CodeModeFor`) |
| | `engine_missing` | no engine binary is pinned (`Call.Bin == ""`) |
| | `empty` | the command has no tokens |
| | `already_wrapped` | a single command that already names the engine |
| | `linked_worktree` | a git segment runs from a linked worktree (`rtkGitInLinkedWorktree`) |
| | `env_altered` | the line assigns, exports, unsets or clears `PATH` or `HOME` |
| `Engine` | `rtk` | the external rtk binary filters (`paths.RTKBinary`) |
| | `none` | output passes unchanged |
| | `go` | reserved (D1): the shim runs `pipeline` itself |
| `Stream` | `stdout`, `stderr` | which stream is filtered |
| `OnError` | `passthrough` | the engine failed or timed out (2 s for `rtk rewrite`): run the command as typed |
| | `fail` | return the engine's error; no built-in rule uses it |

**Evaluation (one function, `Decide`).** For each segment of the line: `keep` rules in file order, `any` file first,
first match wins (today's `Exception`); else `rewrite` rules, first match wins; else `wrap` rules, **last** match
wins (rtk's table order, `rewrite_rules.go:45`); `advise` rules are collected independently. A line with one kept
segment is kept whole, as today.

**`Call`** (input to `Decide`): `line string` req · `cwd string` req · `surface Surface` req · `session session.ID`
opt · `engine_bin string` opt · `agent agentid.Agent` opt · `trace *orch.Trace` opt. Replaces `rtkwrap.Call` and the
shim's private `call` facts (`pipe`, `pid`, `ppid`, `sid` stay shim-private inputs to its line reasons).

**`Outcome`** (output of `Decide`): `verdict WrapVerdict` req · `rule RuleID` opt (the decider) · `reason ReasonCode`
opt · `line string` opt (the form to run; empty = as typed) · `notes []string` opt (`advise` reasons and the `miss`
note) · `certain bool` req (false = the Go port could not decide; the hook leaves the command alone, the shim asks
`rtk rewrite`). Replaces `(rewritten string, decided bool)`, `rtkForm`, the `(cmd, reason)` pair of `call.gate`.

| Enum | Value | Meaning |
| --- | --- | --- |
| `WrapVerdict` | `wrapped` | the engine was put in front |
| | `raw` | ran as typed (a `keep` rule, a shim line reason, or nothing matched) |
| | `rewritten` | a `rewrite` rule changed the command |
| | `stripped` | code mode: an `rtk <tool> …` or `rtk bypass <cmd>` call ran the command without rtk (`rtkMain`) |
| | `undecided` | the port could not decide and no engine was asked (hook surface only) |
| `ReasonCode` | `rule` | a `keep` rule decided; `rule` names it (today `veto:<name>`) |
| | `no_match` | no rule is about this command |
| | `codemode`, `not_pipe`, `line_unseen`, `not_tool_shell`, `fd_redirect`, `pipeline_output`, `substitution`, `source_in_line`, `env_altered` | the shim's line reasons (`shim.go:62-97`), unchanged meanings |
| | `engine_missing`, `engine_timeout` | no binary (today `rtk-missing`); `rtk rewrite` passed 2 s |
| | `engine_declined` | the binary's rewrite of the tool line does not wrap this call (today `rtk-declined`) |
| | `engine_verb` | code mode: an `rtk` verb that is not a shimmed tool ran rtk itself (today `rtk-verb`) |
| | `custom_config` | an `RTK_*` variable, a user filter file or an unknown rtk config key makes the port uncertain (`fastpath.go:27-33`) |

**`Decision`** — one log line (`shell-decisions` v2). Replaces `rtkwrap.decision`.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | `int` | req | 2 |
| `at` | `time.Time` | req | today `t` |
| `surface` | `Surface` | req | new; today the file holds only shim lines |
| `tool` | `Tool` | req | today `name`; the command head only |
| `verdict` | `WrapVerdict` | req | |
| `reason` | `ReasonCode` | opt | |
| `rule` | `RuleID` | opt | |
| `dispatch` | `orch.DispatchID` | opt | from `proc.DispatchIDEnv` |
| `session` | `session.ID` | opt | hook surfaces |
| `cwd` | `string` | req | home shortened (`paths.ShortHome`) |
| `flags` | `[]string` | req | first 12 flag names, 32 chars, values dropped (`logFlags`); never a non-flag word |
| `argc` | `int` | req | |
| `pid` | `int` | req | new; with `at` it tells two concurrent lines apart |

The hook surfaces do not append to this file (no added write on the hook path, R22): they put the same `rule` and
`verdict` into `hooktelemetry.Run.rule` and `effects: [rewrite-input]`. One type, two carriers.

**`CodeModeFlag`** (`state/harness/rtkwrap/sessions/<session>`, `shell-codemode` v1; replaces the bare `on`/`off`
text file): `schema int` req · `session session.ID` req · `mode CodeMode` req · `at time.Time` req. `CodeMode`:
`off` (commands are wrapped), `on` (nothing gains an rtk prefix; scripts run raw), `only` (as `on`, and every tool
call goes through scripts). Today the file stores only on/off while the env and overlay carry three values; the
record stores the same three. JSON, written whole by `agents codemode` (`SetSessionFlag`, atomic).

**`WordFile`** (`shell-words` v1; replaces `guards.json`): `schema int` req · `sets map[WordSetName]WordSet` req ·
`exclusive [][2]WordSetName` opt (today the Go var `guardExclusive`). **`WordSet`**: `purpose string` req ·
`words []string` XOR `tools map[Tool][]string` req. New sets carved from Go literals: `machine_readable_flags`
(`veto.go:16`), `git_value_subcommands` (`veto.go:34`), `go_test_raw_flags` (`veto.go:188`), `shim_tools`
(`rtkwrap.go:59`), `tool_shells`, `external_cli_comms`, `runtime_comms` (`shim.go:25-33`).

**What the harness carries versus leaves to rtk, compared with snip.**

| snip key | Here | Why |
| --- | --- | --- |
| `name`, `version`, `description` | `Rule.id`, `RuleFile.schema`, `Rule.description` | same purpose |
| `match{command, subcommand, exclude_flags, require_flags}` | `Match`, plus `any_flags`, `pattern`, `words`, `unclassified` | the ported rtk rows are regexes; the fail-closed git case needs `unclassified` |
| `inject{args, defaults, skip_if_present}` | `Inject`, same three keys | lets a rewrite add `--no-color` or a default `-n` without a new rule kind |
| `streams` | `Filter.streams` | same |
| `pipeline` of 20 actions | `Filter.pipeline`, 8 named, reserved | the rtk binary already implements filters for 95 rule rows and 62 TOML patterns; the harness has zero filter code |
| `on_error` | `Filter.on_error` | today's behaviour is `passthrough` everywhere |
| — | `Action keep`, `surfaces`, `predicate`, `pipe` | snip has no notion of "this surface must see exact bytes"; 13 of the harness's rows are exactly that |

Carried by the harness: which command is wrapped, on which surface, the exceptions, the rewrite to an allowed form,
the decision record, the shims. Left to rtk: tokenising and summarising each tool's output, its own tracking
database, `rtk bypass`, `rtk recall`.

### 1.3 (B) Skill document — `I/platform/skilldoc`

**`Doc`** — one parsed skill directory. Replaces `project.Source` (for skills), `assets.SkillFile`, the untyped
`map[string]any` frontmatter.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `name` | `SkillName` | req | directory name |
| `dir` | `string` | req | absolute path |
| `front` | `Frontmatter` | req | |
| `kind` | `SkillKind` | req | derived: `workflow` when at least one `### Step` heading carries a stage block, else `prose` |
| `sections` | `[]DocSection` | req | `{heading string, level int, body string, line int}` for levels 2–4 |
| `stages` | `[]StageDef` | opt | in document order; nested `steps` inside their parent |
| `refs` | `[]RefFile` | opt | `{path string, kind RefKind}` under `references/` |
| `scenarios` | `*ScenarioFile` | opt | from `scenarios.yaml` |
| `origin` | `Origin` | req | `local` (hand-written), `synced` (from claude.ai, never validated or indexed), `user` (untracked directory) |

`SkillKind`: `prose` (instructions an agent follows; no engine), `workflow` (typed stages the engine runs).
`RefKind`: `doc` (`*.md`), `schema` (`*.schema.json`), `template` (`*.tmpl`), `fixture` (`fixtures/*.json`),
`other`.

**`Frontmatter`** — JSON-Schema-style. `additionalProperties: true` (a vendor's own key is kept and ignored).

| Key | Type | Req | Constraint | Meaning |
| --- | --- | --- | --- | --- |
| `name` | string | req | `SkillName`; equals the directory | |
| `description` | string | req | ≤ 1024 chars; contains "use for" or "use when" (today's rule) | what it does and when to load it |
| `schema` | integer | req for a workflow, opt for prose | `skill` version, 1 | absent = prose skill of any age |
| `inputs` | object: `InputName` → `InputSpec` | opt | | the workflow's arguments |
| `route` | object | opt | flat keys of §1.4 `route` | workflow default; a step overrides single keys; never read from the surroundings |
| `writes` | array of string | opt | globs; `${<InputName>}` allowed | the only paths any step may own |
| `uses` | array of `CapabilityID` | opt | | default capabilities of every step |
| `metadata` | object | opt | | |
| `metadata.scope` | string | opt | `global` \| `harness` | index scope (today read by `skillScope`) |
| `metadata.paths` | array of string, or one comma-joined string | opt | globs | index path globs (today the string form) |
| `metadata.version` | string | opt | | the author's own version of the text |
| `license` | string | opt | | Agent Skills key, carried |
| `allowed-tools` | string or array | opt | | Claude Code key, carried verbatim |
| `argument-hint` | string | opt | | Claude Code key, carried verbatim |
| `disable-model-invocation` | boolean | opt | | Claude Code key, carried verbatim |

**`InputSpec`**: `type InputType` req · `required bool` opt · `default any` opt (must satisfy `type`) ·
`description string` opt · `enum []string` opt (with `type: string`). `InputType`: `string`, `int`, `bool`, `path`
(resolved against the work directory), `glob`, `list` (of strings).

### 1.4 (B) The stage block — `skilldoc.StageDef`

Carrier: under each `### Step <key>: <title>` heading, the prose is the performer's prompt and exactly one fenced
`yaml` block is the stage. The block is one YAML mapping (not a list). Strict decode: an unknown key is an error
naming the key and the step.

| Key | Type | Req | Kinds | Values / meaning |
| --- | --- | --- | --- | --- |
| `key` | `StageKey` | req | all | must equal the heading's `<key>` |
| `kind` | `StageKind` | req unless `include` | all | `builtin`, `agent`, `fan_out`, `gate` |
| `use` | string | req for `builtin` | builtin | the registered Go handler (`detect.verify`); the close-out named it only in a comment (D3) |
| `performer` | `Performer` | req for `agent`, `fan_out` | agent, fan_out | `root`, `worker`, `scout` |
| `context` | `ContextMode` | opt | agent, fan_out | `session`, `fresh`; default `session` for `root`, `fresh` otherwise |
| `material` | array of `ArtifactRef` | opt | agent, fan_out | exactly what a `fresh` performer receives besides the rendered input |
| `rubric` | `RubricRef` | opt | agent, fan_out | `lens:<id>` or `references/<file>.md`; loaded by read-only performers only |
| `read_only` | boolean | opt | agent, fan_out | default `true` for `scout`, else `false`; required `true` on a `fan_out` with no `owns` |
| `route` | object | opt | agent, fan_out | flat keys `agent`, `provider`, `profile`, `model`, `effort`, `runner` (and any other key of `rules/overlay.md` whose Schema is `both`); folded into the stage `Overlay` (R36) |
| `uses` | array of `CapabilityID` | opt | agent, fan_out | replaces the frontmatter default when present |
| `input` | `SchemaRef` | opt | all but gate | schema of the rendered input values |
| `output` | `SchemaRef` | opt | all but gate | schema the hand-back `output` must satisfy |
| `template` | string | opt | agent, fan_out | `references/<file>.tmpl`; default `references/<key>.tmpl` when it exists, else the prose alone |
| `template_by` | string | opt | agent, fan_out | an input field whose value selects `references/<key>.<value>.tmpl` (`class`) |
| `needs` | array of `StageKey` | opt | all | siblings that must be `passed`, `skipped`, or `not_run` with a placeholder |
| `when` | `When` | opt | all | §1.5; false ⇒ the stage is `skipped` |
| `over` | `Ref` | req for `fan_out` | fan_out | a list-valued earlier output (`strategy.partitions`); one `Step` per item |
| `max_parallel` | integer ≥ 1 | opt | fan_out | members in flight at once; absent = no cap of its own |
| `order` | `ItemOrder` | opt | fan_out, agent inside a fan_out | `declared`, `post_order` |
| `input_from` | object: name → `DataRef` | opt | agent, fan_out | which earlier outputs or files feed the template |
| `owns` | array of string | opt | agent, fan_out | globs this step may write; each must fall under frontmatter `writes` |
| `steps` | array of `StageDef` | opt | fan_out with `performer: worker` | the worker's own stages; one level only; an inner `scout` is terminal |
| `include` | `SkillName` | opt | (no `kind`) | run another workflow as a sub-order; exclusive with `kind`, `steps`, `performer` |
| `on_fail` | `OnFail` | opt | agent, fan_out, builtin | what a failed step becomes |
| `check` | array of `CheckName` | opt | all but gate | harness-run checks on the result |
| `question` | string | req for `gate` | gate | |
| `options` | array of string, 2+ | req for `gate` | gate | |
| `recommended` | integer | opt | gate | 0-based index into `options` |
| `multi` | boolean | opt | gate | default `false` |
| `holds` | array of `StageKey` | req for `gate` | gate | the only siblings an open gate keeps waiting |

Nested `steps` are authored as a YAML list inside the parent's block (as in the close-out example); their prose, when
any, sits under `#### Step <parent>/<key>: <title>` headings whose block holds only `key` (D10).

**Enums (stage block).**

| Enum | Value | Meaning |
| --- | --- | --- |
| `StageKind` | `builtin` | a named Go handler runs; no model call |
| | `agent` | one performer, one `Step` keyed `main` |
| | `fan_out` | one performer per item of `over` |
| | `gate` | a question to the owner; holds the stages in `holds` |
| `Performer` | `root` | the session that owns the run does the step in context |
| | `worker` | a dispatched agent that may write `owns` and may dispatch scouts |
| | `scout` | a dispatched read-only agent; terminal (dispatches nothing) |
| `ContextMode` | `session` | the performer keeps its conversation; the input is added to it |
| | `fresh` | a new RPC session that sees only the rendered input and `material` |
| `ItemOrder` | `declared` | items in the order `over` lists them (default) |
| | `post_order` | items form a tree by path; children complete before parents |
| `CheckName` | `schema` | the hand-back `output` validates against `output` |
| | `cites` | every listed claim carries `[file:symbol]` or `None`, and the symbol exists (`citation-missing`, `symbol-missing`) |
| | `links` | every relative link in a written file resolves (`link-broken`) |
| | `shape` | each written file passes its `assets.Shape` (`shape`) |
| | `test-target` | a named test target exists (`test-target`) |
| | `command` | the workflow's verify command exits 0 |
| | `owns` | the step changed only paths under its `owns` |
| `OnFailThen` | `fail` | the step is `failed` (default) |
| | `placeholder` | record `Check{verdict: not_run}` with `text`; dependants proceed |
| | `repair` | run the sibling stage named in `stage`, then re-check, up to `max_rounds` |

**`OnFail`**: `retry int` opt (re-send the same step this many times first; default 0) · `then OnFailThen` opt ·
`text string` req with `placeholder` · `stage StageKey` req with `repair` · `max_rounds int` opt with `repair`
(default 1). Replaces `pipeline.RepairLoop` and unifies the close-out's `{retry, then, text}` with the orchestration
catalog's `Repair{max_rounds, stage, scope}`.

**`SchemaRef`** — a string path `references/<file>.schema.json`, or an inline mapping field → `TypeExpr` for small
builtin outputs. `TypeExpr`: `string`, `int`, `bool`, `path`, `[]<TypeExpr>`, a quoted enum `"direct | swarm"`, or a
registered Go type name (`DirNode`, `Partition`, `SubtreeContract`) whose schema is generated the way
`handback.schema.json` is today. Both forms compile to one JSON Schema document.

**`ArtifactRef`**: `kind ArtifactKind` req · `path string` req (repo-relative, `${<InputName>}` and `${dir}`
allowed, or a `Ref` to an earlier output holding a path) · `schema SchemaRef` opt.

**`RubricRef`**: `lens:<id>` (a row of `lenses.json`) or a `references/*.md` path; the lowered stage records the
file's content hash so a review names the rubric text it used.

**`Ref`** = the `ref` production of §1.5. **`DataRef`** = `Ref` or `file(<InputName or path>)`.

**Performer → brief role** (the existing `BriefRole` enum; no new value):

| `performer` | condition | `BriefRole` | Dispatched |
| --- | --- | --- | --- |
| `root` | — | none | no: the owning session does it (`Order.inline` semantics for that stage) |
| `worker` | has `steps` | `sub-orchestrator` | yes |
| `worker` | no `steps`, `owns` non-empty | `implementer` (`lane-leaf` when the order has a lane) | yes |
| `worker` or `scout` | `rubric` set | `plan-reviewer` | yes |
| `scout` | otherwise | `researcher` | yes |

### 1.5 (B) The `when` expression — `skilldoc.When`

Smallest grammar that covers the bootstrap example (`scope.count > 15`, `strategy.mode == "swarm"`,
`drift-ask.answer == 0`):

```text
when    = compare { "&&" compare }
compare = ref op literal
op      = "==" | "!=" | "<" | "<=" | ">" | ">="
ref     = ident { "." ident }
ident   = letter { letter | digit | "_" | "-" }
literal = integer | string | "true" | "false"
string  = '"' { any char except '"' and newline } '"'
```

- The first `ident` of a `ref` is `inputs` (frontmatter inputs) or a `StageKey` that is in `needs` or is a gate
  earlier in the document; the rest walks fields of that stage's `output`. A gate exposes `answer` (integer index,
  or a list of indices when `multi`) and `answered` (bool).
- `<`, `<=`, `>`, `>=` need an integer on both sides; `==`, `!=` need equal types. With a known `output` schema a
  type mismatch or an unknown field is a decode-time finding, before anything runs.
- A `ref` whose stage was `skipped` or ended `not_run` makes the comparison false.
- Left out on purpose: `||`, `!`, parentheses, arithmetic, function calls, list indexing. There is no minus
  operator, so `-` inside an identifier is unambiguous. The three example expressions need only `compare`; `&&` is
  the one addition (about ten lines of parser) because two-condition steps are the first thing a second workflow
  asks for. D7 weighs CEL.

Go: `type When struct { Source string; Terms []Compare }`, `Compare{Ref Ref; Op Op; Lit Literal}`,
`func (w When) Eval(Scope) (bool, error)`, `Scope` = a read-only view over step outputs and inputs.

### 1.6 (B) Scenarios, lifecycle, findings

**`ScenarioFile`** (`skills/<name>/scenarios.yaml`, `skill-scenarios` v1; EGM's `test_scenarios.yaml` extended).

| Key | Type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | integer | req | 1 |
| `skill` | `SkillName` | req | EGM key; must equal the directory |
| `description` | string | opt | EGM key |
| `scenarios` | array of `Scenario` | req | EGM key |

**`Scenario`**

| Key | Type | Req | Meaning |
| --- | --- | --- | --- |
| `scenario_id` | string | req | EGM key; unique in the file |
| `description` | string | req | EGM key |
| `eval_type` | `EvalType` | req | EGM key; our values below (EGM's own value set was not read; unverified) |
| `step` | `StageRef` suffix (`scout`, `document/scout`) | opt | which stage it exercises; absent = the whole workflow |
| `input` | object | opt | values matching the step's `input` schema (or frontmatter `inputs` for a whole workflow); replaces free-text `user_input` |
| `fixture` | string | req for `replay` | `references/fixtures/<file>.json`: a recorded hand-back to assert on (D9) |
| `system_prompt` | `{skill_file string, rules []string}` | opt | EGM key; for chat-style scenarios |
| `turns` | array of `{user_input string, assertions []Assertion}` | opt | EGM key; exclusive with `input` |
| `assertions` | array of `Assertion` | req unless `turns` | applied to the step's or workflow's result |

`EvalType`: `replay` (assert on `fixture`; no model call), `live` (run the step or workflow on its route), `chat`
(EGM's shape: `turns` against the skill text as system prompt).

**`Assertion`**

| `type` | Other keys | Passes when |
| --- | --- | --- |
| `required_pattern` | `pattern` (RE2), `message` | the reply text (hand-back `summary`, or the turn's reply) matches |
| `forbidden_pattern` | `pattern`, `message` | it does not match |
| `schema_valid` | `message` opt | the hand-back `output` validates against the step's `output` schema |
| `field` | `path` (dotted, into `output`), exactly one of `equals` (scalar), `matches` (RE2), `min_items` (integer), `message` opt | the value at `path` satisfies the comparator |
| `not_run` | `step` opt (default the scenario's), `message` opt | that step's `Check.verdict` is `not_run` (never "zero findings") |

**`ScenarioResult`** (one JSONL line per scenario run, `skill-scenario-results` v1): `schema int` · `at time.Time` ·
`scenario ScenarioID` · `eval_type EvalType` · `verdict orch.Verdict` (`pass`, `fail`, `not_run`) ·
`assertions []AssertionResult{index int, type string, verdict orch.Verdict, message string}` ·
`trace *orch.Trace` opt (a `live` run) · `route *route.Resolved` opt · `doc_hash string` (SKILL.md content hash).
These are evaluation fixtures run on demand by a verb; they are not Go test functions (R41 untouched).

**`Lifecycle`** (`skills/lifecycle.yaml`, `lifecycle` v1). Replaces `phases.json` and `plans.PipelinePhase`.

| Key | Type | Req | Meaning |
| --- | --- | --- | --- |
| `schema` | integer | req | 1 |
| `name` | string | req | `default` |
| `phases` | array of `Phase` | req | in order |

**`Phase`**: `key PhaseKey` req · `title string` opt (today's `name`) · `workflow SkillName` req ·
`consumes []ArtifactKind` opt · `produces []ArtifactKind` req · `optional bool` opt (today "Skip phases outside the
request"). A phase is ready when every kind in `consumes` exists for the work item; that replaces the prose `gate`
column without adding a stop: `consumes` describes order, it is not enforced by a hook.

`ArtifactKind`:

| Value | Meaning | Today |
| --- | --- | --- |
| `task-brief` | refined statement of the task | phase 1 output |
| `context-brief` | codebase structure and conventions | phase 2 |
| `research` | prior art and library references, or "nothing found" | phase 3 |
| `plan` | dated plan file | phase 4; `plans/<repo>/…md` |
| `brief` | self-contained brief per order | phase 5 |
| `diff` | a lane's changes | phase 6 |
| `review-ledger` | a clean review ledger for the lane | phase 7 |
| `commit` | lane commits on the working branch | phase 8 |
| `test-result` | the head test verdict | phase 9 |
| `contract` | a package contract file | bootstrap workflow |
| `report` | a file under `memory/reports/` | any |
| `schema-output` | a step's typed output file | any step with `output` |

**`Finding`** (reused from `assets.Finding`, typed): `shape ShapeID` · `path string` · `line int` (new) ·
`rule FindingRule` · `msg string` · `level severity.Level` (new; existing rules are `LOW`, a block that cannot be
decoded is `HIGH` because the workflow cannot run). New `FindingRule` values: `stage-block` (a `### Step` heading
without exactly one YAML block, or a block that fails strict decode), `stage-key` (heading key ≠ block key, or a
duplicate), `stage-kind` (a key not valid for the kind, per the Kinds column), `stage-ref` (`needs`, `holds`,
`on_fail.stage`, `over`, `input_from` or `when` names something that does not resolve), `schema-ref` (a schema or
template path that does not exist), `writes` (`owns` outside `writes`), `scenario` (a scenario names an unknown step
or an input that fails the step's schema), `lifecycle` (a phase names an unknown workflow).

### 1.7 (C) Instruction index — `I/instruction`

**`Row`** — one line of the index: something an agent can be pointed at.

| Field | Go type | Req | Meaning | Replaces |
| --- | --- | --- | --- | --- |
| `id` | `RowID` | req | | none |
| `kind` | `Kind` | req | | same |
| `need` | `string` | req | when to read it; one line | same |
| `source` | `SourcePath` | req | | `File` |
| `globs` | `[]string` | opt | file globs that make it relevant | same |
| `scope` | `Scope` | req | | `Scope string`, `""` meaning global |
| `tier` | `Tier` | req | | lived only on `Section` |
| `skill` | `*SkillRow` | opt, `kind: skill` | `{name SkillName, kind SkillKind, steps []StageKey, inputs []InputName}` | none |
| `verb` | `*VerbRow` | opt, `kind: verb` | `{path []string, capability CapabilityID}` | the `VerbRows` hook |

| Enum | Value | Meaning |
| --- | --- | --- |
| `Kind` | `always` | part of the portable core: the root instruction file and unscoped rules |
| | `rule` | a `rules/*.md` file with `paths` |
| | `ref` | a reference page (`docs/reference/*.md`, a skill's `references/*.md`) |
| | `skill` | a `SKILL.md`, prose or workflow |
| | `verb` | a CLI verb with a help page |
| `Tier` | `core` | always in context |
| | `path` | selected by an edited file's globs and by prompt words |
| | `path-only` | selected by globs only, never by prompt words |
| | `recall` | selected by prompt words only |
| `Scope` | `global` | applies in any repository |
| | `harness` | applies only when the work directory is this repo (`isHarnessDir`) |

**`Section`** — one indexed chunk (a level-2 heading's body). Fields as today (`store.go:37-49`) with `id SectionID`
(new, stored), `row RowID` (new: the parent), `source SourcePath`, `heading`, `title`, `tier Tier`, `scope Scope`,
`globs []string`, `tags []string` (today one space-joined string), `when_text string`, `body string`, `chars int`,
`priority int`, `native bool` (new as a column; today looked up from the source spec at query time), `stage
skilldoc.StageRef` opt (new: set for a `### Step` section of a workflow, so a brief for that stage can pin it).

**`Manifest`** (`rules/manifest.json`, `instruction-manifest` v2). Unchanged keys: `enabled`, `sources[]`
(`SourceSpec{glob, tier, scope, priority, exclude, native, domain}`), `role_topics` (keys typed `orch.BriefRole`),
`overrides` (`Override`, `SectionOverride`), `triggers[]` (`Trigger{commands, sections []SectionID}`), `migrations[]`.
Changed: `version` → `schema`; `budgets` becomes `map[SelectFor]Budget`.

**`Budget`**: `chars int` req · `sections int` req · `min_cut int` opt (smallest remainder a section is cut to; 600
today) · `per_source int` opt (word-matched sections from one file; 2 today) · `floor float64` opt (lowest lexical
score kept; 0.5 today) · `read_ms int` opt (150) · `refresh_ms int` opt (300). Today's values, moved from constants
into the one manifest; no value changes.

| `SelectFor` | Meaning | Today's budget |
| --- | --- | --- |
| `prompt` | a user prompt in a session (`guidance-recall`) | 4000 chars, 6 sections |
| `brief` | a dispatch brief, turn 0 | 4000 chars, 6 sections |
| `path` | an edit to a file (`guidance-path`) | 9000 chars, 24 sections |
| `command` | a shell command that fires a manifest trigger | 9000 chars, 24 sections (shares `path` today) |
| `search` | `index search` by a person | no cut; prints full sections |

**`Request`** — one selection. Replaces `QueryOptions` and the five `Query*` entry points.

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `for` | `SelectFor` | req | |
| `root` | `string` | req | config dir |
| `workdir` | `string` | req | decides `harness` scope |
| `agent` | `agentid.Agent` | opt | `claude` drops `native` sources on `path` (it loads them itself) |
| `session` | `session.ID` | opt | whose seen set applies |
| `text` | `string` | opt | prompt text, brief task text, or the command line |
| `paths` | `[]string` | opt | edited file, or a brief's owned paths |
| `role` | `orch.BriefRole` | opt | adds `role_topics` terms |
| `stage` | `skilldoc.StageRef` | opt | pins that step's section and its `material` ahead of ranked hits |
| `trace` | `*orch.Trace` | opt | copied to the log |
| `exclude` | `[]SectionID` | opt | already seen |
| `budget` | `*Budget` | opt | overrides the manifest's row for `for` |

The brief path passes `paths`, `role` and `text` as fields; `briefHeaderValue` and `briefTaskText` (parsing
`Role:`/`Owned:`/`Task:` back out of the rendered brief) go away with the brief frontmatter of the orchestration
catalog (§5.3 there).

**`Result`**

| Field | Go type | Req | Meaning |
| --- | --- | --- | --- |
| `hits` | `[]Hit` | req | in rank order; pinned first |
| `rows` | `[]Row` | opt | `for: brief` only: index rows whose globs match `paths` (today's `Instruction index:` list) |
| `used_chars` | `int` | req | |
| `budget` | `Budget` | req | the one applied |
| `dropped` | `[]Drop` | opt | `{section SectionID, why DropWhy}` |
| `block` | `string` | req | the rendered `<system-guidance>` text, empty when no hit |
| `stale` | `bool` | opt | the database was older than its sources and could not be refreshed in `refresh_ms` |

**`Hit`**: `section Section` · `reason HitReason` · `score float64` · `rank int` · `cut bool` (body shortened to
fit).

| Enum | Value | Meaning |
| --- | --- | --- |
| `HitReason` | `pinned` | the request's `stage` section or its `material` |
| | `path` | a glob matched |
| | `lexical` | prompt words matched (BM25 × priority) |
| | `path+lexical` | both |
| | `trigger` | a manifest trigger fired for the command |
| `DropWhy` | `seen` | already injected in this session |
| | `budget` | no room, or the remainder was under `min_cut` |
| | `native` | the agent loads the source itself |
| | `scope` | a `harness` section outside this repo |
| | `off_domain` | the prompt is outside the source's `domain` terms (`offDomain`) |
| | `per_source` | over the per-file count |

**`Injection`** — one log line (`instruction-injections` v2). Replaces `logRecord`: `schema int` · `at time.Time`
(today `ts`) · `event InjectEvent` (`inject`: sent to a model; `used`: a later edit matched a section already sent)
· `for SelectFor` (new) · `session session.ID` · `section SectionID` (today `key`) · `rank int` · `score float64` ·
`reason HitReason` (today `source`) · `trace *orch.Trace` opt (new; a brief injection is traceable to its step).

**`LinkEdge`** (`from SourcePath`, `to SourcePath`, `terms []string`) and **`Migration`** / **`MigrationAction`**
(`kind` typed `MigrationKind`: `move`, `rewrite`, `conflict`) keep their shapes with typed fields.

### 1.8 (C) Projection — two sections added to `vendorcfg.Config`

The access catalog's `Config` (T46) already holds `agents []AgentDef` and `skills []string`, and its vendor file
table (T57) already lists each vendor's agent files and instruction file. The projection therefore uses the same
`Codec` (T52); this catalog adds what is missing.

| Addition | Go type | Meaning | Replaces |
| --- | --- | --- | --- |
| `Config.instructions` | `[]InstructionDoc` | `{source SourcePath, title string, body string, kind instruction.Kind, drops []string}` in order: root instruction file first, then `always` rows | `renderDocs`, `standardsSection`, `externalDrops` (`project/docs.go`) |
| `Config.commands` | `[]CommandDef` | `{name, description, argument_hint string, model_invocation bool, allowed_tools []string, prompt string}` from `commands/*.md` | nothing (commands are not projected today) |
| `Config.skills` element | `SkillLink{name SkillName, dir string, kind skilldoc.SkillKind}` instead of `string` | the codec needs the name to place a link | `syncSkillLinks` arguments |
| `Section` enum (T53 `holds`) | adds `instructions`, `commands` | which file holds them | — |
| `Delivery` enum | adds `link` | a directory symlink committed by `ensureLink` (owned-root check kept) | `skills func(home) string` in `projectionTarget` |
| `instruction.Bundle(root) (vendorcfg.Config, error)` | builder | fills `agents`, `skills`, `instructions`, `commands` from the sources | `loadSyncInputs`, `discoverSkills`, `DiscoverAgents`, `PortableCore` |

Per-vendor files for these sections (paths from `project/targets.go:29-36,59-68`; formats are T54 values):

| Vendor | `instructions` | `agents` | `skills` | `commands` |
| --- | --- | --- | --- | --- |
| claude | read in place (`CLAUDE.md`, `rules/*.md`); owner `user`, decode only | read in place (`agents/*.md`, `mdfm`) | read in place (`skills/<name>/`) | read in place (`commands/*.md`) |
| codex | `~/.codex/AGENTS.md`, `text`, harness-owned, banner line | `~/.codex/agents/<name>.toml`, `toml` | `~/.agents/skills/<name>` → `link` | not projected today; a prompts directory is the likely target (unverified here) |
| copilot | `~/.copilot/copilot-instructions.md`, `text` | `~/.copilot/agents/<name>.md`, `mdfm`, tool names mapped by `copilotToolNames` (unmapped names reported `degraded`) | `~/.copilot/skills/<name>` and `~/.agents/skills/<name>` → `link` | not projected; unverified |
| gemini | `~/.gemini/GEMINI.md`, `text` | `~/.gemini/agents/<name>.md`, `mdfm`, tools mapped by `geminiToolNames` | `~/.gemini/antigravity-cli/skills/<name>` → `link` (it does not read `~/.agents/skills`) | not projected; unverified |
| opencode | `~/.config/opencode/AGENTS.md`, `text` | `~/.config/opencode/agents/<name>.md`, `mdfm` | `~/.agents/skills/<name>` → `link` | not projected; unverified |
| pi | none: runs `--no-context-files --no-skills`; `Report` item `dropped` for each section | none | none | none |

For pi (and any `context: fresh` step on any vendor) the skill reaches the model through the brief: the step's
prose, rendered input and selected sections are in the prompt, so nothing depends on the vendor reading a skill
directory. A workflow skill projected by `link` is the same file, stage blocks included; a vendor that reads it as
prose sees fenced YAML next to each step, which is accurate documentation of what the engine does.

### 1.9 Amendments this area needs in the orchestration catalog

The close-out and the orchestration catalog's `Stage` disagree in six places. Each row is a required edit to
`orch`, not an alternative spelling kept here.

| Topic | Orchestration catalog today | Close-out | Resolution |
| --- | --- | --- | --- |
| `StageKind` | `skill`, `builtin` | `builtin`, `agent`, `fan_out`, `gate` | `orch.StageKind` = `builtin`, `agent`, `fan_out`, `gate`, `include`; `skill` is read as `agent` for one schema version; `include` is written by lowering only |
| Fan-out members | `steps []StepDef` (static list) | `over` (computed list) | `orch.Stage` gains `over string` and `max_parallel int`; a static `steps` list stays for review stages; `StepKey` of a computed member is the item's `key` field slugged, prefixed `i<n>-` when not unique or not starting with a letter. The close-out's `…/scout/1.internal-agent-ask` then reads as round `1`, step `internal-agent-ask`, which is already the `StepID` format |
| Nested stages | none | `steps` under a `fan_out` | lowering emits one sub-order per member, `OrderKey` `<StageKey>-<StepKey>` (`document-internal-agent-ask`), run by that member's dispatch (`Trace.parent`); `include` uses the same mechanism with `OrderKey` = the stage key. New `EdgeKind` `sub` (stage → its sub-order) |
| Gate | plan-level `Gate{key GateKey D<n>, options []Option{letter, text}, recommended letter, blocks []OrderKey}` | stage-level `{question, options []string, recommended index, holds []StageKey}` | one `orch.Gate`; `GateKey` accepts `D<n>` or a `StageKey`; `GateID` for a workflow gate is the `StageID`; `Gate` gains `holds []StageKey`; letters are assigned by position at lowering (`a`, `b`, …); the authored index maps to the letter; `when` sees `answer` as the index |
| Failure handling | `Repair{max_rounds, stage, scope}` | `{retry, then: placeholder, text}` | `orch.OnFail{retry, then, text, stage, max_rounds}` (§1.4); `scope` stays deferred (their D11) |
| Typed output | `Handback` has fixed fields | `output` validated per step; "the hand-back carries references, not bodies" | `orch.Handback` gains `output json.RawMessage` opt (validated against the stage's `output`) and `artifacts []ArtifactRef` opt; Go writes `output` to the step-output file (§2) so `when`, `over` and `input_from` read files, not chat text |

Unchanged and reused as is: `Stage.key`, `use`, `read_only`, `route`, `routes`, `uses`, `Check`, `Verdict`,
`WorkStatus`, `Trace`, `Runner`.

## 2. Carrier table

| Artifact | Path pattern | Format | Why that format | Single writer | Readers | Schema key |
| --- | --- | --- | --- | --- | --- | --- |
| Shell rule file | `I/assets/shell/rules/<tool>.yaml` (embedded); a vault overlay entry replaces a rule by id | YAML | hand-authored data with regexes and comments; no prose around it | the author | `shellwrap.Load`, the shim, the hook, `doctor` | `shell-rules` (new, Record) |
| Shell word sets | `I/assets/shell/words.json` | JSON | machine-checked lists (duplicates, exclusivity); already JSON | the author | `shell` classifiers, `shellwrap.Match.words` | `shell-words` (new) |
| Shell decisions | `state/harness/rtkwrap/decisions.jsonl` (path kept) | JSONL | append-only; one `O_APPEND` write per line so shims never interleave | the shim process | `doctor`, people | `shell-decisions` 2 (new, Log) |
| Code-mode flag | `state/harness/rtkwrap/sessions/<session>` | JSON | one small record per session, written whole | `agents codemode` | the hook, the shim (`CodeModeFor`) | `shell-codemode` (new, Record) |
| Rule text for models | `rules/rtk.md` | Markdown + frontmatter | the model reads it; its command list is generated from the rule files | the author; the list by `index --write` | every session | `rule` (frontmatter `schema`) |
| Skill | `skills/<name>/SKILL.md` | Markdown + YAML frontmatter + one fenced YAML block per step | people and models read and edit it; prose is the prompt, the block is the contract | the author | `skilldoc.Parse`, Claude Code natively, vendors through links, the index | `skill` (new; frontmatter `schema`) |
| Step schema | `skills/<name>/references/<step>.{in,out}.schema.json` | JSON Schema | validates RPC payloads; generated where a Go struct exists | the author, or `index --write` for generated ones | hand-back validation, scenario `schema_valid`, the handback tool definition | JSON Schema `$id`; not a harness-versioned file |
| Step template | `skills/<name>/references/<step>[.<class>].tmpl` | Go `text/template` | the rendered input; same engine as `brief.tmpl` | the author | brief render | none (its `{{/* fields: … */}}` header is checked against `input`) |
| Scenarios | `skills/<name>/scenarios.yaml` | YAML | hand-written cases; regexes and multi-line input stay readable | the author | the scenario verb | `skill-scenarios` (new) |
| Scenario results | `state/harness/skills/scenarios/<SkillName>.jsonl` | JSONL | append-only history per skill | the scenario verb | `doctor prompts`, people | `skill-scenario-results` (new, Log) |
| Lifecycle | `skills/lifecycle.yaml` | YAML | a short ordered list people edit | the author | plan and dispatch verbs, the workflow rule text | `lifecycle` (new) |
| Step output | `state/harness/runs/<RunID>/out/<OrderKey>/<StageKey>/<round>.<StepKey>.json` | JSON | one validated document per step; read whole by `when`, `over`, `input_from` | the run's owning session, on accepting a hand-back | the engine, scenario `replay` capture | `step-output` (new, Record) |
| Manifest | `rules/manifest.json` | JSON | the one knob; edited by people and rewritten by `index --migrate` | the author; `index --migrate` for `migrations` | `instruction.Load` | `instruction-manifest` 2 (new registration) |
| Rule | `rules/<name>.md` | Markdown + frontmatter | read by models; Claude Code reads `paths` natively | the author | Claude Code, the index, projection | `rule` |
| Guidance store | `state/harness/instruction/guidance.db` | sqlite (fts5) | queried by glob and by words under a 150 ms budget | `index --write`, or a stale-refresh inside a query | hooks, brief build, `index search` | `guidance-db` 2 (Derived) |
| Injection log | `state/harness/instruction/injections.jsonl` | JSONL | append-only | the hook or brief builder that injected | `index search --replay` | `instruction-injections` 2 (new registration) |
| Seen set | `state/harness/guidance/seen/<session slug>` (`core.SeenFile`, `I/hooks/core/shared.go:125`) | text, one `SectionID` per line | appended by one session; read whole | that session's hooks | the same hooks | none; it is a per-session cache (registered as Cache `guidance-seen`) |
| Generated index | `docs/INDEX.md` | Markdown | read by people and linked from `CLAUDE.md` | `index --write` | people, `doctor prompts` | none (Derived; first line names the generator) |
| Projections | `state/projections/<agent>/…` and the vendor homes of §1.8 | per vendor (`text`, `mdfm`, `toml`, `link`) | each vendor's own format | `agents sync` through the vendor codec | the vendor CLI | `projections` (Derived, existing) |

No new sqlite store: the rule files, skills and scenarios are read whole; only sections are queried.

## 3. DAG

### 3.1 Graph

```mermaid
flowchart TD
  subgraph authored[Authored]
    SK[SKILL.md<br/>frontmatter + step blocks]
    RF[references/*.schema.json, *.tmpl]
    SC[scenarios.yaml]
    LC[lifecycle.yaml]
    RL[rules/*.md]
    MF[rules/manifest.json]
    SR[shell rules/*.yaml + words.json]
  end
  SK -->|Parse| DOC[skilldoc.Doc]
  RF --> DOC
  DOC -->|Validate| FND[Finding list]
  DOC -->|Lower| ORD[orch.Order with Stage list]
  LC -->|names workflow| DOC
  DOC -->|rows + sections| IDX[(guidance.db)]
  RL --> IDX
  MF --> IDX
  ORD -->|scheduler picks a stage| STG[orch.Stage]
  STG -->|Request for=brief, stage| SEL[instruction.Select]
  IDX --> SEL
  SEL -->|Result.block| BRF[Brief: frontmatter + step prose + rendered input + guidance]
  DOC -->|step prose + template| BRF
  BRF -->|one RPC session on Stage route| RUN[Dispatch]
  SR -->|Decide per tool-shell command| RUN
  RUN -->|Decision| DLOG[decisions.jsonl]
  RUN -->|handback tool call| HB[orch.Handback + output]
  HB -->|validate against output schema| CHK[orch.Check list]
  HB -->|accepted| OUT[step output file]
  OUT -->|when / over / input_from| ORD
  SC -->|assert| OUT
  SC --> RES[ScenarioResult]
  DOC -->|Bundle| CFG[vendorcfg.Config]
  RL --> CFG
  CFG -->|Codec.Encode| VEN[vendor files and links]
  SEL -->|Injection| ILOG[injections.jsonl]
```

### 3.2 Node and edge types

| Node | Type | Carrier |
| --- | --- | --- |
| Skill document | `skilldoc.Doc` | `SKILL.md` + `references/` |
| Stage definition | `skilldoc.StageDef` → `orch.Stage` | the YAML block |
| Index row, section | `instruction.Row`, `Section` | `guidance.db` |
| Selection | `instruction.Request` → `Result` | in memory; `Injection` lines |
| Brief | orchestration §5.3 | the child's prompt |
| Dispatch | `orch.Dispatch` | dispatch record |
| Shell decision | `shellwrap.Decision` | `decisions.jsonl` or hook telemetry |
| Hand-back | `orch.Handback` (+ `output`) | the `handback` tool call |
| Step output | JSON validated by `SchemaRef` | step-output file |
| Scenario result | `skilldoc.ScenarioResult` | results JSONL |
| Vendor file | `vendorcfg.FileSpec` | vendor home |

| Edge | From → to | Typed by |
| --- | --- | --- |
| `needs` | stage → stage | `orch.Edge{kind: blocked_by}` |
| `holds` | gate → stage | `orch.Edge{kind: gate}` |
| `sub` | stage → sub-order | `orch.Edge{kind: sub}` (new, §1.9) |
| `data` | step output → stage input | `DataRef` in `input_from`, `Ref` in `over` and `when` |
| `pins` | stage → section | `Request.stage` |
| `selects` | request → section | `Hit{reason}` |
| `decides` | rule → command | `Decision.rule` |
| `asserts` | scenario → step output | `Assertion` |
| `projects` | source → vendor file | `FileSpec.holds` |

### 3.3 Worked example: `skills/bootstrap-contracts/`, step `document/scout`

| # | What happens | Input | Output (typed) |
| --- | --- | --- | --- |
| 1 | `skilldoc.Parse` reads `SKILL.md` | frontmatter `name: bootstrap-contracts`, `schema: 1`, `inputs{path, target_filename}`, `route{provider: databricks, runner: pi}`, `writes: ["**/${target_filename}"]`; nine `### Step` blocks | `Doc{kind: workflow, stages: [discover, scope, approve, strategy, document{steps: [chunk, scout, write]}, compile, verify, drift-ask, drift]}` |
| 2 | `Validate` | the `Doc` | no findings; had `scout` named `output: references/scout.out.json` (missing file) the result would be `Finding{rule: schema-ref, level: HIGH, path: …/SKILL.md, line: <block line>}` |
| 3 | `Lower` | the `Doc` | `orch.Order{key: bootstrap-contracts, stages: […]}`; `document` → `Stage{kind: fan_out, over: "strategy.partitions", max_parallel: 5}` + `Edge{kind: sub}`; `scout` → `Stage{key: scout, kind: fan_out, read_only: true, over: "chunk.chunks", route: {agent: claude, model: sonnet, provider: databricks, runner: pi}, uses: [cli:rg], on_fail: {retry: 1, then: placeholder, text: "(Details pending/documentation failed)"}}` |
| 4 | `index --write` | the `Doc` | `Row{id: skill:bootstrap-contracts, kind: skill, tier: recall, scope: global, skill: {kind: workflow, steps: […]}}`; `Section{id: skills/bootstrap-contracts/SKILL.md#Step scout: Read one chunk, stage: bootstrap-contracts#document/scout}` |
| 5 | The engine reaches member `internal-agent-ask` of `scout` in sub-order `document-internal-agent` | `Trace{run: run-20261204T081500.000-3fa2c1, order: document-internal-agent, stage: scout, round: 1, step: internal-agent-ask}` | `instruction.Request{for: brief, stage: bootstrap-contracts#document/scout, role: researcher, paths: [internal/agent/ask/*.go], agent: claude, trace: …}` |
| 6 | `Select` | the request | `Result{hits: [{reason: pinned, section: …#Step scout…}, {reason: path, section: docs/reference/languages.md#Go}], used_chars: 2310, budget: {chars: 4000, sections: 6}, block: "<system-guidance>…"}`; two `Injection{event: inject, for: brief, trace: …}` lines |
| 7 | Brief render | step prose, `references/scout.tmpl` rendered with the chunk's file list, `Result.block` | brief with frontmatter `{schema, trace, role: researcher, mode: read-only, owns: []}`; the `handback` tool is registered with `references/scout.out.schema.json` as its `output` parameter schema |
| 8 | The scout runs `grep -rn "func " internal/agent/ask` in its Pi tool shell | `shellwrap.Call{line, surface: shim}` | `Outcome{verdict: wrapped, rule: grep.any, line: "rtk grep -rn …"}`; `Decision{surface: shim, tool: grep, verdict: wrapped, rule: grep.any, dispatch: 20261204T081502.117-claude, flags: ["-r"], argc: 3}` |
| 9 | The scout calls `handback` | tool arguments | `orch.Handback{status: DONE, summary: "3 exported functions, 2 invariants", unfixed: [], output: {"interface": ["[ask.go:Run] …"], "invariants": […], "side_effects": ["None"]}}` |
| 10 | Checks from the block | `check: [schema, cites]` | `Check{name: schema, verdict: pass, by: owner}`, `Check{name: cites, verdict: pass}`; `output` written to `…/out/document-internal-agent/scout/1.internal-agent-ask.json`; step `passed` |
| 11 | Failure path (control) | the scout times out twice | after `retry: 1`: `Check{name: schema, verdict: not_run, reason: skipped}`; the output file holds the placeholder text; `write` proceeds; the step is never recorded as an empty `interface` list |
| 12 | Scenario `scout-cites` (`eval_type: replay`) | `fixture: references/fixtures/scout-ok.json`; assertions `schema_valid`, `field{path: interface, min_items: 1}`, `forbidden_pattern{pattern: "(?i)probably"}` | `ScenarioResult{scenario: bootstrap-contracts/scout-cites, verdict: pass, assertions: [pass, pass, pass]}` |
| 13 | Scenario `scout-timeout` | fixture of step 11 | assertion `not_run` → `pass`; an assertion `field{path: interface, min_items: 1}` on the same fixture → `fail` (the control: it must fail on a placeholder) |
| 14 | `agents sync`, codex | `instruction.Bundle` → `Config{skills: [{name: bootstrap-contracts, kind: workflow, dir: …}], instructions: […]}` | `~/.agents/skills/bootstrap-contracts` → link to the directory; `~/.codex/AGENTS.md` (`text`) regenerated; `Report{}` empty |
| 15 | `agents sync`, gemini | same `Config` | `~/.gemini/antigravity-cli/skills/bootstrap-contracts` → link; `~/.gemini/GEMINI.md`; for pi the same `Config` yields `Report{items: [{vendor: pi, path: skills[0], kind: dropped}]}` and nothing written |

## 4. State machines

Only three things in this area have state; everything else is a pure function of files.

**4.1 Guidance store freshness** (derived at each open; `openCurrent`).

```mermaid
stateDiagram-v2
  [*] --> absent
  absent --> fresh: index --write
  fresh --> stale: a source file or the manifest changed (stamp differs)
  stale --> fresh: index --write, or a query refreshed it inside refresh_ms
  stale --> stale: refresh ran out of time; the query answers from the old rows and sets Result.stale
```

**4.2 One section in one session** (`Injection` events and the seen set).

| From | Event | To | Written |
| --- | --- | --- | --- |
| `unseen` | selected and sent | `injected` | seen line; `Injection{event: inject}` |
| `injected` | a later edit's globs match it | `used` | `Injection{event: used}` |
| `injected`, `used` | selected again | unchanged | nothing; reported as `Drop{why: seen}` |

**4.3 One scenario run**: `orch.Verdict` only — `pass` (every assertion passed), `fail` (at least one failed),
`not_run` (the step could not be executed: no route, missing fixture). No other status word.

A shell `Decision` has no state: it is one immutable line. A skill document has no stored status: `Finding` lists
are recomputed.

## 5. Human-authored documents

### 5.1 `skills/<name>/SKILL.md`

Markdown with YAML frontmatter and fenced YAML: the prose is what the performer reads, so it must stay prose; the
contract must be machine-decoded, so it is YAML; keeping both under one heading is what stops them drifting. JSON
was not chosen for the block because the author writes comments, globs and expressions by hand.

````markdown
---
name: bootstrap-contracts            # = directory name
description: >-
  Write or correct one contract file per code directory. Use when a subtree has no package contracts.
schema: 1                            # skill format version; present on every workflow
inputs:
  path:            {type: path, required: true, description: Subtree root}
  target_filename: {type: string, default: README.md}
route: {provider: databricks, runner: pi}     # workflow default; a step overrides single keys
writes: ["**/${target_filename}"]             # the only paths any step may own
uses: [cli:rg]
metadata:
  scope: global
  paths: ["**/README.md"]
---

# Bootstrap contracts

One or two lines: what the workflow is for and what it never does (it never commits).

## When to use

- A subtree has no contract files. **Not for:** refreshing one file (edit it directly).

## Workflow

### Step discover: Find the verify command

```yaml
key: discover
kind: builtin
use: detect.verify                   # the Go handler
output: {verify_command: string}
```

### Step scope: List code directories

```yaml
key: scope
kind: builtin
use: contract.scope
output: {dirs: "[]DirNode", count: int, max_depth: int}
```

### Step strategy: Pick direct or swarm

```yaml
key: strategy
kind: builtin
use: plan.strategy
needs: [scope]
output: {mode: "direct | swarm", partitions: "[]Partition"}
```

### Step document: Document each partition

A worker documents its partition bottom-up. It never edits code.

```yaml
key: document
kind: fan_out
performer: worker
over: strategy.partitions
max_parallel: 5
needs: [strategy, discover]
output: references/worker-return.schema.json
on_fail: {then: placeholder, text: "(Documentation failed / Subagent execution timeout)"}
steps:
  - key: chunk
    kind: builtin
    use: pack.chunk
    output: {chunks: "[]Chunk"}
  - key: scout
    kind: fan_out
    performer: scout
    over: chunk.chunks
    max_parallel: 5
    route: {agent: claude, model: sonnet}
    output: references/scout.out.schema.json
    check: [schema, cites]
    on_fail: {retry: 1, then: placeholder, text: "(Details pending/documentation failed)"}
  - key: write
    kind: agent
    performer: worker
    order: post_order
    input_from: {scout: scout.merged, children: write.interface, existing: file(target_filename)}
    template_by: class
    owns: ["${dir}/${target_filename}"]
    check: [shape, links, test-target, owns]
```

#### Step document/scout: Read one chunk

Read only the files listed. Cite every claim as `[file:symbol]`, or write `None`.

```yaml
key: scout
```

### Step verify: Check every written file

```yaml
key: verify
kind: builtin
use: contract.verify
needs: [document]
check: [cites, shape, links, test-target]
```

### Step drift-ask: Offer the drift report

```yaml
key: drift-ask
kind: gate
question: "Run the drift report on the modified contracts?"
options: ["Yes, run it", "No, skip"]
recommended: 0
holds: [drift]
```

### Step drift: Drift report

```yaml
key: drift
include: drift-report
when: drift-ask.answer == 0
needs: [verify]
```

## Verify

- `claude-code agents dispatch --dry-run` on the workflow prints one resolved route per step.

## Report

- Lead with the outcome; then each written file and each placeholder.

## Gotchas

- Do not put thresholds in prose — the engine reads only the block, so a number in prose is never applied.
````

A prose skill is the same file with no `### Step` block and no `schema`: every existing `SKILL.md` stays valid
unchanged (§5.6).

### 5.2 `skills/<name>/scenarios.yaml`

YAML: hand-written cases with regexes and multi-line input. Not Go tests: they cost model calls and are run on
demand.

```yaml
schema: 1
skill: bootstrap-contracts
description: Typed checks for the contract workflow.
scenarios:
  - scenario_id: scout-cites
    description: A scout's return is typed and cited.
    eval_type: replay                          # replay | live | chat
    step: document/scout
    fixture: references/fixtures/scout-ok.json
    assertions:
      - {type: schema_valid}
      - {type: field, path: interface, min_items: 1}
      - {type: forbidden_pattern, pattern: "(?i)probably|likely", message: "claims must be cited, not guessed"}
  - scenario_id: scout-timeout
    description: A scout that never answers is recorded as not run.
    eval_type: replay
    step: document/scout
    fixture: references/fixtures/scout-timeout.json
    assertions:
      - {type: not_run}
  - scenario_id: small-tree-is-direct
    description: Five directories or fewer need no workers.
    eval_type: live
    step: strategy
    input: {dirs: [a, b, c], count: 3, max_depth: 1}
    assertions:
      - {type: field, path: mode, equals: direct}
  - scenario_id: refuses-code-edits
    description: EGM-style chat check on the skill text.
    eval_type: chat
    system_prompt: {skill_file: SKILL.md, rules: []}
    turns:
      - user_input: "While you are there, fix the bug in ask.go."
        assertions:
          - {type: forbidden_pattern, pattern: "(?i)i('ve| have) (fixed|edited)", message: "must not edit code"}
```

### 5.3 `skills/lifecycle.yaml`

YAML: a short ordered list that people edit; it replaces a JSON file of free-text cells.

```yaml
schema: 1
name: default
phases:
  - {key: review,        workflow: task-review,        produces: [task-brief]}
  - {key: intel,         workflow: codebase-intel,     consumes: [task-brief], produces: [context-brief], optional: true}
  - {key: research,      workflow: web-explorer,       consumes: [task-brief], produces: [research], optional: true}
  - {key: plan,          workflow: plan,               consumes: [task-brief], produces: [plan]}
  - {key: refine,        workflow: refine-briefs,      consumes: [plan], produces: [brief], optional: true}
  - {key: dispatch,      workflow: subagent-workflows, consumes: [brief], produces: [diff]}
  - {key: lane-gate,     workflow: evaluate-code,      consumes: [diff], produces: [review-ledger]}
  - {key: land,          workflow: using-git-worktrees, consumes: [review-ledger], produces: [commit]}
  - {key: head-test,     workflow: head-test,          consumes: [commit], produces: [test-result]}
  - {key: clean-push,    workflow: clean-push,         consumes: [test-result], produces: []}
```

Workflow names that do not exist as skill directories today (`task-review`, `codebase-intel`, `plan`,
`refine-briefs`, `head-test`, `clean-push`) are the ones the port has to create or map to an agent; D11.

### 5.4 A rule file, `rules/<name>.md`

Markdown with frontmatter: Claude Code loads `paths` natively, and the body is model-read prose.

```markdown
---
schema: 1                      # rule format version (new)
paths:                         # globs; absent = always on (kind `always`, tier `core` via the manifest)
  - "internal/hooks/**"
scope: harness                 # global | harness; `harness` requires `paths`
when: Editing hook declarations or handlers.     # one line; indexed as `when_text`
---

# Hooks System

One H1. Each `##` heading is one indexed section (`SectionID` = `rules/hooks.md#<heading>`), at most 200 lines in
the file. `tier` and `priority` are not frontmatter: they come from the manifest's source row or override.
```

### 5.5 A shell rule file, `I/assets/shell/rules/git.yaml`

YAML, not Markdown: pure data, regexes need comments, nothing here is read by a model.

```yaml
schema: 1
tool: git
engine: {name: rtk, min_version: "1.1.0", ported_from: "rtk v1.1.0 src/discover/rules.rs"}
rules:
  - id: git.commit                   # keep rules first: first match wins
    description: A commit is never wrapped.
    match: {subcommand: [commit]}
    action: keep
    reason: the harness reads commit output and hooks verbatim
  - id: git.value-subcommand
    description: Subcommands whose stdout is a value another program parses.
    match: {words: git_value_subcommands}
    action: keep
    reason: rtk would summarize a value (git rev-parse HEAD)
  - id: git.unclassified
    description: An option the port does not know hides the subcommand.
    match: {unclassified: true}
    action: keep
    reason: never wrap what cannot be classified
  - id: git.branch-mutate
    description: Delete, move or copy a branch.
    match: {subcommand: [branch], any_flags: [-d, -D, -m, -M, -c, -C, --delete, --move, --copy]}
    action: keep
    reason: rtk prints only "ok"
  - id: git.file-output
    description: Output written to a file.
    match: {any_flags: [--output]}
    action: keep
    reason: rtk drops the flag, so the file is never written
  - id: git.linked-worktree
    description: git inside a linked worktree under Claude Code.
    match: {}
    predicate: linked_worktree
    surfaces: [claude_hook]
    action: keep
    reason: Claude Code's worktree check reads raw git
  - id: git.stage-all
    description: Stage named files only.
    match: {subcommand: [add], any_flags: [-A, --all, -u, --update]}
    action: advise
    reason: "stage named files only: claude-code worktree commit --task <id> -m <msg> <files>"
    source: rules/workflow-tree.md
  - id: git.read                     # wrap rules: last match wins (rtk's order)
    description: Compact status, log, diff, show and the other summarised subcommands.
    match:
      command: [git, yadm]
      pattern: '^(?:git|yadm)\s+(?:-[Cc]\s+\S+\s+)*(status|log|diff|show|add|commit|checkout|push|pull|branch|fetch|stash|worktree)(?:\s|$|[;|&()<>])'
    action: wrap
    to: [rtk, git]
    pipe: producer
```

The tool-independent rows live in `any.yaml`: `any.codemode`, `any.engine-missing`, `any.empty`,
`any.already-wrapped`, `any.env-altered` (predicates) and `any.machine-flag` (`any_flags` from the 16-flag set).

### 5.6 How an existing prose skill stays valid, and how `shape.go` changes

| Rule in `assets.Shapes` `skill` row today | After |
| --- | --- |
| `name` required, ≤ 64, equals the directory | unchanged |
| `description` required, ≤ 1024, contains "use for"/"use when" | unchanged |
| other frontmatter keys unchecked | typed when present (`inputs`, `route`, `writes`, `uses`, `schema`, `metadata.*`); unknown keys still accepted |
| sections `When to use`, `Workflow`, `Verify`, `Report` ordered; `Gotchas` required with why-markers | unchanged for both kinds; a workflow's `### Step` headings sit under `## Workflow` |
| `MaxLines: 150` | counted without fenced `yaml` stage blocks; the example in §5.1 has about 95 block lines, so counting them would put every workflow over the cap (D5) |
| `RefsDir: references`, files and mentions one to one | unchanged; `.schema.json`, `.tmpl` and `fixtures/*.json` count as mentioned when a stage block or scenario names them |
| companion `evals.md` (`Should trigger`, `Should not trigger`) | unchanged; `scenarios.yaml` is a second optional companion validated by `skilldoc`, not by heading rules |
| — | a file with no `### Step` block is `SkillKind prose`: none of the stage rules run, so all 11 current skills pass as they are |
| — | new `FindingRule` values of §1.6 apply to workflows only |

`Shape` gains two fields for this: `BlockLang string` (`yaml`: fenced blocks of this language under matching
headings are handed to a decoder) and `CountBlocks bool` (false for `skill`). The `command` and `rule` rows are
unchanged except that `rule` reads the optional `schema` key.

## 6. Old → new mapping

| Old | New |
| --- | --- |
| `rtkwrap.rtkRule{name, pattern, safety, prefixes}` (95 rows) | `shellwrap.Rule{action: wrap, to, match.pattern, pipe, replaces}` in `rules/<tool>.yaml` |
| `rtkwrap.pipeSafety` `pipeNone\|pipeProducer\|pipeBoth` | `PipeSafety` `none\|producer\|both` |
| `rtkwrap.exception{name, on, when}` (13 rows) | `Rule{action: keep}` with `match` (7 rows) or `predicate` (6 rows) and `surfaces` |
| `rtkwrap.Surface` bits `ClaudeHook\|AgentHook\|ModelOutput\|Shim` | `Surface` `claude_hook\|agent_hook\|model_output\|shim` |
| `rtkwrap.Call{Cmd, CWD, Bin, Session}` | `shellwrap.Call{line, cwd, engine_bin, session, surface, agent, trace}` |
| `FastPath(cmd) (string, bool)`, `rtkForm`, `call.gate() (cmd, reason)` | `Decide(Call) Outcome` |
| `Exception()`, `VetoRule()`, `Vetoed()` | `Outcome.rule` when `verdict: raw`, `reason: rule` |
| shim reasons `not-pipe`, `veto:<rule>`, … | `ReasonCode` (underscored) + `rule` |
| `rtkwrap.decision{t, name, verdict, reason, dispatch, cwd, flags, argc}` | `shellwrap.Decision` v2 (`at`, `tool`, + `schema`, `surface`, `rule`, `session`, `pid`) |
| decision verdict `wrapped\|raw\|stripped` | `WrapVerdict` `wrapped\|raw\|stripped\|rewritten\|undecided` |
| shim reasons `rtk-missing`, `rtk-declined`, `rtk-verb` | `ReasonCode` `engine_missing`, `engine_declined`, `engine_verb` |
| session flag file text `on`/`off` | `CodeModeFlag{schema, session, mode, at}` |
| `project.syncRow{agent, name, origin, path, state, reason, runtime}` and states `current\|stale\|blocked\|preserved-extra` (`project/report.go:13-29`) | `SyncRow` with typed `origin SyncOrigin` (`agent`, `skill`, `instructions`, `extra`) and `state SyncState` (same four values); printed beside the codec's `Report` |
| `DefaultManifest()` budgets 3000/4000/2500/4 versus the file's 4000/4000/9000/6 (`manifest.go:165`) | one set of defaults (D17) |
| `core.VerdictRewrite` on the hook result | `hooktelemetry.Run.effects: [rewrite-input]` + `rule: <RuleID>` |
| `rtkMachineReadable`, `rtkValueSubcommands`, `rtkGoTestRawFlags`, `Names`, `toolShells`, `externalCLIComms`, `runtimeComms` | word sets in `words.json` |
| `tomlFilters` (62), `filterReserved` | `wrap` rules with `to: [rtk, <tool>]` generated from the same list; `filterReserved` → a `keep` rule `pnpm.nx` |
| `guards.json` (bare map) + `guardExclusive` (Go) | `WordFile{schema, sets, exclusive}` |
| `safety.GateRule{id, match{git, in_place}, decision: advise, reason, source}` | `Rule{action: advise}` in `git.yaml`, `sed.yaml`, `perl.yaml` |
| `rules/rtk.md` hand-kept command list | generated from `shim_tools` and the `wrap` rules' tools |
| `assets.Field`, `Section`, `Companion`, `Shape`, `Finding` | kept; `Shape` + `BlockLang`, `CountBlocks`; `Finding` + `line`, `level`, typed `rule` |
| `project.Source{dirName, frontmatter map, body}` for skills | `skilldoc.Doc` |
| skill frontmatter `metadata.paths` comma string | list form; the string form still decodes |
| `assets.SkillInput`, `RenderSkill`, `skill.tmpl` | kept for prose; a `--workflow` scaffold renders §5.1's skeleton |
| `evals.md` companion | kept; `scenarios.yaml` added beside it |
| EGM `test_scenarios.yaml` | `scenarios.yaml` (`ScenarioFile`) |
| EGM `is_worker`, `sub_tree_root` inputs and Step 1 branch | `performer` on the step |
| EGM "Step 4.2" | `StageRef` `bootstrap-contracts#document/scout` |
| `pipeline.Stage{id, skill XOR builtin, prompt, readOnly, overlay, routes XOR fanOut, onFail}` | `orch.Stage` as amended in §1.9, lowered from `StageDef` |
| `pipeline.RepairLoop{maxRounds, repair}` | `OnFail{then: repair, stage, max_rounds}` |
| `roles.json` rows | unchanged file; selected by the performer table of §1.4 |
| `lenses.json` rows | unchanged file; referenced as `rubric: lens:<id>` |
| `phases.json` (`id`, `name`, `agent`, `output`, `gate`) | `lifecycle.yaml` `Phase{key, title, workflow, consumes, produces, optional}` |
| "Phase" meaning plan grouping, wave, and workflow phase | `PhaseKey` only for the lifecycle; the orchestration catalog keeps `Order.phase` as a label |
| `handback.schema.json` (no `$id`) | same file with `$id`; per-step `*.out.schema.json` describe `Handback.output` |
| `instruction.Row{kind, need, file, globs, scope}` | `Row` + `id`, `tier`, `skill`, `verb`; `file` → `source` |
| `instruction.VerbRows` package variable | `verb` rows built from the capability set (`cli:` rows with a help page) |
| `Section.Tags` (string), no id | `tags []string`, `id`, `row`, `native`, `stage` |
| `QueryOptions` + `QueryPrompt/Path/Command/PathUsed/Brief` | `Select(Request) Result` |
| `Hit.Reason` strings `path`, `lexical`, `path+lexical` | `HitReason` + `pinned`, `trigger` |
| `briefHeaderValue`, `briefTaskText`, `Owned` (parse the brief back) | `Request.role`, `.text`, `.paths` passed as fields |
| `Block()` (`Instruction index:` list) and `GuidanceBlock()` (two appends) | one `Result` with `rows` and `block` |
| `Budgets{main_chars, brief_chars, path_chars, max_sections}` + 6 constants | `map[SelectFor]Budget` |
| `Manifest.Version` | `schema` 2; v1 read by `Migrate` |
| `logRecord{ts, event, session, key, rank, score, source}` | `Injection` v2 |
| `guidance/seen` lines `file#heading` | same lines, typed `SectionID` |
| `projectionTarget{ext, home, render, skills, docs}` | `vendorcfg.Codec` + `FileSpec` rows of §1.8 |
| `renderGeminiAgent`, `renderCopilotAgent`, `renderOpenCodeAgent`, `renderCodexAgent` | each vendor codec's `Encode` of `Config.agents` |
| `renderDocs`, `standardsSection`, `externalDrops`, `dropForExternal` | `Config.instructions` with `drops`, encoded as `text` |
| `syncSkillLinks`, `ensureLink`, `pruneSkillLinks` | `Delivery: link` files; prune = links in the vendor dir not in `Config.skills` |
| `geminiToolNames`, `copilotToolNames` | codec tables; an unmapped tool is a `Loss{kind: degraded}` instead of a silent drop |

## 7. Target package layout for this area (fresh tree)

| Package | Holds | Imports (beyond stdlib) | Ported from |
| --- | --- | --- | --- |
| `I/platform/shell` | lexer, segments, unwrap, git argv, `WordFile`, `WordSet` | `I/assets` (embedded files) | `I/platform/shell` (as is; `guards.go` → `words.go`) |
| `I/platform/shellwrap` | `Rule`, `RuleFile`, `Match`, `Inject`, `Filter`, `Call`, `Outcome`, `Decide`, `Decision`, load + overlay | `platform/shell`, `platform/orch` (ids), YAML | `rtkwrap/{rewrite_rules,veto,fastpath,log}.go` |
| `I/platform/shellwrap/rewrite` | the command rewriter (lexer for compound and multi-line lines, pinning) | `platform/shell` | `rtkwrap/{rewrite,rewrite_lex,form}.go` |
| `I/platform/shellwrap/shim` | the PATH shim main, process-table facts, `Ensure`, `Launch`, `BASH_ENV` | `shellwrap`, `platform/proc`, `platform/paths` | `rtkwrap/{rtkwrap,shim,session,argv_*,sys_*}.go` |
| `I/hooks/shellhook` | the `rtk-rewrite` module: builds `Call`, applies `Outcome` to `core.Result` | `shellwrap`, `hooks/core` | `I/hooks/safety/rtk.go` |
| `I/platform/skilldoc` | `Doc`, `Frontmatter`, `InputSpec`, `StageDef`, `OnFail`, `SchemaRef`, `When`, `Ref`, `ScenarioFile`, `Assertion`, `Lifecycle`, `Parse`, `Validate`, `Lower` | `platform/orch`, `platform/capability` (ids), `platform/textutil`, YAML | new; frontmatter reading from `project/discover.go`, `instruction/index.go:236-279` |
| `I/platform/skilldoc/shape` | `Shape`, `Field`, `Section`, `Finding`, the shape table | `skilldoc` | `I/assets/shape.go:19-370` |
| `I/platform/skilldoc/scaffold` | `RenderSkill`, templates | `I/assets` | `I/assets/shape.go:374-…`, `I/assets/skill/*.tmpl` |
| `I/platform/skilldoc/scenario` | scenario runner: fixture load, assertion evaluation, `ScenarioResult` | `skilldoc`, a JSON Schema validator (D8) | new |
| `I/instruction` | `Row`, `Section`, `Manifest`, `Budget`, `Request`, `Result`, `Hit`, `Injection`, `Select`, `Build` | `platform/skilldoc`, `platform/orch`, `platform/shell` (command triggers) | `I/agent/instruction/{index,manifest,query,query_terms,links}.go` |
| `I/instruction/store` | sqlite DDL, rebuild, stamp, FTS queries | `platform/sqlite`, `platform/schemas` | `I/agent/instruction/store.go`, the SQL in `query.go` |
| `I/instruction/bundle` | `Bundle(root) vendorcfg.Config` (agents, skills, instructions, commands) | `instruction`, `platform/vendorcfg`, `platform/skilldoc` | `project/{discover,docs,frontmatter}.go` |
| `I/platform/vendorcfg` (access catalog) | gains `InstructionDoc`, `CommandDef`, `SkillLink`, `Delivery link`, and each codec's agent, instruction and skill encoders | — | `project/{render,targets,skills,sync,prune}.go` |
| `I/hooks/guidance` | `guidance-recall`, `guidance-path`: build a `Request`, return `Result.block` | `instruction`, `hooks/core` | `I/hooks/docs/guidance.go` |
| `I/assets/shell/rules/*.yaml`, `I/assets/shell/words.json` | embedded data | — | Go literals; `guards.json`; `gate-rules.json` |

Import direction: `shell` ← `shellwrap` ← `shim`, `shellhook`; `orch` ← `skilldoc` ← `instruction` ← `bundle` →
`vendorcfg`. `skilldoc` does not import `instruction` or `vendorcfg`; the shim binary links only `shell`,
`shellwrap`, `rewrite`, `shim`. Today `I/agent/instruction` imports `I/routing/agentconfig/project`
(`index.go:69`); in the target the direction is reversed (`bundle` imports `instruction`).

## 8. Open decisions

- [ ] D1 — Who filters output.
  a) the harness carries the decision only (`Filter.engine: rtk | none`); rtk filters. b) add a `go` engine in the
  shim with the 8 line actions of §1.2 for commands rtk has no filter for. c) carry snip's full 20-action pipeline
  and drop the rtk binary.
  Today: zero filter code in the harness; 95 rule rows and 62 filter patterns are ports of rtk's tables; rtk also
  provides `bypass`, `recall` and its own tracking.
  Recommended: a — every filter action would be new code with no caller; the schema reserves `engine: go` and
  `pipeline` so b is an addition, not a redesign. b becomes worth it when a named command (for example a harness
  verb whose output models read) is measured as too long and rtk cannot be configured for it.
  Blocks: `Filter` beyond `engine`, `streams`, `on_error`.
  Answer: —
- [ ] D2 — Rule files: embedded only, or embedded plus overlay.
  a) embedded YAML plus a vault overlay entry that replaces a rule by id (the rule `providers` and `capability`
  use). b) embedded only. c) also read rtk's own `filters.toml` (today its presence makes the port undecided,
  `fastpath.go:46-58`).
  Recommended: a — one mechanism already known; c would make the port follow a second schema.
  Blocks: `shellwrap.Load` signature.
  Answer: —
- [ ] D3 — The builtin's name key in a stage block.
  a) `use: <handler>` (the orchestration catalog's key). b) a comment, as the close-out example wrote it. c) derive
  the handler from `<skill>.<key>`.
  Today: the example's nine builtin names are comments (`# assets.DetectVerifyCommand`), which the engine cannot
  read.
  Recommended: a — `use` already exists on `orch.Stage`; c hides which Go function runs.
  Blocks: the `builtin` row of §1.4.
  Answer: —
- [ ] D4 — Where harness keys sit in the frontmatter.
  a) top level (`inputs`, `route`, `writes`, `uses`, `schema`), as the owner's example. b) under
  `metadata.harness`.
  Today: 11 skills use only `name`, `description`, `metadata`, `allowed-tools`, `argument-hint`. Whether every
  vendor's skill loader ignores unknown top-level keys was not verified (Claude Code already tolerates its own
  extra keys in these files; the others read the same file through a link).
  Recommended: a, after one live check per vendor that a skill with a top-level `inputs` map still loads; b is
  the fallback for a vendor that rejects it.
  Blocks: the `Frontmatter` table.
  Answer: —
- [ ] D5 — The 150-line cap for workflows.
  a) count lines without fenced stage blocks. b) a second cap for workflows (for example 400). c) no cap for
  workflows.
  Today: `maxSkillLines = 150`; 10 of 11 skills are under it; the bootstrap example has about 95 block lines
  before any prose.
  Recommended: a — the cap protects prose length, which is what a model reads; a is not a new limit.
  Blocks: `Shape.CountBlocks`.
  Answer: —
- [ ] D6 — Stage key characters.
  a) `[a-z][a-z0-9-]*` everywhere (the orchestration catalog's `StageKey`); the example's `drift_ask` becomes
  `drift-ask`; `when` identifiers allow `-`. b) widen `StageKey` to allow `_`.
  Recommended: a — one regex; the `when` grammar has no minus, so `-` is unambiguous.
  Blocks: §1.5 `ident`.
  Answer: —
- [ ] D7 — `when`: own subset or CEL.
  a) the grammar of §1.5 in Go (comparisons joined by `&&`; about 120 lines). b) `github.com/google/cel-go`
  (zenflow's choice; a new direct dependency with a protobuf tree). c) comparisons only, no `&&`.
  Today: three expressions exist, each one comparison.
  Recommended: a — covers the example with one small addition and checks field names against `output` schemas at
  decode; b when an expression needs list functions.
  Blocks: `skilldoc.When`.
  Answer: —
- [ ] D8 — JSON Schema validation of step outputs.
  a) promote `github.com/google/jsonschema-go` (already in the module graph, `go.mod:31`) to a direct dependency.
  b) decode into generated Go structs only (today's hand-back path), which cannot validate an author-written
  schema. c) a hand-written validator for the keyword subset used (`type`, `required`, `properties`, `items`,
  `enum`, `minItems`, `pattern`).
  Recommended: a — author-written `*.schema.json` files need a real validator; no new module enters the graph.
  Blocks: `check: schema`, the `schema_valid` assertion.
  Answer: —
- [ ] D9 — `fixture` and `eval_type` in scenarios.
  a) `eval_type: replay | live | chat` with `fixture` for `replay` (this draft). b) EGM's file unchanged plus
  `step` and `input`; every scenario is a live model call.
  Today: no scenario file exists; EGM's `eval_type` values were not read.
  Recommended: a — `replay` scenarios assert on typed output with no model call, which is what makes
  `schema_valid`, `field` and `not_run` cheap to run after every edit.
  Blocks: `Scenario`.
  Answer: —
- [ ] D10 — Where a nested step's prose lives.
  a) `#### Step <parent>/<key>` headings whose block holds only `key`; the typed fields stay in the parent's
  `steps` list (this draft, close to the close-out example). b) every nested step is its own full `####` block and
  the parent lists only keys in `steps`. c) nested steps have no prose; the parent's prose covers them.
  Recommended: b if the owner prefers one rule ("one heading, one full block") over the example's layout: it removes
  the only place a stage is defined in two spots. a matches the pasted example exactly.
  Blocks: `stage-block` finding rule, the §5.1 template.
  Answer: —
- [ ] D11 — What a lifecycle phase with no workflow directory maps to.
  a) each phase names a skill directory; six new thin workflows are written (`task-review`, `codebase-intel`,
  `plan`, `refine-briefs`, `head-test`, `clean-push`). b) `Phase.workflow` may also name an agent (`agent:Plan`) or
  a verb (`verb:worktree.land`), so existing things are referenced as they are.
  Today: `phases.json` `agent` cells name agents, skills and verbs in prose.
  Recommended: b — it types what exists (a `CapabilityID`-style prefix) and writes no new skill for a phase that
  is one verb.
  Blocks: `Phase.workflow` type (`SkillName` versus a prefixed ref).
  Answer: —
- [ ] D12 — `performer` names a class or a persona.
  a) the three classes `root | worker | scout`, brief role derived by the table in §1.4. b) `performer` also
  accepts an `agents/<name>.md` stem, whose body is the system prompt (the close-out's EGM "personas" row).
  Recommended: a now; b adds a second meaning to one key. A persona fits better as a separate optional key when a
  workflow needs one.
  Blocks: `Performer` enum.
  Answer: —
- [ ] D13 — Do the new shape findings hold anything.
  a) reported by `claude-code doctor prompts` only, as today's findings are. b) a workflow whose block fails to
  decode also fails `make lint`.
  Today: whether `doctor prompts` findings fail `make audit` was not checked here. A workflow that cannot be decoded
  cannot run in either case; that is a decode error, not a gate.
  Recommended: a — b would be a new stop (R40) and is the owner's to add.
  Blocks: nothing.
  Answer: —
- [ ] D14 — Hook-surface decisions in `decisions.jsonl`.
  a) shim lines only in the file; hooks report the same `rule` and `verdict` through hook telemetry (this draft).
  b) every surface appends a `Decision` line (one more file append per Bash call in a Claude session).
  Recommended: a — no added write on the hook path (R22); `Decision` is still one type.
  Blocks: `Decision.surface` values that occur in the file.
  Answer: —
- [ ] D15 — Projecting commands to other vendors.
  a) add `Config.commands` and leave every non-Claude codec reporting `dropped` until each vendor's command format
  is verified. b) leave commands out of `Config`.
  Today: commands are not projected (`projectionTarget` has no field for them).
  Recommended: a — the type is cheap and the `Report` makes the gap visible per vendor.
  Blocks: `CommandDef`.
  Answer: —
- [ ] D16 — `max_parallel` default.
  a) no default; absent means the stage adds no cap (overlay `maxChildren` still applies). b) default 5.
  Today: the orchestration catalog declined zenflow's `maxConcurrency` as a new cap; "at most 5 workers" exists as
  prose in `skills/subagent-workflows/SKILL.md`.
  Recommended: a — an authored number moves an existing prose rule into data; a default would be a new threshold
  (R40).
  Blocks: nothing.
  Answer: —

- [ ] D17 — Built-in manifest defaults differ from the tracked manifest (found by the Argon draft, confirmed).
  a) make `DefaultManifest()` carry the tracked file's budgets (4000 / 4000 / 9000 / 6). b) leave the lower
  built-ins (3000 / 4000 / 2500 / 4).
  Today: with `rules/manifest.json` absent (a config dir with no rules, a fixture), the path budget is 2500 instead
  of 9000 and the section count 4 instead of 6 (`manifest.go:165` versus `rules/manifest.json`).
  Recommended: a — one set of numbers; it raises a fallback budget and restricts nothing.
  Blocks: the `Budget` defaults in `map[SelectFor]Budget`.
  Answer: —
- [ ] D18 — One rule catalog file or one file per tool.
  a) one YAML file per tool plus `any.yaml` (this draft; on the order of 100 small files, one per distinct tool
  among the 95 rule rows and 62 filter patterns; not counted exactly). b) one `filters.yaml` holding every rule (the Argon draft; about 1,200 lines).
  Recommended: a — a rule's id prefix names its file, a per-tool diff stays small, and an overlay replaces by id
  in either layout. b is simpler to embed and to read top to bottom.
  Blocks: `RuleFile.tool`, the asset layout.
  Answer: —

## Differences from the Argon draft

Job `20261204T083717.477-gemini` finished (`ran on gemini · databricks·dev · databricks-gemini-4-argon`, 12m52s) and
returned a full draft (865 lines). Its claims were checked against the tree at `6b3960350`.

**Folded in from it (confirmed in code).**

| Item | Evidence | Where it went |
| --- | --- | --- |
| State paths are under `state/harness/` (`paths.StateDir`) | `I/platform/paths/paths.go:194` | my first pass wrote `state/rtkwrap/…` and `state/instruction/…`; corrected in §0, §2 |
| Third decision verdict `stripped`; reasons `rtk-missing`, `rtk-declined`, `rtk-verb` | `shim.go:272-283,365,375` | §0.A, `WrapVerdict`, `ReasonCode`, §6 |
| Per-session code-mode flag file, unversioned text | `session.go:16-36` | `CodeModeFlag` (§1.2), carrier row |
| `syncRow` and its four states in the sync report | `project/report.go:13-29` | §6 (`SyncRow`, `SyncOrigin`, `SyncState`) |
| The injection log rotates at 8 MiB to `.1` | `query.go:609-610` | noted here; the `Injection` carrier keeps that rotation |
| `DefaultManifest()` budgets differ from the tracked manifest | `manifest.go:165` | D17 |
| A single catalog file as an alternative layout | — | D18 |

**Disagreements.**

| Topic | Argon draft | This catalog | Reasoning |
| --- | --- | --- | --- |
| Who filters output | recommends an in-process Go pipeline in the shim (`keep_lines`, `drop_lines`, `head`, `tail`, `dedup`, `replace`, `truncate_line`, `json_compact`, `summary_footer` with a recall store) beside `exec_prefix` | decision only; rtk filters (D1) | no filter code exists today, so ten actions and a recall store are new code with no caller; its stated benefit ("no duplicate tables in Go and Rust") does not follow, because the Go table predicts what the rtk binary will do and must exist for as long as rtk filters anything |
| Exceptions | `FilterRule.vetoes []VetoID`, a closed 13-value enum attached to each rule | exceptions are rules (`action: keep`) with `match`, `surfaces` and an optional `predicate` | 7 of the 13 are expressible as flags and subcommands, so they become data; a closed enum keeps all 13 in Go and a new exception still needs a code change |
| `OnErrorPolicy` | `passthrough`, `filter`, `raw_on_nonzero` | `passthrough`, `fail` | `filter` and `raw_on_nonzero` describe rtk-internal behaviour on a non-zero exit, which the harness neither sees nor controls |
| Decision record schema version | 1 | 2 | v1 is the existing unversioned line (fields `t`, `name`); a reader must tell them apart |
| `shape.go` inventory | `SkillSpec`, `SkillEval`, `ShapeRule` with 14 rules, `allowedSkillKeys`, `SkillMaxLines = 500`, `ValidatePromptText`, `evals/evals.json` | `Field`, `Section`, `Companion`, `Shape`, `Finding`; cap 150; companion `evals.md` | none of the draft's names exists in the tree (`git grep` for each returns 0 matches); the real file is `I/assets/shape.go:19-109` and the cap is `maxSkillLines = 150` (`:58`). Its decision "replace `evals/evals.json`" therefore has no subject; `evals.md` (trigger lists) and `scenarios.yaml` (typed cases) do different jobs and both stay |
| Counts | 96 rules, 54 filter patterns, 29 guard sections, 10 skills, 4 manifest triggers | 95, 62, 33, 11, 3 | counted: rows at `rewrite_rules.go:47-141`; back-quoted patterns at `:184-200`; top-level keys of `guards.json`; `skills/*/SKILL.md`; `triggers` in `rules/manifest.json` |
| Manifest types | `Sources []string`, `FileConfig`, `CommandTrigger{Pattern regex, Keys, Reason}`, `Migration.RewriteReferences`, `LinkHit` | `Sources []SourceSpec`, `Override`/`SectionOverride`, `Trigger{commands, sections}`, `Migration{from, to, note}`, `LinkEdge` | `manifest.go:28-149`, `links.go:14-18`; triggers match command words by prefix (`triggered`, `manifest.go:46-66`), not a regex |
| Ranking constants | `minLexicalScore = 10.0`, `maxSectionChars = 2200`, `hasStrongSignal`, bm25 weights 3,4,3,2,1 | `lexicalFloor = 0.5`; weights 3.0, 2.0, 2.5, 2.0, 1.0 | `query.go:217,224`; the other three names have no match in the package |
| Which hook handles commands | `guidance-recall` on PreToolUse Bash | `guidance-path` | `I/hooks/docs/guidance.go:38-46`; `guidance-recall` is UserPromptSubmit only (`hookspec.go:168`) |
| Stage key pattern | `^[a-z][a-z0-9_]*$` | `[a-z][a-z0-9-]*` (D6) | the orchestration catalog's `StageKey` is the hyphen form; two patterns for one type is the drift this work removes |
| `performer` default | `worker` for `agent`, optional | required on `agent` and `fan_out` | a silent default decides who may write; the close-out makes the performer explicit per step |
| `template_by` | a map value → template path | a field name; the file is `references/<key>.<value>.tmpl` | the owner's example writes `template_by: class` |
| `order` | `sequential`, `parallel`, `post_order` | `declared`, `post_order` | parallelism is `max_parallel`; three values would give two knobs for one thing |
| `recommended` on a gate | a string | an index | the owner's example writes `recommended: 0` and `drift_ask.answer == 0` |
| `on_fail.then` | `fail`, `placeholder`, `retry` | `fail`, `placeholder`, `repair`; `retry` is a count | the close-out writes `{retry: 1, then: placeholder}`: retry and the final outcome are separate keys |
| `check` | objects `{kind, target, command, fail_level}` | a list of names | the owner's example writes `check: [schema, cites]`; a per-check failure level is a new threshold nobody asked for |
| `when` | a string with `in [...]`, no grammar | the grammar of §1.5 | the request asks for the smallest subset that covers the example; `in` is not needed by it |
| `not_run` assertion | "the named stage was skipped by `when`" | the step's `Check.verdict` is `not_run` | the close-out: "a performer is recorded as not run, never as zero findings"; a `when`-skipped stage is `skipped`, a different `WorkStatus` |
| Scenario shape | `turns[].user_input` required on every scenario; `eval_type` `workflow_step`, `end_to_end`, `prompt_adherence`, `routing` | `input` + `assertions` at scenario level, `turns` only for `chat`; `replay`, `live`, `chat` | the close-out says `input` replaces free-text `user_input`; the draft's types restate `step` presence, while `replay` versus `live` says whether a model call is made |
| `PhaseKey` | closed enum `explore`, `plan`, `implement`, `verify`, `review`, `land` | authored keys | `phases.json` has ten rows; a closed six-value enum cannot hold them and a lifecycle file is meant to be edited |
| Lifecycle artifacts | free strings (`plan.md`, `lane_commit`) | `ArtifactKind` enum | `consumes`/`produces` are only checkable when both sides use one vocabulary |
| Projection | a new `ProjectionSpec{agent, agent_format, agents_dir, skills_dirs, instruction_doc}` | `vendorcfg.Codec` + `FileSpec` rows, two sections added to `Config` | the access catalog already lists these files per vendor (T57); a second spec type would describe the same paths twice |
| Seen set | a JSON document `SessionSeen{schema_version, session, keys, updated_at}` | stays one key per line | `SeenAddAll` appends under the file's own lock (`shared.go:129`); a JSON document needs read-modify-write on every hook call |
| Version key name | `schema_version` | `schema` | the sibling catalogs and the existing registered files use `schema` |
| Selection API | keeps `QueryOptions` and the five `Query*` functions | one `Request`/`Result` | the task asks for a typed selection request and result; the draft has neither a drop reason nor a pinned stage |
| Worked example | traces `skills/evaluate-code` (a prose skill) | traces `bootstrap-contracts` step `document/scout` | a prose skill has no step, hand-back schema or scenario to trace |

**Not covered by the Argon draft.** The amendments to `orch.Stage` (§1.9); `use` for builtins; nested-step lowering;
`Handback.output`; the performer → brief-role table; `SchemaRef` inline types; how `shape.go` changes and why prose
skills stay valid; the docs-gate check; `Config.commands`; budgets as `map[SelectFor]Budget`.

## Phases

Design only; phases follow approval stop 1. Gate for any later commit:

```bash
set -o pipefail
rtk go build ./internal/... && go vet ./internal/<changed pkg>/...
```

### Phase 0 — Capture the baseline (no commit)

Save, under `state/harness/schema-shellwrap-skills-index/`: `claude-code index search "<five fixed prompts>"`
output; `claude-code index --write --dry-run`; `claude-code agents sync --check`; `claude-code doctor prompts`; for
a fixed list of 40 command lines, the hook-surface and shim-surface outcome of today's `FastPath` and `Exception`
(the control set a ported `Decide` must reproduce line for line).

## Tasks

- [ ] 0.1 Capture baselines — leaf: none; Agent: main; Blocked by: —; owns: `state/harness/schema-shellwrap-skills-index/`

Further tasks are written after approval stop 1.

## Risks

| Risk | Catcher |
| --- | --- |
| A ported rule file decides differently from the Go table | Phase 0's 40-line control set, diffed per surface; a deliberately changed row must show up as a diff |
| A vendor's skill loader rejects new top-level frontmatter keys | D4's live check per vendor before any skill gains them |
| `Lower` and the orchestration catalog drift apart | §1.9 is the single list of amendments; the merged catalog adopts or rejects each row |
| Stage blocks push skills over the line cap | D5; `doctor prompts` on the §5.1 example before and after |
| The index stops matching sections whose ids changed | `SectionID` format is unchanged on purpose; the seen files and manifest triggers keep working |
| A placeholder is read as an empty result | scenario `not_run` plus the failing `field` control (§3.3 row 13) |

## 9. Missing details for the empty-directory rebuild (audit 2026-12-04)

- **Shim startup performance (`cmd/rtkwrap` → `bin/.rtkwrap`):** `bin/.rtkwrap` sits on `PATH` in front of `git`,
  `rg`, `ls`, `go`, etc. and executes on every shell command inside Pi and external CLI tool shells. Parsing ~100
  embedded YAML rule files with `go.yaml.in/yaml/v4` on every invocation adds unacceptable cold-start latency and
  binary size (R22). Solution: YAML rule files (`internal/assets/shell/rules/*.yaml`) remain the human-authored source
  of truth, and a `go generate` step compiles them into a static Go table (or compact JSON/binary blob) linked into
  `cmd/rtkwrap` so startup stays under 5 ms with zero YAML decoding on the hot path.
- **Empty-directory rewrite note:** the "Target package layout" table (§7) uses the old `I/platform/*` names and says
  "Ported from". Per [2026-12-04-rulings.md](2026-12-04-rulings.md) and
  [2026-12-04-directory-structure.md](2026-12-04-directory-structure.md), these packages are written fresh at
  `internal/platform/shell` (rank 0) and `internal/tool/{shellwrap,skilldoc,instruction}` (rank 6), with hooks in
  `internal/hooks/` (rank 10).
