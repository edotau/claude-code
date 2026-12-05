# Databricks models (claude-code)

Lists the harness's Databricks models in VS Code's chat model picker (Copilot Chat Ask and Agent mode), also in the
Agents window. Requests go through the harness's loopback proxy; the model list comes from
`claude-code configure vscode --models`, and each model uses its own wire (OpenAI chat/completions, Anthropic
Messages or the OpenAI Responses API).

`Databricks Models: Show Databricks Models` opens one editor tab: an "All profiles" switch and a checkbox per profile
on top (built from the profiles the harness lists; more than three fold into a "Profiles" dropdown), then one
collapsible section per enabled profile with its models (name, wire, context window, tool calling and vision badges).
The status-bar item reads "Databricks: N profiles" and opens that tab.

The chat picker lists the models of every enabled profile in its own `[<PROFILE>] - DBX` tab. Each entry is named
with the full `<model_id>` (e.g. `databricks-claude-opus-4-5`), has the internal id `<profile>/<model_id>` and sends its
requests to its own profile's proxy base. Model rows from
`configure vscode --models` carry the unified typed keys (`provider`, `profile`, `host`, `model_id`, `wire`, `state`,
`valid`). Ready chat models are listed unless hidden by picker drops, "(AI Gateway)" marks, or an explicit failed
probe (`claude-code opencode catalog check --all --profile <name>` probes a profile). Antigravity's own model selector
is routed separately by `claude-code gemini vscode --profile <name>`, not by this extension. The enabled profiles are
kept in VS Code's global state under `databricksModels.enabledProfiles` (default: every listed profile).

`claude-code configure vscode` links this extension into VS Code. It stages a copy under
`~/.claude/state/harness/vscode/databricks-models/` whose `package.json` declares one chat vendor per signed-in
Databricks profile, titled `[<PROFILE>] - DBX`, so the Language Models view shows one separated tab per profile; the other
files link back to this folder. VS Code reads vendors only from the manifest, so rerun `configure vscode` after adding
or removing a profile. VS Code needs a full quit (not a window reload) to pick up a new build.
