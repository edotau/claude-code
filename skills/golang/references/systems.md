# Go Systems Practices: Builds, Binary Size, Memory, Hot Paths

Go forms of the language-agnostic rules in [systems-practices](../../systems-practices/SKILL.md). Goroutine lifetime,
channels, profiling, `sync.Pool`, slice and map aliasing and runtime tuning are in [performance.md](performance.md);
untrusted paths and atomic writes are in [files.md](files.md). Measure before changing anything below.

## Build loop

| Need | Command |
| --- | --- |
| Type-check without linking | `go build ./...` or `go vet ./<pkg>`: several packages compile and the output is discarded |
| Link only what you run | `go build -o bin/x ./cmd/x` |
| Step through locals in a debugger | `go build -gcflags=all='-N -l'` |
| Release binary | `go build -trimpath -ldflags='-s -w'`, with a `default.pgo` beside `main` (`-pgo=auto` is the default) |
| Where build time goes | `go build -x` (commands), `go list -deps ./cmd/x \| wc -l` (fan-in) |
| Init cost at startup | `GODEBUG=inittrace=1 ./bin/x` prints each package's `init` time and allocations |

- The build cache (`go env GOCACHE`) is content-addressed and per user, so every worktree on a machine shares it.
  `GOCACHEPROG` points the go command at an external cache program to share it across machines or CI.
- Run `-race` in tests, not in the edit loop; it slows compile and execution severalfold.
- Optional heavy features go behind build tags (`//go:build !nopreview`, `go build -tags nopreview`) so the dev
  build skips them; keep the tagged-out file pair compiling in CI.
- A generic function is compiled in each package that instantiates it (one body per GC shape) and the linker drops
  duplicates. A long generic body in a widely imported package is recompiled by every consumer: keep the exported
  generic function a short shell that converts and calls a non-generic body.

```go
func Send[T ~string](w io.Writer, name T, body []byte) error {
	return send(w, string(name), body)
}

func send(w io.Writer, name string, body []byte) error {
	if len(body) > maxFrame {
		return oversized(name, len(body))
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

//go:noinline
func oversized(name string, n int) error {
	return fmt.Errorf("oversized %s: %d bytes", name, n)
}
```

- An interface parameter at a package boundary (`io.Writer`, a small `Host` interface) compiles the body once in its
  own package; the dynamic call costs nanoseconds. Keep type parameters for small inner loops where the measured gain
  is real.

## Binary size and startup

- `go version -m bin/x` lists the modules linked in; `go tool nm -size -sort size bin/x | head -40` lists the largest
  symbols. Dependencies usually dominate.
- `reflect.Value.Method` or `MethodByName` with a non-constant argument makes the linker keep every exported method
  of every reachable type; `text/template` and `html/template` do this. Keep them out of size-capped binaries.
- `//go:embed` data counts toward size; compress large assets or load them from disk in dev builds.
- Package-level `var` initializers and `init` functions run on every start, including `-h`. Build lookup maps
  lazily (`sync.OnceValue`) or replace them with a `switch` or a sorted slice plus `slices.BinarySearch`.

## Inlining and cold paths

- The inliner has a fixed cost budget (80 nodes; PGO raises it for hot call sites). A `fmt.Errorf` or a slow
  branch inside a small function can push it over; move the rare branch into a `//go:noinline` helper (above).
- Check with `go build -gcflags=-m ./<pkg> 2>&1 | grep -E 'can inline|inlining call'`; do not add `//go:noinline`
  to a function you have not shown is a cold path.

## Memory layout

- **Lock hot sizes at compile time.** A constant expression that underflows fails the build, so this asserts
  `unsafe.Sizeof(Row{}) <= 48`. Put 64-bit locks in a file with `//go:build amd64 || arm64`.

```go
const _ uintptr = 48 - unsafe.Sizeof(Row{})
```

- **Cold fields behind one pointer.** Rare, large fields move to `*rowCold`; a nil pointer costs one word.
- **Pointer-free records.** The GC does not scan spans of types without pointers. Use `uint32` handles into a slice
  (1-based, with 0 meaning absent) instead of `*Node` or `(int, bool)` pairs when there are many records.
- **Errors.** Storing a large struct value in an `error` interface allocates; return `*MyError` or a sentinel.
- **Interning.** `unique.Make(s)` returns a `unique.Handle[string]` shared by every equal value and compared by
  pointer; use it for repeated identifiers, paths and tool names.
