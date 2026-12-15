---
name: systems-practices
description: >-
  Language-agnostic practices for build speed, binary size, memory footprint, hot-path performance, lock scope, file
  I/O and native boundaries. Use when designing, reviewing or tuning code for speed, memory or build time in any
  language; for Go-specific forms use the golang skill.
schema: 1
metadata:
  scope: global
  version: "1.0.0"
---

# Systems Practices

Rules for software that must stay fast to build, small in memory and quick on its hot paths. Every rule names the
cost it removes; apply it where a profile, a size report or a build timing shows that cost, not everywhere.
Language forms: Go is in `skills/golang/references/systems.md`.

## Measure first

- Pick the metric before the change: wall time, CPU time, allocations, retained heap, OS private memory, binary size,
  clean or incremental build time. Each points at a different fix.
- Measure the memory the OS charges, not a proxy: private or anonymous resident memory (Linux `RssAnon`, macOS
  `phys_footprint`, Windows private working set), not total RSS, which counts shared and file-backed pages.
- Change one thing, compare against a baseline on the same machine and workload, and record the delta and platform in
  the report. Never fake a win by forcing pages out of memory or throttling what the user is touching.
- Lock the sizes that matter: a compile-time or startup assertion on the size of a hot record type catches the field
  that silently doubles memory across a million instances. Loosen a lock only after measuring peak memory.

## Build speed and binary size

- **Keep a zero-compile loop.** Put frequently edited behaviour (UI, scripts, configuration, prompts) where it reloads
  from disk without a rebuild, and let a release binary load it from a directory with a watch flag. On many machines,
  build once and sync only the reloadable folder.
- **Keep a fast dev profile.** Default local builds skip optional heavy features, drop full debug info (keep line
  tables for `file:line` traces), and optimize only the dependencies and frame-hot modules that make the debug build
  unusable. Full optimization, link-time optimization and profile-guided builds belong to release.
- **Write a profile matrix.** One row per build profile: its settings, peak compiler RAM, clean build time and the
  scripts that use it, so nobody runs the release profile to check a typo.
- **Share caches across worktrees and machines.** Content-addressed compiler caches (local, LAN or object storage)
  let a fresh checkout reuse every dependency build. Configure them in user-level settings, never in the checked-in
  project config that pins platform flags.
- **Use a fast linker** when linking dominates the incremental loop, and prune stale build output on a schedule.
- **Keep module boundaries non-generic.** A generic entry point is compiled again in every consumer; an interface or
  concrete-data boundary compiles once in its own module and stays cached when the consumer changes. A dynamic call
  at a module boundary costs nanoseconds against millisecond frames; keep generics for small inner loops.
- **Split generic shells from bodies.** A public generic function longer than a few lines converts its arguments and
  calls a private non-generic function, so the body is compiled once.
- **Outline cold paths.** Error formatting, cache misses, table growth and diagnostics go in separate non-inlined
  functions so the hot caller stays small; force inlining only for measured tiny leaves.
- **Know what pins code into the binary.** Reflection over methods, global registries and optional features compiled
  in by default all grow the binary; gate optional features behind build flags.

## Memory layout and ownership

- **Keep hot records small.** Move rare, large fields behind one pointer to a cold struct; keep error values small so
  every result on the happy path stays cheap to return; box the rare heavy variant of a hot union.
- **Freeze immutable data.** Once built, drop growth slack (capacity words, doubling headroom) and store shared
  immutable buffers in one allocation behind one reference, not a reference to a growable container.
- **Intern repeated values.** Identifiers, paths, tool names and other repeated strings are stored once and shared.
- **Use small typed indices over pointers** for arena or table rows: 32-bit handles with a reserved "absent" value
  pack tighter than pointers or optional machine words and cost the garbage collector nothing to scan.
- **Reuse workhorse buffers** by truncating and refilling, and shrink with hysteresis: release a buffer only when its
  capacity far exceeds what recent use needed, so a one-off spike does not pin megabytes.
- **Move, do not copy, drained state.** Swap a pending collection out for an empty one in constant time instead of
  copying then clearing; compact in place instead of filtering into a new collection.
- **Pre-size known lengths**, use a ring or deque for FIFO queues (never shift from the front of an array), remove by
  swap only when order is unobservable, and copy in bulk rather than element by element.
- **Defer costly fallbacks.** A default that allocates, formats or scans is computed only when needed.
- **Tear down deep linked structures iteratively**, so destruction cannot overflow the stack.

## Bounded memory over time

- **Bound every cache and every growing collection** with an entry cap and a byte cap, evict on activity and at rest,
  and remove empty keys while draining.
- **Separate active, maintenance and rest budgets.** While active, keep what is visible plus a working set; in quiet
  maintenance, shed cold decoded data down to a small budget; at full rest, release everything that can be refetched.
  Pin what the user can act on instantly (visible items, pending uploads, offline-only data).
- **Release at rest, off the interactive thread.** Hand large retired structures to a background worker to free, and
  ask the allocator to return free pages only when the process is idle; never pause a frame to trim the heap.
