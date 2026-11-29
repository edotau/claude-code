# Databricks models (claude-code)

Lists the harness's Databricks models in VS Code's chat model picker (Copilot Chat Ask and Agent mode), also in the
Agents window. Requests go through the harness's loopback proxy; the model list comes from
`claude-code configure vscode --models`, and each model uses its own wire (OpenAI chat/completions, Anthropic
Messages or the OpenAI Responses API). A status-bar item switches the profile and refreshes the list.
`Databricks Models: Show Databricks Models` opens one editor tab listing the served models, with a profile toggle on
top (it also sets the chat picker's profile).

`claude-code configure vscode` links this extension into VS Code. VS Code needs a full quit (not a window reload) to
pick up a new build.
