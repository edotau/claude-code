# Shared script workers

`run_script`, script tasks in `run_goroutines`, `ctx_execute`, and each `ctx_batch` command share an
active-job ceiling. Built-in read, grep, glob, slice and select tasks also acquire one slot while
running. The ceiling is `min(16, max(4, runtime.NumCPU()))` for all processes using the same local
state directory. Idle terminals and session claims consume no slots.

Each slot is a file under `<state>/codemode/workers/`. On macOS, Linux, FreeBSD, NetBSD,
OpenBSD and DragonFly, a nonblocking exclusive file lock owns the slot. Closing the descriptor or
exiting the owner process releases it. Slot files remain in place; removing a locked file
would allow a replacement inode to grant duplicate capacity. Acquisition polls every 10 ms and
honors cancellation. Other operating systems use a process-local bounded semaphore.

A script passes its admission generation in `CLAUDE_CODE_WORKER_SCOPE` to child processes. A nested
harness command shares that admission only while the matching generation's slot remains locked in
the same state directory. This avoids a saturated group of scripts deadlocking when all invoke
nested harness commands. Released or reassigned generations are ignored. The marker is coordination
metadata, not a credential. The ceiling counts independently admitted jobs; subprocesses within one
job share its slot and can run concurrently, just as a script can launch its own parallel children.
The Python, JavaScript and CLI bridge clients forward the scope in authenticated RPC requests. The
server keeps it in the request context, validates it on acquisition, and never changes its process environment.

Admission happens after hub path leases and process path locks. A task waiting for a path holds no
machine slot. A mapped task acquires slots for its individual items, and its parent holds none.
Mapped and ordinary leaves also share request-level concurrency and pool ceilings. Explicit
`concurrency`, `max_concurrency` and positive `pool_limits` retain their meaning as request ceilings;
the shared machine ceiling still applies. External MCP calls and model prompts keep their existing
resource-pool limits without taking a machine slot around potentially nested tool work.

The budget covers cooperating code-mode/context execution, not every process on the computer.
Separate state directories define separate budgets. Polling is not a FIFO fairness guarantee.
An intentionally detached descendant can escape the existing process-group cleanup; slot-owner
reclamation is not a general orphan-process supervisor. Cancellation retains `proc.Run`'s process
group termination and forced-kill fallback. A canceled context batch now returns its cancellation
error rather than a successful empty result.

## Code-mode process locks

Code-mode write coordination uses separate sidecar files under `<state>/codemode/locks/`.
Within one Hub, FIFO path leases coordinate reads and writes. Across processes, individual path
writes take a shared repository lock and an exclusive path lock; repository-wide writes take the
exclusive repository lock. Named mutexes take exclusive locks shared by callers of the same state
directory. This preserves the existing scope: read-only path leases belong to the Hub, and worker
admission remains a separate mechanism.

`fsx.LockFile` uses nonblocking `flock` on the supported Unix systems and `LockFileEx` on Windows.
Windows locks byte zero of the sidecar, including an empty file; lock files contain no protected
application data. Shared holders coexist, exclusive holders conflict, and every wait polls at 10 ms
with context cancellation. Closing the handle or exiting the owner releases the lock. A failed
multi-lock acquisition closes all handles acquired so far. Repeated release is safe. Disjoint nested
acquisitions can proceed; reacquiring the same exclusive lock waits until cancellation or release.
Unsupported platforms return an error instead of granting an unlocked lease. Windows worker slots
still use the separately documented process-local semaphore.

## Python execution decision

Python continues to use a fresh interpreter for every request. Project pins and explicit interpreter
environment selections are resolved on every execution. No Python source, request environment or
credentials are retained in a persistent Python process. The previous partial
`CLAUDE_CODE_WARM_PYTHON` experiment is not enabled by this implementation.

The interrupted fork server was evaluated on macOS 27.3 arm64, Apple M5 Max, Python 3.13.18. Its
SHA-256 was `01847a60b6c59d3b2412737accaad29f458d9b00792cb9f5358053de288188b1`.
Thirty alternating `print(2+2)` samples measured 11.32 ms median fresh and 5.27 ms median forked,
including the probe's output collection. This is a microbenchmark of a rejected implementation,
not a production speedup or a general workload claim.

Fresh-process parity failed on normal Python behavior:

