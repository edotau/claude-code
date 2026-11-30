// High-contrast hex palettes for the full-screen chat TUI, derived from default_palettes.json (minimal + gemini).
import type { Family } from '../hooks/chat.ts'

export type ThemeName = 'minimal' | 'gemini'

export type ChatTheme = {
  name: ThemeName
  text: string
  bright: string
  muted: string
  accent: string
  focusBorder: string
  idleBorder: string
  section: string
  activeBg: string
  badgeBg: string
  badgeFg: string
  online: string
  offline: string
  warn: string
  family: Record<Family, string>
}

export const THEMES: Record<ThemeName, ChatTheme> = {
  minimal: {
    name: 'minimal',
    text: '#E6ECF8',
    bright: '#F0F4FF',
    muted: '#A5ADCB',
    accent: '#9CC09F',
    focusBorder: '#8AADF4',
    idleBorder: '#6E738D',
    section: '#8AADF4',
    activeBg: '#1E2A36',
    badgeBg: '#2E2820',
    badgeFg: '#EED49F',
    online: '#A6DA95',
    offline: '#6E738D',
    warn: '#EED49F',
    family: {
      claude: '#F5A97F',
      codex: '#A6DA95',
      gemini: '#8AADF4',
      copilot: '#C89BD8',
      opencode: '#EED49F',
      pi: '#9CC09F',
      owner: '#F0F4FF',
      other: '#CAD3F5',
    },
  },
  gemini: {
    name: 'gemini',
    text: '#F0EBF8',
    bright: '#FFFFFF',
    muted: '#B4A7C7',
    accent: '#7FA6E0',
    focusBorder: '#C89BD8',
    idleBorder: '#7A638A',
    section: '#C89BD8',
    activeBg: '#2D1B3D',
    badgeBg: '#3D1F36',
    badgeFg: '#FF9EBB',
    online: '#A6DA95',
    offline: '#7A638A',
    warn: '#EED49F',
    family: {
      claude: '#F5A97F',
      codex: '#A6DA95',
      gemini: '#7FA6E0',
      copilot: '#C89BD8',
      opencode: '#EED49F',
      pi: '#9CC09F',
      owner: '#FFFFFF',
      other: '#E06B93',
    },
  },
}

// resolveTheme picks a valid theme name, defaulting to minimal.
export const resolveTheme = (name?: string): ChatTheme => (name === 'gemini' ? THEMES.gemini : THEMES.minimal)

export const nextTheme = (name: ThemeName): ThemeName => (name === 'minimal' ? 'gemini' : 'minimal')
