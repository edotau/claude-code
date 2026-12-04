---
name: magnitude
description: >-
  Operate Magnitude local inference through its headless CLI: check the service, read hardware, pick a model that fits
  the hardware, watch the download and load progress, and route the loaded model through claude-code gateway (the
  magnitude provider row, a vault providers overlay and the routing catalog). Use when asked about Magnitude setup,
  local models, model downloads or loading, or running an agent on a local model.
schema: 1
route:
  pool: auto
  tier: fast
  runner: cli
uses:
  - cli:gateway
  - cli:vault
metadata:
  scope: global
  paths:
    - "internal/assets/providers/defaults.json"
    - "internal/assets/routing/defaults.json"
    - "internal/provider/registry/**"
    - "skills/magnitude/**"
  version: "2.0.0"
---

# Magnitude

Magnitude profiles this machine, ranks the local models that fit it, downloads and loads them, and serves them on
port 10100. It exposes an OpenAI-compatible API at `http://127.0.0.1:10100/inference/v1` and an Anthropic-compatible
API at `/inference/anthropic`. Drive it with the headless `magnitude` CLI; do not build your own onboarding.

## When to use

- Checking or starting the Magnitude service, or choosing, downloading, loading or stopping a local model.
- Pointing a harness agent at a local model through `claude-code gateway`.
- **Not for:** hosted provider sign-in or credentials (`claude-code vault`, `rules/credentials-proxy.md`).

## Workflow

### 1. Check the service

Run `magnitude status`. It reports the runtime, the owner (Desktop or CLI), the address and the active model, and it
never starts anything. Model, hardware and connection commands need a running service, so they fail until one runs:

- Guided first-time setup: `magnitude app open` (a desktop window, or a browser tab when only the CLI is installed).
- Over SSH or on a server: `magnitude serve` runs in the foreground until stopped. Ask the user before backgrounding
  it (`magnitude docs headless`). While the desktop app is open it does the serving, and `serve` waits.
- In Docker the image already runs `serve`. Use the port the container publishes on its host; the container's own
  `127.0.0.1` is not reachable from outside.

### 2. Pick a model that fits the hardware

```sh
magnitude hardware --json                # memory and accelerators available to inference
magnitude models recommend --json        # tested models for this machine, each at its chosen quant
magnitude models show <model> --json     # quants, placement, device/host bytes, decode speed by context
```

Choose from `recommend`. For a model that is not in the list, read `show`: the chosen quant must fit on the device
without spilling much into host RAM, and the decode speed must hold up at the context depth you need. `models search
<query>` searches Hugging Face GGUF models. Only pass `pull --force` (more memory than the machine has) when the user
asks for it.

### 3. Acquire and load

```sh
magnitude models pull <model-id|hf-link|owner/repo[:QUANT]> --json
magnitude models list --json             # download and assessment progress, canonical IDs
magnitude models load <model-id> --json
magnitude status                         # Active model shows the loaded ID
```

Downloads, assessment and loading run in the background. `list` and `status` report the current state and never
wait, so poll them; never assume a model is ready because `pull` returned. Use `models cancel <id>` to stop a
download and `models stop [id]` to unload. With `--json`, an error is `{"error": {"message", "code"}}` with a
nonzero exit; branch on `code`. Gated Hugging Face repositories need `magnitude hf login` (device code, no token).

### 4. Route through the gateway

The route catalog has a `magnitude` provider (`internal/core/route/route_ids.go:43`). Its built-in row is free,
OpenAI wire, no auth and last resort. It has no base URL (`internal/provider/registry/load.go:192`). The `local` row
in `internal/assets/providers/defaults.json` points at `http://127.0.0.1:{port}/v1`. That path is not Magnitude's
`/inference/v1`.

1. Set the base URL in the vault `providers` overlay (`registry.OverlayName`). An overlay row replaces the default
   row with the same ID. Write every field:

   ```sh
   claude-code vault overlay get providers   # merge with anything already there
   claude-code vault overlay set providers '{"schema":1,"providers":{"magnitude":{"name":"Magnitude",
     "wire":"openai","surface":"direct","base_url":"http://127.0.0.1:10100/inference/v1",
     "auth":"none","billing":"free","last_resort":true}}}'
   ```

2. Check that the route resolves. The model must be an OpenAI-wire model in the routing catalog
   (`internal/assets/routing/defaults.json` → `models`); otherwise resolve rejects it with "no cell in the closed
   inventory".

   ```sh
   claude-code gateway resolve opencode --provider magnitude --model <catalog-id> --runner pi
   curl -s http://127.0.0.1:10100/inference/v1/models   # the loaded ID must match what the route sends
   ```

3. Unpinned requests reach Magnitude only as the last hop (`routing.local.stage: last`, tiers `fast` and
   `standard`). Pin `--provider magnitude` to lead with it.

To skip the gateway, run `magnitude connections connect <harness> --set-model <id>`. List harness IDs with
`magnitude connections list`. For other machines, read `magnitude docs remote-access`.

## Verify

- `magnitude status` shows the intended Active model.
- `gateway resolve` prints a `[lead]` hop `…@magnitude·magnitude/<id>`.
- A request to `/inference/v1/models` lists that ID.

## Gotchas

- A command that is not `serve` or `app open` never starts the service. "Connection refused" means nothing is
  serving; do not retry the model command in a loop.
- Running `serve` while the desktop app is open does not start a second service; it waits.
- An overlay row replaces the default row instead of merging into it, so a partial row drops the fields it omits.
- Network access (`~/.magnitude/config.json` `network.*`) exposes inference to other devices. Change it only when the
  user asks, and keep its API key in the vault, never in a tracked file.
