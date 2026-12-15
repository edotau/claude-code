# Systems Practices: File System, Processes and Native Boundaries

The I/O and FFI rules of [systems-practices](../SKILL.md). Go forms: untrusted paths and atomic writes are in
[golang files.md](../../golang/references/files.md).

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
