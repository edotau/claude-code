# Workflows as skill directories with typed stages

Date: 2026-12-04. Source: the owner's close-out of the orchestration design (EGM `egm-bootstrap` shape combined with the
typed stage). Read with [2026-12-04-schema-orchestration.md](2026-12-04-schema-orchestration.md).

**Direction.** "We want essentially this shape as a hybrid with the schema we have for each stage": the EGM
`egm-bootstrap` skill (a Markdown workflow of numbered steps with inputs, constraints, performers and a JSON return
schema, plus `test_scenarios.yaml`) combined with our typed stage. "You have all the routing configs from our setup,
the parts where it might be less structured become structured, all of this becomes pi (or perhaps opencode) RPC; you
then have all your templated output and input structured."

**What EGM's files contain (read 2026-12-04; SKILL.md tail after Step 5.3 and the design doc after §2.2.1 unread).**

- `SKILL.md`: frontmatter `name`, `license`, `disable-model-invocation`, `description`, `metadata`; sections
  `## Inputs` (`path`, `is_worker`, `sub_tree_root`, `target_filename`), `## Execution Constraints (CRITICAL)`,
  `## Workflow` with `### Step 0` … `### Step 5`. Each step names its performer (root orchestrator,
  sub-orchestrator, read-only scout), thresholds (direct at ≤ 5 directories, swarm above, 3–5 partition roots, at
  most 5 workers, ~1,500-line scout chunks, approval question above 15), and what is returned.
- `references/worker-return.schema.json`: `{subtree_index: [{path, summary, interface[], invariants[],
  side_effects[]}]}`; scout return `{interface[], invariants[], side_effects[]}` with `[file:symbol]` citations.
- `test_scenarios.yaml`: `skill`, `description`, `scenarios[]` of `{scenario_id, description, eval_type, system_prompt
  {skill_file, rules[]}, turns[] {user_input, assertions[] {type: required_pattern | forbidden_pattern, pattern,
  message}}}`. Assertions are regexes over the reply text only.

**What the harness already has from EGM.** Core directives in `skills/subagent-workflows/SKILL.md` (same class
thresholds and worker flow), `claude-code plan partition` (strategy selection in Go), `assets.DetectVerifyCommand`
(EGM Step 0), `SubtreeContract` and `subtree_index` in the hand-back JSON Schema, `RenderContract` /
`ClassifyContract`, brief roles `sub-orchestrator` and `researcher`. It exists once, for one workflow, split between
prose and Go. The hybrid makes that shape the format of every workflow.

**The hybrid: a workflow is a skill directory.**

| File | Format | Holds | Why this format |
| --- | --- | --- | --- |
| `skills/<name>/SKILL.md` | Markdown + YAML frontmatter | Inputs, constraints, and one `### Step <key>: <title>` section per stage: prose for the model, plus one fenced `yaml` block that is the typed stage | People and models read and edit it; the prose is the prompt, the block is the contract |
| `skills/<name>/references/<step>.in.schema.json`, `<step>.out.schema.json` | JSON Schema | The typed input and output of a step | Generated from Go structs where a struct exists (as `handback.schema.json` is today); validates the RPC payloads |
| `skills/<name>/references/<step>.tmpl` | text template | The rendered input a performer receives | Templated input, embedded like today's brief templates |
| `skills/<name>/scenarios.yaml` | YAML | Structured inputs and assertions per step | Hand-written cases; YAML keeps regexes and multi-line prompts readable |

**Typed stage block (the YAML under each step heading).**

| Key | Type | Values / meaning |
| --- | --- | --- |
| `key` | `StageKey` | authored name, stable across edits (`discover`, `scope`, `strategy`, `scout`, `write`, `compile`) |
| `kind` | enum | `builtin` (Go does it, no model call), `agent` (one performer), `fan_out` (one performer per item), `gate` (a question that holds named steps) |
| `performer` | enum | `root`, `worker`, `scout` (maps to brief roles orchestrator / sub-orchestrator / researcher) |
| `read_only` | bool | scouts and reviewers |
| `route` | flat keys | `agent`, `provider`, `profile`, `model`, `effort`, `runner` — folded into the stage `Overlay`; omitted keys come from the workflow default, never from the surroundings |
| `uses` | `[]CapabilityID` | tools the performer may use |
| `input` / `output` | schema ref | `references/<step>.in.schema.json`, `.out.schema.json` |
| `template` | path | input template |
| `needs` | `[]StageKey` | DAG edges (`blocked_by`) |
| `when` | expression over earlier outputs | e.g. `strategy.mode == "swarm"` |
| `over` / `max_parallel` | for `fan_out` | the list to fan over (`strategy.partitions`), cap (5) |
| `on_fail` | `RepairLoop` or placeholder | retry once then record `not_run`; or a repair stage |
| `check` | list | `schema` (output validates), `cites` (every item has `[file:symbol]`), `command` (verify command), `contract` (links resolve) |

