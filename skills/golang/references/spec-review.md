# Go Design and Spec Review

Source: [spf13/go-skills go-spec-reviewer](https://github.com/spf13/go-skills/blob/main/go-spec-reviewer/SKILL.md).
Use on a Go design doc, plan or RFC before implementation. Harness plan format and vetting:
[evaluate-code](../../evaluate-code/SKILL.md); project layout rules win over the generic checks here.

## Before reviewing

- Map the package structure and the patterns the spec should reuse: HTTP clients, error types, config structs,
  interfaces, how commands are built and registered. A new command appears in the spec's file list with its
  registration point.
- Read the `go` directive in `go.mod`. Name the introducing version for every version-gated feature the review
  recommends, and require the spec to justify raising the directive, since it binds every dependent
  ([style.md](style.md#version-gating)).

## Go checks

| Concern | Look for |
| --- | --- |
| Simplicity | Layers or abstractions with one implementation |
| Dependencies | Each third-party module justified against the stdlib alternative |
| Platform and toolchain | A dependency, service or hand-written mechanism doing what the compiler, runtime, toolchain or database already does ([style.md](style.md#write-less)) |
| Interfaces | Owned by the consumer, 1–3 methods, used where polymorphism is needed |
| Errors | Returned and wrapped with `%w`, not swallowed; sentinels named where callers must branch |
| Context | Threaded through I/O and long-running calls; timeouts stated |
| Concurrency | Each goroutine has an owner and a stated shutdown path; fan-out over unbounded input is bounded |
| Packages | One domain responsibility each; a new package justified against extending an existing one |
| Naming | No stutter (`pkg.PkgThing`), no `Get` prefix |
| Testing | The spec says how: fakes at I/O boundaries, table cases for core logic, commands run in memory |
| Scope | Features come from stated requirements, not anticipated ones |
| Modern forms | A workaround where the language now has a direct form at the module's floor |

## CLI checks

- Command functions return errors to the caller; nothing exits or prints from inside logic.
- Output goes to an injected writer so tests can capture it.
- Positional-argument counts are validated before the command body runs.
- A command taking an input path and an output path guards against both resolving to the same file.
- Business logic receives typed config, never the flag or config library.

## Completeness checks

Apply a row only where the spec touches that surface. Silence on a surface the spec does not touch is correct.

| Category | Look for |
| --- | --- |
| Completeness | TODO, TBD, placeholders, missing error paths |
| Consistency | Contradictions; one type under two names |
| Clarity | A requirement two implementors would build differently |
| Scope | One implementation plan, not several independent subsystems |
| Data flow | What enters and leaves each function or step |
| Compatibility | Migration or deprecation for changed behavior, flags, config keys or APIs |
| Security | User-supplied values sanitized before shell commands, file paths ([files.md](files.md)) or external calls |
| Observability | For a daemon, service or scheduled job: what an operator watches to tell working from stuck |
| Schema and data migration | Forward step, default or backfill, and whether old and new versions read each other's writes |
| Rollout and rollback | A way back: disabling flag, reversible migration, old code reading new data |
| Failure modes | Per dependency and I/O path: retry or fail fast, timeout value, partial state left, what the caller gets |
| Performance targets | A number wherever a scale is claimed, and a design that meets it (bounded concurrency, pagination, streaming) |
| Test plan | It exercises the paths the spec calls hard; a plan that passes with the feature removed is an issue |

## Calibration

Flag only what would cause a wrong or incomplete implementation: a missing error path, a name conflict that will not
compile, an abstraction that enables nothing. Wording and "could be more detailed" are not issues. An unclear
requirement in a sound spec is a question for the author, not a blocker. Approve unless a gap would lead to a flawed
implementation.

## Report

Status is one of Approved, Approved with Questions, Issues Found.

- **Issues** block implementation: section, the specific issue, why it matters for implementation.
- **Questions** do not block: section, the ambiguity, the readings an implementor could take.
- **Recommendations** are advisory.
