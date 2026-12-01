---
when: writing, formatting, or structuring Python code
paths:
  - "**/*.py"
  - "**/*.pyi"
---
# Python Coding Style and Patterns

Extends [quality.md](../../standards/quality.md).

- Use ruff (`ruff check --fix`, `ruff format`, 120 columns); annotate every function signature.
  Prefer `@dataclass(frozen=True)` or `typing.NamedTuple`.
- Delete commented-out code; keep gotcha constraints, drop their history. Logger and exception strings are code,
  not comments to trim.
- Docstrings: one-line description, then `Args:` and `Return:`, nothing else. This shape is exempt from the cap;
  keep every argument entry. Never add `Raises:`.

## Naming — No Leading Underscore

Never prefix functions, constants, module-level names or variables with `_`; control exports with `__all__`.
Ask before using a leading underscore to resolve a public API name collision.

## Optional Deps and TYPE_CHECKING Names

- Names imported under `if TYPE_CHECKING:` are annotation-only; quote runtime `cast()` types: `cast("V1Secret", ...)`.
- An absent-SDK stub variable's `module.Attr` is not a type expression; import the type.
- Restrict type-name replacements to annotations, then search `Name(` constructor calls before testing.

## Never Mutate `os.environ` to Steer a Library

Pop-and-restore changes process-global state visible to sibling threads and xdist workers.

- Read the library's precedence; prefer explicit constructor host, credentials or auth type over ambient env.
- Otherwise pass a scrubbed copy to the child: `env = {k: v for k, v in os.environ.items() if k not in NAMES}`.
  In shell use `env -u VAR cmd`, never bare `unset` in a sourced file.
- Search each candidate first; list only variables the project sets.
