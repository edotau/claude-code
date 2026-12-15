// One line beneath an agent's row, with the age drawn flush right.
export type AgentRowLine = { readonly text: string; readonly age?: string }

// Status lines per band key and child rows per mod key and native agent ID.
export type Bands = Record<string, readonly string[]>
export type AgentRows = Record<string, Readonly<Record<string, readonly AgentRowLine[]>>>

declare module 'claude-code' {
  interface PluginState {
    'harness-mods': { bands: Bands; agentRows: AgentRows }
  }
}
