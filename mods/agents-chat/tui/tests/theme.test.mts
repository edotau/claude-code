import assert from 'node:assert/strict'
import test from 'node:test'

import { THEMES, nextTheme, resolveTheme } from '../theme.ts'

test('resolveTheme defaults to minimal and switches to gemini', () => {
  assert.equal(resolveTheme().name, 'minimal')
  assert.equal(resolveTheme('unknown').name, 'minimal')
  assert.equal(resolveTheme('gemini').name, 'gemini')
  assert.equal(nextTheme('minimal'), 'gemini')
  assert.equal(nextTheme('gemini'), 'minimal')
})

test('themes use explicit high-contrast hex colors across every agent family', () => {
  for (const th of Object.values(THEMES)) {
    for (const [key, val] of Object.entries(th.family)) {
      assert.match(val, /^#[0-9A-F]{6}$/i, `${th.name}.family.${key} must be 6-digit hex`)
    }
    assert.match(th.text, /^#[0-9A-F]{6}$/i)
    assert.match(th.muted, /^#[0-9A-F]{6}$/i)
    assert.match(th.accent, /^#[0-9A-F]{6}$/i)
  }
})
