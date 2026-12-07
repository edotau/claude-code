// The state contract of the harness-mods plugin: one block of status lines per band key.
export type Bands = Record<string, readonly string[]>

declare module 'claude-code' {
  interface PluginState {
    'harness-mods': { bands: Bands }
  }
}
