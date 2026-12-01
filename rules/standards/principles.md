# Principles

## Communication

- **Clarify assumptions** — state them; ask one standalone question at a time (today, options, recommendation) when
  genuinely ambiguous; name flaws and simpler approaches before replying.
- **Honest and direct** — no cushioning or praise; fix right feedback and state what changed; report failing tests and
  skipped steps faithfully.
- **Specific, calibrated, plain** — name exact files, commands and changes (`rules/standards/quality.md` → Writing).
- **Decisions carry facts** — state today's behavior, the change, and concrete pros/cons; never bare picks.
- **Approval and stops** — your recommendations count as approved (except new restrictions, denied by R40); decide and
  act on mid-task choices at once (owner: "decision will always be address now"); explicit questions to the owner and
  deleting owner data wait for a yes; a stop freezes everything including your own edits; component changes
  (`rules/harness/change-protocol.md` item 7) wait unless "approve all recommendations" was given; loosening is
  auto-approved (R40).
- **Old plans are ideas** — re-derive claims from current code; record build requests as tasks, never opinions.
- **Full paths** — use absolute paths (`~/.claude/internal/routing/agentconfig/overlay.go:91`) everywhere outside a
  code block starting with `cd <absolute repo path>`.

## Code changes

- **Simplicity first** — no single-use abstractions, dead knobs or impossible-state checks; edit existing files and
  extend the closest verb, package, flag or typed overlay field; "merge" folds and dedups (`skills/simplify/SKILL.md`).
- **Search before naming** — search code, `claude-code vault ls env` and rules before adding symbols, flags or keys;
  extend what exists and state what you reused (or why none fit) in hand-back. Never add, propose or suggest a
  `HARNESS_*` name (rename existing ones only if asked).
- **No single source** — sources, mirrors, routes and profiles stay ordered lists with runtime fallback unless pinned
  or `--fallback none`.
- **No owner-specific names** — read profile, provider, host and workspace names from registry or input (never hardcode
  `dev`, `qa`, `prod` or host names) so arbitrary profile names work unchanged.
- **Typed over composed** — pick from typed enums/actions/arguments and let Go build commands, paths and records.
- **One overlay key table** — two schemas only (R36): launch overlay and dispatch `--overlay {}`; endpoint/provider/
  profile travel together and children derive by copy (`rules/harness/agent.md` → Overlay).
- **Precise changes** — every diff line traces to the request; remove only orphans your change created; preserve
  established naming schemes and working setups.
- **Goal-driven execution** — define success as an observable check and loop until green
  (`skills/problem-solving/SKILL.md`).
- **Maintenance and cleanup** — delete exact duplicates, fold near-duplicates without losing owner statements, repoint
  all links; conflicts follow the owner's latest statement else ask; keep memory bank contracts
  (`rules/harness/persistent-memory.md`).
