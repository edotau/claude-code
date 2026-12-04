# Remote compute on a Databricks cluster

Use a dedicated cluster's driver for a CPU workload when local load would distort the measurement. This is a remote
shell workflow, not a Spark job or a model-serving request. Keep the profile, cluster id and SSH alias as placeholders
in shared instructions. `<machine>` below is the SSH alias configured for that cluster.

## Warm the cluster

```bash
databricks clusters get <cluster-id> --profile <profile> -o json
databricks clusters start <cluster-id> --profile <profile> --no-wait
```

Read state, node type and autotermination settings before interpreting timing. Starting compute incurs cost;
`--no-wait` returns before readiness. Re-read state to distinguish startup from workload runtime.
Vendor authentication is separate from the harness vault; use [cli](cli.md) for the vendor login flow.

## Connect through the vendor SSH tunnel

```bash
databricks ssh setup --name <machine> --cluster <cluster-id> --profile <profile>
ssh -o BatchMode=yes <machine> 'python3 --version'
```

`ssh setup` targets dedicated/single-user clusters and writes local SSH configuration. It is not a request to add a
public key to the cluster configuration. Its default connection behavior starts stopped compute automatically.
The SSH server has a ten-minute idle shutdown delay and a maximum lifetime; check the installed CLI's help when
sizing a long run. `--keep-detached-processes` retains detached work until the server timeout rather than treating
an absent SSH client as proof that no workload remains.

Connection progress may appear before command output. Distinguish it from the workload's result when parsing logs.
Without SSH, the vendor command-execution API is another driver-shell mechanism: create a context, execute a command,
collect its result and destroy that context. It is not a harness dispatch feature.

## Ship a tree and its inputs

Prepare separate directories for the candidate and baseline under `/local_disk0/<workdir>`, then transfer committed
trees rather than repository history:

```bash
git archive <candidate-revision> | ssh <machine> 'tar -x -C /local_disk0/<workdir>/candidate'
git archive <baseline-revision> | ssh <machine> 'tar -x -C /local_disk0/<workdir>/baseline'
rsync -a -e ssh <input-directory>/ <machine>:/local_disk0/<workdir>/inputs/
```

An archive contains tracked files at that revision, not uncommitted changes or the targets of external symlinks.
Record the exact revisions and input set. Transfer the inputs the workload actually reads, accounting for excluded
or private data. A Unity Catalog volume is shared storage with different latency; use driver-local disk for timings
whose purpose is CPU comparison. Driver-local data is ephemeral and can disappear when compute terminates.

## Match the environment

```bash
ssh <machine> 'python3 -m venv /local_disk0/<workdir>/.venv'
```

Match Python and numerical-library versions to the baseline. Record processor availability, memory, load and local
free space alongside timings. If the driver cannot reach a package repository, prepare compatible wheels and ship
them with the inputs. If virtual-environment creation lacks packaging support, bootstrap that support separately.
Install both trees with the same dependency choices; otherwise the difference may be dependencies rather than code.

## Run, fetch and clean up

For a long workload, use a detached process with a dedicated log and record its process id. An open terminal is not
a durable job record. Detached work also needs to fit the SSH server lifetime and cluster autotermination behavior.
Run candidate and baseline on the same driver, interleave their measurements, and compare medians rather than one
local time against one remote time. Include warmup separately from measured work.

```bash
rsync -a -e ssh <machine>:/local_disk0/<workdir>/results/ <local-results-directory>/
```

Collect artifacts before compute ends, then remove the shipped data from that workload's directory. Account for the
cluster's configured autotermination in the task's lifecycle. Explicit termination uses the vendor operation below;
it terminates compute, rather than permanently deleting the cluster definition:

```bash
databricks clusters delete <cluster-id> --profile <profile>
```

## Hand off one complete remote task

Include the profile placeholder, cluster id supplied through the task context, SSH alias, candidate/baseline
revisions, input exclusions, runtime requirements and result directory. Use distinct directories for concurrent
workloads so their files and timings remain attributable. Report compute lifetime and result location with the data.
The current harness CLI has no runnable agent dispatch command; these are vendor CLI and SSH operations.
