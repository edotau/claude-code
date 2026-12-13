# Databricks AI Runtime (`databricks air`) serverless GPU workflows

Use Databricks AI Runtime (`databricks air`) for remote serverless GPU fine-tuning, distributed training, batch
evaluation, and checkpointed model runs on `dev`, `qa`, or `prod`. For CPU-only microbenchmarks on a dedicated cluster
driver over SSH, use [remote-compute](remote-compute.md) instead.

## Stage datasets and checkpoints in Unity Catalog Volumes

Serverless GPU containers have ephemeral local storage and do not persist `/local_disk0` across runs. Stage all
training inputs, tokenizers, base weights, periodic checkpoints, and adapter outputs in Unity Catalog Volumes
(`/Volumes/<catalog>/<schema>/<volume>/<run-prefix>/`):

```bash
databricks volumes list <catalog> <schema> -p dev
databricks volumes create <catalog> <schema> <volume> MANAGED -p dev
databricks fs mkdirs dbfs:/Volumes/<catalog>/<schema>/<volume>/<experiment-slug>/inputs -p dev
databricks fs cp <local-dataset.jsonl> \
  dbfs:/Volumes/<catalog>/<schema>/<volume>/<experiment-slug>/inputs/train.jsonl -p dev
databricks fs ls dbfs:/Volumes/<catalog>/<schema>/<volume>/<experiment-slug>/inputs -p dev
```

Verify Unity Catalog privileges for the execution principal (`m2m` service principal or `oauth` user) before submitting
GPU compute:

- `USE CATALOG` on `<catalog>` and `USE SCHEMA` on `<catalog>.<schema>`
- `READ VOLUME` and `WRITE VOLUME` on `<catalog>.<schema>.<volume>`
- `CREATE MODEL` / `APPLY TAG` on `<catalog>.<schema>` when registering tuned weights to Unity Catalog

## Submit and monitor serverless GPU runs (`bin/databricks -p dev air`)

`bin/databricks -p <profile>` injects in-memory vault credentials (`DATABRICKS_HOST` + `DATABRICKS_TOKEN`, `m2m` ->
`oauth`), scrubs conflicting Unified Auth environment variables, and sets `DATABRICKS_CLI_DISABLE_TELEMETRY=1`
([cli](cli.md)). Because `databricks air` subcommands and accelerator selectors evolve across CLI v0.240+ / v1.27+
builds, inspect the installed help first:

```bash
databricks air -h
```

Follow a submit-record-poll workflow rather than tying run survival to an interactive terminal:

1. **Validate packaging & entrypoint:** verify imports, UC Volume paths, and checkpoint resume logic on a tiny step cap
   (`max_steps=2`) before launching multi-hour GPU epochs.
2. **Submit via `databricks air` or a DAB serverless GPU job:**

   ```bash
   databricks -p dev air <subcommand> -h
   databricks bundle validate -t dev -p dev
   databricks bundle deploy -t dev -p dev
   databricks bundle run <gpu-training-resource> -t dev -p dev
   ```

   If the installed CLI build exposes experimental or versioned `air` verbs under a subgroup (or if a flag differs),
   check `databricks -h` and fetch `https://docs.databricks.com/llms.txt` for the current AI Runtime CLI/REST schema.
3. **Record identifiers and monitor headlessly:** capture the returned run id / job id immediately and poll state or
   task outputs without holding an open stream:

   ```bash
   databricks jobs get-run <run-id> -p dev -o json
   databricks jobs get-run-output <task-run-id> -p dev -o json
   ```

4. **Cancel failed or diverged runs promptly:** serverless GPU compute bills until termination; cancel runaway runs
   explicitly (`databricks jobs cancel-run <run-id> -p dev` or the matching `databricks air` cancel verb) and verify
   terminal state (`TERMINATED` / `CANCELED`).

## `claude-code databricks air` wrapper

`claude-code databricks air` runs the vendor `databricks air` with in-memory vault credentials (`-p dev|qa|prod`) and
takes no local `training.json` hold, since the GPUs are remote:

```bash
claude-code databricks air --submit --file workload.yaml -p dev [--auth m2m|oauth|pat] [--idempotency-key K] \
  [--retries N] [--watch] [--skip-dry-run] [--override k=v]... [--format text|json]
claude-code databricks air --status [<run-id>] -p dev [--auth m2m|oauth|pat] [--all] [--format text|json]
claude-code databricks air --logs <run-id> -p dev [--auth m2m|oauth|pat] [--tail N] [--retry N] [--node N] [--follow]
claude-code databricks air --cancel <run-id> -p dev [--auth m2m|oauth|pat]
claude-code databricks air --pull /Volumes/<catalog>/<schema>/<volume>/<run-slug>/adapter ./adapter -p dev \
  [--auth m2m|oauth|pat]
```

