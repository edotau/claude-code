// The state contract of the harness-mods plugin: one block of status lines per band key, and per mod key the
// body text that replaces an engine agent's row, by the agent's id.
export type Bands = Record<string, readonly string[]>
export type AgentRows = Record<string, Readonly<Record<string, string>>>

declare module 'claude-code' {
  interface PluginState {
    'harness-mods': { bands: Bands; agentRows: AgentRows }
  }
}