**Execution.** A `builtin` step runs in Go (discovery, scoping, strategy: today's `plan partition`). Every other step
is one RPC session on the stage's resolved route: the performer receives the rendered input and must answer through
the typed hand-back tool, whose arguments are validated against `output`. Pi already runs one-shot leaves over RPC
and its guard registers typed `gate` and `handback` tools, so `runner: pi` is the default; `runner: serve` (opencode)
needs a typed hand-back tool through its plugin, which is unverified. Deterministic choices (thresholds, partition
roots, worker cap) move from prose into `builtin` steps; the model keeps only judgment.

**`scenarios.yaml` (EGM's file, extended).** Keeps `skill`, `scenarios[]`, `scenario_id`, `description`,
`eval_type`. Adds per scenario: `step` (which `StageKey` it exercises; absent = whole workflow), `input` (values
matching the step's input schema, in place of free-text `user_input`), and assertion types beyond EGM's two:
`required_pattern`, `forbidden_pattern` (reply text, as EGM), `schema_valid` (output validates), `field` (`path`,
`equals` | `matches` | `min_items`), `not_run` (a performer is recorded as not run, never as zero findings). Typed
output is what makes the last three possible. These are evaluation fixtures run on demand, not Go test functions.

**Index.** A step is addressed `RunID / OrderKey / StageKey / round.StepKey`; for a fan-out the step key is the item
(`…/scout/1.internal-agent-ask`). EGM's "Step 4.2" numbering becomes authored keys, so inserting a step renumbers
nothing.

**Maps onto the orchestration catalog.** Skill directory → order template; `### Step` → `Stage`; `kind: fan_out`
item → `Step`; one RPC session → `Dispatch` (attempt); `output` → `Handback` payload; `kind: gate` → `Gate`;
`needs` → `Edge{blocked_by}`; `check` → `Check{pass, fail, not_run}`.

**Differences from EGM, on purpose.** Thresholds and partitioning are computed in Go, not followed from prose. Each
step names its route and capabilities. Outputs are validated on receipt. Scenarios assert on typed output. EGM's own
files disagree with each other (approval above 15 directories in the skill, above 5 in the design doc; 1,500-line
chunks versus a 50,000-byte cap), which is the drift a single typed block per step removes.

**Step 5 tail (owner pasted it, 2026-12-04) and what it adds to the stage block.**

| EGM Step 5 item | Typed stage | Schema consequence |
| --- | --- | --- |
| 5.1 Collect worker payloads; on timeout insert a "Documentation failed" placeholder and continue | `key: compile`, `kind: builtin`, `needs: [write]` | `on_fail` gains `then: placeholder` with a fixed text; a failed item is recorded `not_run`, never dropped |
| 5.2 Intermediate directories bottom-up; 5.3 Root contract | `kind: agent`, `performer: root`, `template:` per directory class | template choice is data (`component`, `intermediate`, `root`), computed by `ClassifyContract` |
| 5.4 Final correctness verification: re-read every written file; citations are `[file:symbol]` or `None`; valid Markdown and test targets; every relative link exists | `key: verify`, `kind: builtin`, `check: [cites, shape, links, test-target]` | these are today's `waves.VerifyContracts` rules (`citation-missing`, `symbol-missing`, `link-broken`, `shape`, `test-target`), so `check` values reuse that enum |
| 5.5 Optional drift review: single-select question with a recommended option; if yes, run another skill over the modified files | `key: drift`, `kind: gate`, then a step with `include: <skill>` | a gate block carries `question`, `options[]`, `recommended`, `multi: false`; a new step key `include` runs another workflow as a sub-order (noodle and zenflow have the same notion) |
| 5.6 Terminate | end of order | order status `completed` when every step is `passed`, `skipped` or `not_run` with a placeholder |

Gate block keys: `question` (string), `options` ([]string), `recommended` (index), `multi` (bool, default false),
`holds` ([]StageKey it blocks). An unanswered gate leaves only the steps it names waiting.

**Worked example: `egm-bootstrap` in the hybrid form (full SKILL.md supplied by the owner, 2026-12-04).** Prose
stays under each step heading; only the typed blocks are shown.

```yaml
# frontmatter
name: bootstrap-contracts
description: Write or correct one contract file per code directory. Use when a subtree has no package contracts.
inputs:
  path:            {type: path, required: true}
  target_filename: {type: string, default: README.md}
route: {provider: databricks, runner: pi}          # workflow default; a step overrides single keys
writes: ["**/${target_filename}"]                  # the only paths any step may own
```

```yaml
- key: discover        # EGM Step 0
  kind: builtin        # assets.DetectVerifyCommand
  output: {verify_command: string}

- key: scope           # EGM Step 2.1, 2.3, 2.4
  kind: builtin        # BFS, ignore rules, prune to code directories
  output: {dirs: "[]DirNode", count: int, max_depth: int}

- key: approve         # EGM Step 2.2 and constraint 6
  kind: gate
  when: scope.count > 15
  question: "More than 15 directories: up to 5 workers and one scout per ~1,500 lines. Proceed?"
  options: ["Yes, proceed", "No, stop"]
  holds: [strategy]

- key: strategy        # EGM Step 3
  kind: builtin        # plans.Strategy: direct at <= 5 dirs, else 3-5 partition roots
  needs: [scope]
  output: {mode: "direct | swarm", partitions: "[]Partition"}

- key: document        # EGM Step 4, one worker per partition
  kind: fan_out
  performer: worker
  over: strategy.partitions
  max_parallel: 5
  needs: [strategy, discover]
  steps:               # inside each worker, per directory, deepest first
    - key: chunk       # EGM "Scout Reading & Chunking" read order and ~1,500-line cuts
      kind: builtin    # pack.CodeChunk
    - key: scout       # EGM goldfish-explorer
      kind: fan_out
      performer: scout
      read_only: true
      over: chunk.chunks
      max_parallel: 5
      route: {agent: claude, model: sonnet}
      uses: [cli:rg]
      output: references/scout.out.schema.json      # {interface[], invariants[], side_effects[]}
      check: [schema, cites]
      on_fail: {retry: 1, then: placeholder, text: "(Details pending/documentation failed)"}
    - key: write       # EGM Correction Policy, Parent Propagation, Template & Link Policy
      kind: agent
      order: post_order                      # children before parents
      input_from: {scout: scout.merged, children: write.interface, existing: file(target_filename)}
      template_by: class                     # component | intermediate, from ClassifyContract
      owns: ["${dir}/${target_filename}"]
      check: [shape, links, test-target]
  output: references/worker-return.schema.json      # {subtree_index[]}
  on_fail: {then: placeholder, text: "(Documentation failed / Subagent execution timeout)"}

- key: compile         # EGM Step 5.1-5.3
  kind: agent
  performer: root
  needs: [document]
  template_by: class   # intermediate | root
  owns: ["${path}/**/${target_filename}"]

- key: verify          # EGM Step 5.4
  kind: builtin        # waves.VerifyContracts
  needs: [compile]
  check: [cites, shape, links, test-target]

- key: drift_ask       # EGM Step 5.5
  kind: gate
  question: "Run the drift report on the modified contracts?"
  options: ["Yes, run it", "No, skip"]
  recommended: 0
  holds: [drift]

- key: drift
  include: drift-report            # another workflow, run as a sub-order
  when: drift_ask.answer == 0
  needs: [verify]
```

**What the full text added to the schema.**

- **No worker branch.** EGM's Step 1 (`is_worker` jumps to Step 4) and its internal inputs `is_worker` and
  `sub_tree_root` disappear: `performer` on the step says who runs it.
- **Nested steps.** A `fan_out` step may hold `steps`, so a worker's own scouts are typed too. This is the one
  nesting the harness already allows (a worker may dispatch read-only scouts; scouts stay terminal).
- **Data edges.** `input_from` names which earlier outputs feed a step (scout results, child interfaces, the
  existing file). EGM states these as "Parent Propagation" and "Correction Policy" prose.
- **Traversal order.** `order: post_order` on a per-directory step; the engine computes it from `scope.dirs`.
- **Placeholders on failure.** `on_fail.then: placeholder` with fixed text, recorded as `not_run`.
- **Constraints become fields.** "No code generation" is `writes` in the frontmatter plus `owns` per step; "no VCS"
  is the absence of commit authority on every step; "temporary file isolation" is the per-dispatch scratch directory
  the engine already provides; "capped at 5" is `max_parallel`.
- **Sub-workflow.** `include` runs another skill as a sub-order.

**From EGM's architecture document (owner pasted it, 2026-12-04): the level above one workflow.**

| EGM layer or rule | Ours today | In the hybrid |
| --- | --- | --- |
| Skills layer `skills/<name>/SKILL.md` (brainstorm, draft, review, review-loop, resolve, drift-report, bootstrap) | `skills/`, plus the ten pipeline phases in `internal/assets/agent/phases.json` | each lifecycle phase is a workflow directory; a lifecycle is an ordered list of workflows |
| Personas layer `agents/` (stateless reviewer prompts, synthesizer, orchestrator) | `agents/*.md`, `internal/assets/brief/roles.json`, `lenses.json` | a step's `performer` names a persona; the persona file is the system prompt |
| Document standards (versioned rubrics reviewers load) | `lenses.json`, `rules/quality.md` severity table | a step's `rubric:` reference, versioned, loaded by reviewers only |
| Living documentation `docs/designs/` | `plans/`, `memory/reports/` | the artifacts workflows read and write |
| Elephant (deep context) versus Goldfish (fresh context, only supplied material) | main session versus leaves; briefs must stand alone | step key `context: session \| fresh`, and `material: []ArtifactRef` listing exactly what a fresh performer receives |
| Artifact-first: long output goes to a file, chat gets a link | reports under `memory/reports/`, hand-back is short | every step output is an `Artifact{path, kind, schema}`; the hand-back carries references, not bodies |
| Phase write boundaries (phases 1–4 write only design and review files; code edits belong to phase 5), stated as an instruction | `Owned:` on briefs, `Mode:` text | `writes` in the workflow frontmatter and `owns` per step, checked by the existing ownership check on return |
| Lifecycle: brainstorm → draft → review → resolve → implement, with drift checks | Review, Codebase intel, Research, Plan, Refine, Dispatch, Lane gate, Land, Head test, Clean + push | `lifecycle.yaml`: ordered workflows, each naming the artifact kinds it consumes and produces |
| Rejected an MCP server for skills (extra processes, auth boundary, credentials outside the host's permission model) | skills are Markdown; MCP is used for tools only | unchanged: workflows stay Markdown plus typed blocks; MCP remains one capability kind |

Two keys this adds to the stage block: `context` (`session`, `fresh`) with `material`, and `rubric`. One new
document: `lifecycle.yaml` with `phases[] {key, workflow, consumes[], produces[]}`, which replaces `phases.json`
and gives "Phase" one meaning (today it has three).

**R40 note (settled, owner 2026-12-04).** EGM's approval gate above 15 directories is omitted — owner ruled not to add
any of the proposed R40 gates. The `gate` stage kind remains in the schema only for explicit plan/workflow decisions.

**Open.** Whether opencode's plugin can register a typed hand-back tool. Whether `when` is a tiny expression subset
written in Go or a library (zenflow uses CEL). Where a workflow's default route lives (frontmatter `route:` is the
proposal).

**Missing details added (audit 2026-12-04):**

- **RPC hand-back adapter across runners:** every stage with an `output` schema receives it via the runner's native
  structured channel: `runner: pi` registers a typed `handback` tool whose parameter schema is `output`; `runner:
  serve` registers the same tool through its session plugin (falling back to trailing JSON extraction until verified);
  `runner: cli` and `runner: http` inline the JSON Schema into the rendered prompt and extract the final JSON object.
  On schema validation failure, the engine issues at most one repair turn with the validation errors before recording
  `Check{name: "schema", verdict: fail}` (distinct from `not_run`, which is reserved for runner failure/timeout).
- **`when` evaluation on skipped dependencies and template path safety:** if a `when` expression references an output
  field of a stage whose `WorkStatus` is `skipped` or `not_run`, the expression evaluates `false` (never a runtime
  error), so downstream conditional stages skip cleanly. Template substitutions (`${target_filename}`, `${dir}`) in
  `owns` and `writes` are cleaned with `filepath.Clean` and rejected at decode if they escape the repository root or
  fall outside frontmatter `writes`.
- **Per-stage budget annotations:** a stage block may carry `limits:` (`[]meter.Limit`, `action: report` by default;
  see [2026-12-04-schema-usage-budgets.md](2026-12-04-schema-usage-budgets.md) §5.2) and `context`/`material`/`rubric`
  from the EGM architecture table above.