- `submit` preflights with `databricks air run --file <f> --dry-run -o json` (skip with `--skip-dry-run`), then
  submits with `-o json`, or streams with `--watch`.
- **`max_retries: 0` while iterating:** AIR defaults `max_retries` to 3, and each retry provisions GPUs and reruns the
  whole command, so a typo fails four times. `submit` adds `--override max_retries=<--retries>` (default 0) unless an
  `--override max_retries=...` is passed; raise `--retries` only for stable runs that resume from a checkpoint.
- **Idempotency:** an omitted `--idempotency-key` becomes `cc-<file slug>-<YYYYMMDD>-<6hex>` (hashing the YAML bytes,
  `--override` entries, and `--retries`), so an identical same-day rerun returns the existing run while editing the YAML
  or changing `--override` automatically generates a fresh key.
- **`-o json` envelope:** success is `{"v": 1, "data": {...}}`; failure is
  `{"v": 1, "error": {"code", "kind", "message", "retryable"}}`, printed as one line with a non-zero exit. CLIs older
  than 1.28 print config validation errors as plain stderr text instead, so check the exit code too.

| `kind` | Meaning | Action |
| --- | --- | --- |
| `PERMANENT` | Not authenticated, permission denied, feature disabled | Fix auth or grants: `claude-code databricks check -p dev` |
| `NOT_FOUND` | Bad run id or resource | Check the input |
| `CONFLICT` | Idempotency key collision | Pass a new `--idempotency-key` |
| `TRANSIENT` | Retryable | Retry the same command |

- `logs` without `--follow` stops after 20 s on an active run (the vendor CLI otherwise follows until the run ends);
  a finished run prints its logs and exits.
- `pull` maps `/Volumes/...` to `dbfs:/Volumes/...` and runs `databricks fs cp -r <src> <dest>`, so LoRA adapters and
  checkpoints written to a UC Volume land on the workstation.

## Workload code: hyperparameters and `UCDataset`

- `parameters:` in the YAML is written to a file whose path is `$HYPERPARAMETERS_PATH`. Convert every numeric value
  explicitly (`lr = float(hp["learning_rate"])`, `steps = int(hp["max_steps"])`): YAML reads `2e-5` and `1e6` as
  strings, and `int("1e+06")` fails, so write integers as plain digits. Sweep with
  `--override parameters.learning_rate=0.0005` and a fresh idempotency key.
- `UCDataset` (Beta) reads Unity Catalog Delta tables into PyTorch. Launch with `torchrun` even on one GPU
  (`torchrun --nproc_per_node=$LOCAL_WORLD_SIZE train.py`): AIR sets `WORLD_SIZE` but not `RANK`, and `UCDataset`
  raises when only one of them is set. The workload has no `spark` global, so `spark.table()` fails.

## MLflow experiment, trace, and Unity Catalog model logging

Configure training scripts running on Databricks AI Runtime to log metrics, evaluation traces, and registered weights
directly to the workspace MLflow tracking server and Unity Catalog model registry:

```python
import mlflow

mlflow.set_tracking_uri("databricks")
mlflow.set_registry_uri("databricks-uc")
mlflow.set_experiment("/Shared/<team-or-project>/<experiment-name>")

with mlflow.start_run(run_name="<run-slug>"):
    mlflow.log_params({"base_model": "<model-id>", "lr": 2e-5, "lora_r": 16})
    # Write periodic checkpoints to /Volumes/<catalog>/<schema>/<volume>/<run-slug>/ckpt-*
    mlflow.log_metrics({"train_loss": 0.412, "val_loss": 0.438}, step=100)
```

- Use `/Volumes/<catalog>/<schema>/<volume>/...` for large intermediate checkpoints so pre-empted or resumed GPU tasks
  recover from the latest step without re-downloading full MLflow artifacts.
- Register validated adapters or merged checkpoints under three-part UC names (`<catalog>.<schema>.<model_name>`).
- Never log raw credentials, environment dumps, or unredacted sensitive rows into MLflow parameters, tags, or traces.

## Separate local MPS/GPU training holds from remote serverless GPU runs

The harness router includes a local GPU reservation gate (`pick.Input.Training` / `proc.ActiveTrainingHold`, controlled
via `claude-code gateway training --status|--acquire|--release`). When active, that gate skips local `magnitude` routes
so workstation Apple Silicon MPS / local GPU memory remains dedicated to a local training process.

- **Remote `databricks air` runs:** execute entirely on Databricks serverless GPU workers and consume zero workstation
  unified memory. **Do not** run `claude-code gateway training --acquire` for remote `databricks air` jobs; keep local
  `magnitude` and `jev` (`127.0.0.1:11401`) routes active while remote GPU jobs run.
- **Local workstation fine-tuning:** acquire `claude-code gateway training --acquire --pid <local-pid> --label <slug>`
  only when a local MPS/CUDA training process runs on the workstation itself, and release it when the local PID exits.
