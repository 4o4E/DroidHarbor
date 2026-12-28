import assert from 'node:assert/strict'
import { test } from 'node:test'
import { androidKeyCode, androidMetaState, resolveKeyboardAction } from '../src/media/keyModifiers.ts'

function keyEvent(overrides: {
  code: string
  key: string
  shiftKey?: boolean
  altKey?: boolean
  ctrlKey?: boolean
  metaKey?: boolean
  modifiers?: string[]
}) {
  const active = new Set(overrides.modifiers ?? [])
  return {
    code: overrides.code,
    key: overrides.key,
    shiftKey: overrides.shiftKey ?? false,
    altKey: overrides.altKey ?? false,
    ctrlKey: overrides.ctrlKey ?? false,
    metaKey: overrides.metaKey ?? false,
    getModifierState: (name: string) => active.has(name),
  }
}

test('NumLock enables Android numeric keypad metadata without leaking lock state', () => {
  const modifiers = { shiftKey: false, altKey: false, ctrlKey: false, metaKey: false }
  assert.equal(androidMetaState({ ...modifiers, getModifierState: key => key === 'NumLock' }), 0x200000)
  assert.equal(androidMetaState({ ...modifiers, getModifierState: () => false }), 0)
})

test('NumLock preserves Shift, Alt, Ctrl and Meta combinations', () => {
  const modifiers = { shiftKey: true, altKey: true, ctrlKey: true, metaKey: true }
  assert.equal(androidMetaState({ ...modifiers, getModifierState: key => key === 'NumLock' }), 0x211003)
  assert.equal(androidMetaState({ ...modifiers, getModifierState: () => false }), 0x11003)
})

test('Maps main keyboard punctuation and symbol keys to Android keycodes', () => {
  const expected: Record<string, number> = {
    Comma: 55,
    Period: 56,
    Backquote: 68,
    Minus: 69,
    Equal: 70,
    BracketLeft: 71,
    BracketRight: 72,
    Backslash: 73,
    Semicolon: 74,
    Quote: 75,
    Slash: 76,
  }
  for (const [code, keyCode] of Object.entries(expected)) {
    assert.equal(androidKeyCode(code), keyCode, code)
  }
})

test('Maps numpad operator and enter keys to Android keycodes', () => {
  const expected: Record<string, number> = {
    NumpadDivide: 154,
    NumpadMultiply: 155,
    NumpadSubtract: 156,
    NumpadAdd: 157,
    NumpadDecimal: 158,
    NumpadComma: 159,
    NumpadEnter: 160,
    NumpadEqual: 161,
  }
  for (const [code, keyCode] of Object.entries(expected)) {
    assert.equal(androidKeyCode(code), keyCode, code)
  }
})

test('Routes punctuation, symbols, and digits through text injection like scrcpy default SDK mode', () => {
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Comma', key: ',' })), { kind: 'text', text: ',' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Period', key: '.' })), { kind: 'text', text: '.' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Slash', key: '/' })), { kind: 'text', text: '/' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Slash', key: '?', shiftKey: true })), { kind: 'text', text: '?' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Digit1', key: '1' })), { kind: 'text', text: '1' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Digit1', key: '!', shiftKey: true })), { kind: 'text', text: '!' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'NumpadDecimal', key: '.', modifiers: ['NumLock'] })), { kind: 'text', text: '.' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Comma', key: '，' })), { kind: 'text', text: '，' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'KeyE', key: '€', ctrlKey: true, altKey: true, modifiers: ['AltGraph'] })), { kind: 'text', text: '€' })
})

test('Keeps letters, space, navigation, and modifier shortcuts on keycode injection', () => {
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'KeyA', key: 'a' })), { kind: 'key', keyCode: 29, metaState: 0 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'KeyA', key: 'A', shiftKey: true })), { kind: 'key', keyCode: 29, metaState: 1 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Space', key: ' ' })), { kind: 'key', keyCode: 62, metaState: 0 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Slash', key: '/', ctrlKey: true })), { kind: 'key', keyCode: 76, metaState: 0x1000 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'NumpadDecimal', key: 'Delete' })), { kind: 'key', keyCode: 158, metaState: 0 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'NumpadEnter', key: 'Enter' })), { kind: 'key', keyCode: 160, metaState: 0 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Slash', key: '/' }), true), { kind: 'key', keyCode: 76, metaState: 0 })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'Comma', key: 'Dead' })), { kind: 'ignore' })
  assert.deepEqual(resolveKeyboardAction(keyEvent({ code: 'KeyA', key: 'Process' })), { kind: 'ignore' })
})
