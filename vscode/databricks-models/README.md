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
