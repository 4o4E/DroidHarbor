export type ClipboardCopy = { text: string; copySource: string; copySequence: number }
export type ClipboardCompletion = Pick<ClipboardCopy, 'copySource' | 'copySequence'>

type ClipboardSyncTarget = {
  write: (text: string) => Promise<void>
  synced: (copy: ClipboardCompletion) => void
  failed: (error: unknown, retry: () => Promise<void>) => void
  clear: () => void
}

// Completion can precede the RTC event. Keep one watermark per source,
// without retaining clipboard text or a growing list of completed events.
export function createClipboardSync({ write, synced, failed, clear }: ClipboardSyncTarget) {
  const completed = new Map<string, number>()
  let latest = 0
  let active: ClipboardCopy | null = null
  const isCompleted = (copy: ClipboardCompletion) => (completed.get(copy.copySource) ?? 0) >= copy.copySequence
  const remember = (copy: ClipboardCompletion) => {
    completed.set(copy.copySource, Math.max(completed.get(copy.copySource) ?? 0, copy.copySequence))
  }
  async function attempt(copy: ClipboardCopy, current: number) {
    if (current !== latest || isCompleted(copy)) return
    try {
      await write(copy.text)
    } catch (error) {
      if (current === latest && !isCompleted(copy)) failed(error, () => attempt(copy, current))
      return
    }
    if (current !== latest) return
    remember(copy)
    synced({ copySource: copy.copySource, copySequence: copy.copySequence })
    active = null
    clear()
  }
  return {
    async push(copy: ClipboardCopy) {
      if (!copy.text) return
      active = copy
      const current = ++latest
      clear()
      await attempt(copy, current)
    },
    complete(copy: ClipboardCompletion) {
      remember(copy)
      if (active && isCompleted(active)) {
        latest++
        active = null
        clear()
      }
    },
    cancel() {
      latest++
      active = null
      completed.clear()
      clear()
    },
  }
}
