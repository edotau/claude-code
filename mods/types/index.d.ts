import type { AgentRowLine } from '../shared/host'

// The state contract of the harness-mods plugin: status lines per band key, and per mod key the additional
// child rows appended beneath each engine agent's native `AgentRow`, keyed by agent id.
export type Bands = Record<string, readonly string[]>
export type AgentRows = Record<string, Readonly<Record<string, readonly AgentRowLine[]>>>

declare module 'claude-code' {
  interface PluginState {
    'harness-mods': { bands: Bands; agentRows: AgentRows }
  }
}
