# Databricks models (claude-code)

Lists the harness's Databricks models in VS Code's chat model picker (Copilot Chat Ask and Agent mode), also in the
Agents window. Requests go through the harness's loopback proxy; the model list comes from
`claude-code configure vscode --models`, and each model uses its own wire (OpenAI chat/completions, Anthropic
Messages or the OpenAI Responses API).

`Databricks Models: Show Databricks Models` opens one editor tab: an "All profiles" switch and a checkbox per profile
on top (built from the profiles the harness lists; more than three fold into a "Profiles" dropdown), then one
collapsible section per enabled profile with its models (name, wire, context window, tool calling and vision badges).
The status-bar item reads "Databricks: N profiles" and opens that tab.

The chat picker lists the models of every enabled profile at once. Each entry is named `<model> (<profile>)`, has the
id `<profile>/<model id>` and sends its requests to its own profile's proxy base. The enabled profiles are kept in
VS Code's global state under `databricksModels.enabledProfiles` (default: every listed profile). Models whose name ends
with "(AI Gateway)" or that carry a gateway flag are skipped.

`claude-code configure vscode` links this extension into VS Code. VS Code needs a full quit (not a window reload) to
pick up a new build.

## Per-profile groups and toggles in VS Code's native views

VS Code 1.148 has no per-profile group or toggle for one chat-provider vendor, so the profile switches live only in the
`Show Databricks Models` tab. In the native Language Models view a vendor has one tab. Nested groups exist only as
user-created provider groups: a `configuration` schema on the `languageModelChatProviders` contribution makes the "+"
button add a named group, and VS Code then asks the provider for that group's models, passing `group` and `configuration`
(typed only in the proposed `chatProvider` API, which this extension does not enable). A contribution is static JSON, so
it cannot list the registry's profiles, and a group's menu holds only settings, rename, API key, add model and delete: no
on/off switch. `LanguageModelChatInformation` has no group or category field. The per-model `(profile)` suffix and the
`Databricks <profile>` detail line are therefore the native grouping; the enabled-profile state stays the one the panel
edits.