- **Detach small parts of big buffers.** `strings.Clone` or `bytes.Clone` a field cut from a large response before
  storing it, or the whole response stays live.
- **Freeze grown slices.** After building, copy to exact length (`make` plus `copy`) when the slack is large and the
  slice lives long; `slices.Clip` hides capacity but keeps the allocation.
- **Struct field order** matters only for many instances; `fieldalignment` (`golang.org/x/tools`) reports padding.

## Buffers and collections

- **Reuse.** `buf = buf[:0]`, `bytes.Buffer.Reset` and `clear(m)` keep storage; `strings.Builder.Reset` discards it.
  Release with hysteresis: replace the buffer only when `cap` is far above recent use.

```go
func (s *session) resetScratch() {
	if cap(s.scratch) > 64<<10 && s.lastUse < 8<<10 {
		s.scratch = make([]byte, 0, 16<<10)
		return
	}
	s.scratch = s.scratch[:0]
}
```

- **Steal drained state.** `pending := s.pending; s.pending = nil` under the lock, then process outside it, instead
  of copying and clearing.
- **Compact in place.** `slices.DeleteFunc(items, expired)` filters without allocating and clears the vacated tail.
- **Pre-size.** `make([]T, 0, n)` and `make(map[K]V, n)` when `n` is known.
- **FIFO queues.** `q = q[1:]` keeps the head's backing array and its pointers live until the next growth; use a ring
  buffer for long-lived queues.
- **Eager arguments.** `cmp.Or(a, expensive())` calls `expensive` every time; branch instead when the fallback
  allocates or scans.