| Probe | Fresh | Forked |
| --- | --- | --- |
| `isolated`, `no_site`, `ignore_environment` flags | `0 0 0` | `1 1 1` |
| `socket`, `array` already in `sys.modules` | `False False` | `True True` |
| `PYTHONHASHSEED=0`, hash of `worker-probe` | `6159708988067101714` | Parent's random seed |
| `PYTHONWARNINGS=error`, `warnings.warn('probe')` | Exit 1 | Exit 0 |

Working directory, argument vector, explicitly passed environment values, and child-only mutations
passed the small probe. These passes do not resolve the startup failures. The partial collector also
used unbounded `io.ReadAll`; cancellation and large-output behavior were not accepted as verified.
A persistent fork-then-exec broker was not shipped because it retains interpreter startup and adds a
second execution path. Existing `codemode.call_batch` can amortize startup for an explicitly batched
script without sharing interpreter state across requests.

## Verification

```sh
go build ./...
go vet ./...
claude-code graph check --tests
go test -race ./internal/platform/fsx ./internal/platform/proc ./internal/dispatch/codemode ./internal/tools/ctxstore
GOOS=windows GOARCH=amd64 go build ./...
GOOS=windows GOARCH=arm64 go build ./...
GOOS=linux GOARCH=amd64 go build ./...
go test ./internal/platform/proc -run '^$' -bench BenchmarkWorkerAcquireRelease -benchmem -count=3
go build -o /tmp/claude-code-worker-check ./cmd/claude-code
python3 internal/platform/proc/testdata/admissionprobe.py /tmp/claude-code-worker-check
```

The live CLI probe launched eight code-mode, eight context-exec and eight context-batch processes
against one state directory. It observed a peak of 16 simultaneous scripts, 24 starts, 24 completions
and zero remaining scripts. Process tests also saturated the ceiling across two owners with two
idle helpers present, canceled a waiter, killed owners, and reacquired all slots. Script cancellation
terminated a shell and its child. Map tests observed the requested peaks of 1, 2 and 3 and released
all permits after live cancellation. Path-wait tests acquired every worker slot while a task waited
on its process lock. A live `agents codemode --goroutines` map ran four scripts at peak 1 with
`concurrency: 2` and `pool_limits: {proc: 1}`.

Before adding inherited admission, uncontended acquire/release measured 14.7–15.4 microseconds,
1,048 bytes and 12 allocations per operation across three runs. With generation recording, three runs measured
24.3–27.8 microseconds, 1,659–1,660 bytes and 23 allocations per operation. Linux and Windows results are compile
checks, not execution or cross-process fairness measurements of worker admission.

The portable file-lock regressions passed on macOS arm64 with the race detector and on Linux amd64
through the configured WSL host. They exercise cross-process shared/exclusive contention, disjoint
paths, repository-wide and named locks, cancellation rollback, nested acquisition, normal release,
and owner termination. Full Windows amd64 and arm64 builds and code-mode test binaries compile.
The rebuilt macOS CLI serialized two writing `agents codemode --exec` requests sharing one working
directory: both exited 0. Marking those same requests read-only let them overlap; an exclusive
file-create sentinel detected the collision and returned exit 17 as the negative control.
Native Windows x64 execution was attempted through the existing WSL interop connection on Windows
`10.0.26100.10191`. `cmd.exe` rejected the test binary with
`This program is blocked by group policy. For more information, contact your system administrator.`
Windows runtime verification remains blocked by that host policy; no machine settings were changed.

On a Windows host permitted to execute the test binaries, run these shell-independent regressions:

```powershell
go test ./internal/platform/fsx -run '^TestLockFile' -count=1
go test ./internal/dispatch/codemode -run '^Test(FileLocks|ProcessLocks|ProcessLockOrder|PathWaiters)' -count=1
```

Alternatively cross-compile `go test -c` for each package with `GOOS=windows` and the target
`GOARCH`, then run each resulting `.exe` with the equivalent `-test.run` expression and
`-test.timeout=90s`. Compilation alone does not verify the Windows locking behavior.

Consumer checks passed all 20 VS Code agent-view tests and parsed dashboard JSON. The isolated
worktree lacked generated `claude-code` type definitions; `tsc -p mods` passed in the main checkout.
Plugin validation exited successfully with existing manifest and catalog warnings. No consumer schema changed.

To repeat the rejected fork experiment against the preserved candidate file:

```sh
python3 internal/platform/proc/testdata/forkprobe.py /path/to/candidate/fork.py --rounds 30
```
