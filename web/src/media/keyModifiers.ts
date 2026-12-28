type KeyModifiers = Pick<KeyboardEvent, 'shiftKey' | 'altKey' | 'ctrlKey' | 'metaKey' | 'getModifierState'>
type KeyInputEvent = KeyModifiers & Pick<KeyboardEvent, 'code' | 'key'>

export type KeyboardAction =
  | { kind: 'text'; text: string }
  | { kind: 'key'; keyCode: number; metaState: number }
  | { kind: 'ignore' }

const keyCodes: Record<string, number> = {
  ArrowDown: 20,
  ArrowLeft: 21,
  ArrowRight: 22,
  ArrowUp: 19,
  AltLeft: 57,
  AltRight: 58,
  Backquote: 68,
  Backslash: 73,
  Backspace: 67,
  BracketLeft: 71,
  BracketRight: 72,
  Comma: 55,
  ControlLeft: 113,
  ControlRight: 114,
  Delete: 112,
  End: 123,
  Enter: 66,
  Equal: 70,
  Escape: 111,
  Home: 122,
  Insert: 124,
  MetaLeft: 117,
  MetaRight: 118,
  Minus: 69,
  NumpadAdd: 157,
  NumpadComma: 159,
  NumpadDecimal: 158,
  NumpadDivide: 154,
  NumpadEnter: 160,
  NumpadEqual: 161,
  NumpadMultiply: 155,
  NumpadSubtract: 156,
  PageDown: 93,
  PageUp: 92,
  Period: 56,
  Quote: 75,
  Semicolon: 74,
  ShiftLeft: 59,
  ShiftRight: 60,
  Slash: 76,
  Space: 62,
  Tab: 61,
}

export function androidKeyCode(code: string): number | undefined {
  if (code in keyCodes) return keyCodes[code]
  if (/^Key[A-Z]$/.test(code)) return 29 + code.charCodeAt(3) - 65
  if (/^Digit[0-9]$/.test(code)) return 7 + Number(code[5])
  if (/^Numpad[0-9]$/.test(code)) return 144 + Number(code[6])
  if (/^F([1-9]|1[0-2])$/.test(code)) return 131 + Number(code.slice(1)) - 1
  return undefined
}

export function androidMetaState(event: KeyModifiers): number {
  // Android NUMPAD keys are navigation keys unless META_NUM_LOCK_ON is set.
  return (event.shiftKey ? 1 : 0) | (event.altKey ? 2 : 0)
    | (event.ctrlKey ? 0x1000 : 0) | (event.metaKey ? 0x10000 : 0)
    | (event.getModifierState('NumLock') ? 0x200000 : 0)
}

function singlePrintableChar(key: string): boolean {
  const chars = [...key]
  if (chars.length !== 1) return false
  const codePoint = chars[0].codePointAt(0)
  return codePoint !== undefined && codePoint >= 0x20 && codePoint !== 0x7f
}

// Match scrcpy's default SDK keyboard mode: send numbers and punctuation/symbols
// via INJECT_TEXT while keeping letters, space, navigation, and shortcuts on INJECT_KEYCODE.
export function resolveKeyboardAction(event: KeyInputEvent, keyAlreadyHeld = false): KeyboardAction {
  if (event.key === 'Dead' || event.key === 'Process') return { kind: 'ignore' }
  const altGraph = event.getModifierState('AltGraph')
  const hasShortcutModifier = (event.ctrlKey || event.altKey || event.metaKey) && !altGraph
  if (!keyAlreadyHeld && !hasShortcutModifier && singlePrintableChar(event.key) && !/^[a-zA-Z ]$/.test(event.key)) {
    return { kind: 'text', text: event.key }
  }
  const keyCode = androidKeyCode(event.code)
  if (keyCode === undefined) return { kind: 'ignore' }
  return { kind: 'key', keyCode, metaState: androidMetaState(event) }
}