- **Bounded caches.** Every map used as a cache gets an entry cap and a byte cap; `delete` never shrinks a map, so
  rebuild it after a large eviction ([performance.md](performance.md#slices-and-maps)).

## Strings, formatting, JSON

- **Keys.** Use a struct key (`map[sessionKey]V` with `type sessionKey struct{ server, session string }`), not
  `fmt.Sprintf("%s:%s", ...)`.
- **Append, do not format.** `strconv.AppendInt`, `fmt.Appendf` and `strings.Builder.Grow` write into one buffer;
  implement `String()` or `fmt.Formatter` on a small adapter type rather than building a slice to `strings.Join`.
- **Cut, do not split.** `strings.Cut`, `CutPrefix` and `CutSuffix` avoid the slice `strings.Split` allocates;
  `strings.Fields` allocates too.
- **One pass.** Pre-scan with `strings.IndexByte` or `ContainsAny` and return the input when there is nothing to do;
  otherwise rewrite once with a `strings.Builder` or one `strings.NewReplacer` instead of chained `ReplaceAll`.
- **Case.** `strings.EqualFold` compares without allocating, but it folds Unicode: `"K"` (Kelvin sign) equals
  `"k"`. For protocol tokens use an ASCII-only comparison; for human text keep `EqualFold` or `golang.org/x/text`.

```go
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
```

- **JSON.** Encode with `json.NewEncoder(bw)` into a `bufio.Writer` and check `bw.Flush()`. Decode into the smallest
  typed struct, keep pass-through fields as `json.RawMessage` (`jsontext.Value` in v2), and never decode into
  `map[string]any` to convert again. The module's Go floor builds `encoding/json/v2` and `encoding/json/jsontext`
  without an experiment flag; they stream tokens without the reflection-heavy v1 paths.

## Hot loops

- **Bounds checks.** Reslice once before the loop (`b := buf[:n*4]`) or add `_ = s[len-1]` so the compiler proves
  the indexes; list the remaining checks with `go build -gcflags=-d=ssa/check_bce/debug=1 ./<pkg>`.
- **Byte tables.** A `[256]bool` indexed by a `byte` has no bounds check; build it in a package-level array literal or
  a `func() [256]bool` called once.
- **Maps.** Go maps are seeded per map, so no separate hash choice is needed for untrusted keys. For internal integer
  IDs a slice indexed by handle beats a map. Read once: `v, ok := m[k]`, and store pointers when values are updated
  in place.
- **Sorting.** `slices.SortFunc` is unstable: add an ID tie-breaker, `cmp.Or(cmp.Compare(a.Score, b.Score),
  cmp.Compare(a.ID, b.ID))`, or use `SortStableFunc`. `cmp.Compare` orders NaN first, so it is a total order on floats.
  Top-K uses a size-K `container/heap`, not a full sort. Map iteration order is random: sort keys before output.
- **Math.** `math.Pow(x, 2)` is a general call; write `x * x`. `math.FMA` is an intrinsic on `arm64` and on `amd64`
  with FMA.
- **Batch drains.** Take what is queued, up to a cap, then commit once:

```go
func drain(ch <-chan Event, batch []Event, limit int) []Event {
	for len(batch) < limit {
		select {
		case ev := <-ch:
			batch = append(batch, ev)
		default:
			return batch
		}
	}
	return batch
}
```

## Locks

- `defer mu.Unlock()` holds the lock until the function returns, through any callback it calls. Copy or take under
  the lock in a small helper, then call out:

```go
func (s *Server) takeDone() func(Outcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cb := s.onDone
	s.onDone = nil
	return cb
}
```

- Swap a large map out under the lock and `clear` or drop it after unlocking; `clear` on a big map is linear.
- Single-word flags and published snapshots use `atomic.Bool`, `atomic.Int64` or `atomic.Pointer[T]`, not
  `sync.RWMutex`. `sync.Cond.Wait` sits in `for !ready() { c.Wait() }`.
- No busy loops on `runtime.Gosched()` waiting for another goroutine; block on a channel, mutex or `Cond`.

## Files and processes

- `os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)` instead of `os.Stat` then create.
- `bufio.Writer` for many small writes; check `Flush` and `Close`. `net.Buffers{hdr, body}.WriteTo(conn)` uses
  `writev` where the connection supports it.
- `bufio.Scanner` stops at 64 KiB tokens unless `Scanner.Buffer` raises the limit; `bufio.Reader.ReadSlice` reads
  lines without allocating when the caller copies what it keeps.
- `io.CopyBuffer` with one reused buffer; `(*os.File).ReadAt` is safe for concurrent readers.
- `os.ReadDir` and `filepath.WalkDir` take the type from the directory entry; `filepath.Walk` calls `Lstat` per
  entry. Check `d.Type()&fs.ModeSymlink` where links must not be followed.
- Confine untrusted paths with `os.Root` / `os.OpenInRoot`, which reject escapes through `..` and symlinks in any
  component ([files.md](files.md)).
- `exec.Cmd` connects a nil `Stdout` or `Stderr` to the null device, so an unread stream cannot block the child.

## Memory over time

- Read `runtime/metrics` (`/gc/heap/live:bytes`, `/memory/classes/heap/objects:bytes`,
  `/memory/classes/heap/released:bytes`, `/memory/classes/total:bytes`) for the breakdown and the OS private
  footprint for the total; `runtime.MemStats` stops the world.
- The scavenger returns free pages in the background. Call `debug.FreeOSMemory` only at full idle, off any
  latency-sensitive path. `GOMEMLIMIT` guidance: [performance.md](performance.md#runtime-tuning).
- Stop idle tickers (`t.Stop`) and background goroutines; gate polls on a version counter rather than hashing state.

## Unsafe and cgo

- `uintptr` from a pointer must convert back in the same expression; `go vet` (`unsafeptr`) flags the rest. Use
  `unsafe.Slice`, `unsafe.String` and `unsafe.StringData` rather than hand-built headers, and keep `unsafe` in the
  `platform` packages that need it. The invariant goes on the function's one-line doc comment.
- Wrap a raw descriptor with `os.NewFile` before any call that can return early; use `runtime.AddCleanup`, not
  `SetFinalizer`, for last-resort release.
- Go memory passed to C must not hold Go pointers unless pinned with `runtime.Pinner`; keep `GODEBUG=cgocheck=1`
  (default) on. Each cgo call has a fixed overhead: batch work per call.

## In this repository

- `make compile` builds the working tree; `make bench` and `claude-code agents review run --benchmark`
  (`docs/reference/benchmark.md`) compare allocations and throughput against a baseline.
- Binary caps: `cmd/hookd` stays at or under 27 MiB and `cmd/rtkwrap` starts in under 5 ms; check size with
  `go tool nm -size` and startup with `GODEBUG=inittrace=1` when adding a dependency or package-level state to them.
- The `platform` and `core` layers use the standard library only, which also keeps their size and init cost down.