- **Detach idle resources with cooldowns.** Background sessions, child processes and script VMs sleep after a
  threshold, at most a few per sweep, and wake on the event that needs them, not on hover or a poll.
- **Account for every heap field.** When a field is boxed or added, update the memory breakdown that reports it, and
  keep off-allocator memory (database caches, GPU surfaces) reported separately from the heap.

## Strings, formatting and serialization

- **Do not format to build keys.** Key maps by tuples or small structs, not by joined strings; append numbers into a
  reserved buffer rather than allocating an intermediate string.
- **Stream output through a formatter** instead of collecting pieces into a list and joining them.
- **Use ASCII fast paths with Unicode parity.** Compare protocol tokens, schemes and suffixes byte-wise and
  case-insensitively without lowering a copy; for human text, take the fast path only when the input is all ASCII and
  fall back to full Unicode case folding otherwise.
- **Scan once.** Collapse chained replace calls into one pass that returns the input unchanged when it contains no
  target byte; split once at a delimiter instead of splitting into a list; index by validated byte offsets, not by
  character position.
- **Serialize into a reused buffered writer**, flush explicitly and check the flush error. Decode wire data into
  minimal typed projections, keep pass-through fields as raw bytes, and never build a generic document tree only to
  convert it again.

## Hot paths and algorithms

- **Hoist checks out of loops.** Slice to the exact length once before the loop so per-iteration bounds checks
  disappear; hoist loop-invariant branches above the loop; process fixed-size chunks and handle the remainder once.
- **Drain events in bounded batches.** Take up to a fixed number of queued events per tick, coalesce adjacent deltas
  and superseded states, and commit one update per tick; an unbounded drain starves rendering, one-per-tick lags.
- **Never debounce what the user sees.** Coalesce only invisible background side effects of rapid input; the visible
  switch, scroll or drag happens on the same frame.
- **Gate per-frame work on narrow change stamps** (a version counter of the data the system reads), never on hashing
  large state each frame; stop timers and polls when nothing they watch can change.
- **Choose the map by key trust.** Fast non-cryptographic hashing or dense arrays indexed by handle for internal keys;
  a seeded hash for keys an outside party controls. Look a key up once, and front a hot lookup with a one-entry cache.
- **Sort with intent.** Unstable sorts only on total orders with a deterministic tie-breaker; top-K by partial
  selection or a bounded heap, not a full sort then truncate; order floats with a total comparison.
- **Prefer tables to branch ladders.** A 256-entry lookup table classifies bytes; constant tables live in read-only
  data, not rebuilt per call; process-launch settings are read once and cached.
- **Write `x * x`**, not a general power call, and use fused multiply-add only where the hardware has it.

## Concurrency and locks

- **Hold a lock for the copy, not the work.** Take or copy the value under the lock, release it, then run callbacks,
  I/O or large frees. A lock held across a callback deadlocks when the callback re-enters.
- **Swap retired data out under the lock and drop it after release.**
- **Use atomics for single-word state** instead of a reader-writer lock, and wait on condition variables in a loop
  that re-checks the predicate.
- **Never spin unbounded in user space** waiting for another thread; use an OS-backed mutex or bound the spin before
  parking.
- **Reserve first, commit second.** Split multi-structure updates into fallible reservations and an infallible commit
  so a failure leaves no partial state; reset reentrancy flags and in-flight markers on every exit path.

## File system and processes

- **Act, then handle the error.** Open with create-exclusive or read the file directly instead of checking existence
  first (time-of-check to time-of-use).
- **Buffer multi-write files** and check the final flush and close errors; send framed headers with vectored writes.
- **Reuse one line buffer** when reading lines; pass caller-owned scratch buffers instead of allocating per call; use
  positional reads for concurrent access to one file.
- **Use directory-entry types** from the listing instead of a stat per entry.
- **Refuse symlinks and special files at untrusted boundaries.** No-follow flags guard only the final path component;
  confine traversal under a root handle or walk component by component when ancestors are untrusted.
- **Connect unread child streams to the null device**, so a child never blocks on a full pipe.
- **Respect revision-hashed inputs.** Files that feed a pinned sidecar or embedded artifact change only together with
  the revision bump and its input manifest.

## Native and unsafe boundaries

- **Confine unsafe code** to the packages that integrate with the OS or C, forbid it elsewhere, and state the
  invariant that makes each unsafe operation valid on its declaration.
- **Wrap raw descriptors and handles in an owning type immediately,** before any call that can fail or panic.
- **Pass whole buffers across FFI** (pointer plus length from the full buffer), use byte-sized flags for C booleans,
  read unaligned wire data with explicit unaligned loads, and never round-trip pointers through integers.
- **Batch foreign calls;** each crossing has a fixed cost that dominates small operations.

## Review checklist

- Which metric does the change move, and where is the before/after number?
- Does a hot record type grow? Is its size locked?
- Does every new cache or collection have an entry and byte bound, and a rest-time release?
- Is any lock held across a callback, I/O or a large free?
- Does any new generic or reflective code enter a widely imported module?
- Is any visible interaction delayed or throttled?
