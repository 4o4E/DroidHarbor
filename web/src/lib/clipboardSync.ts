type ClipboardSyncTarget = {
  write: (text: string) => Promise<void>
  synced: () => void
  failed: (text: string, error: unknown) => void
  clear: () => void
}

// Only the newest phone copy owns the notice. Superseded, cancelled or
// other-window results must not reopen it or offer stale text.
export function createClipboardSync({ write, synced, failed, clear }: ClipboardSyncTarget) {
  let latest = 0
  return {
    async push(text: string) {
      if (!text) return
      const current = ++latest
      try {
        await write(text)
      } catch (error) {
        if (current === latest) failed(text, error)
        return
      }
      if (current !== latest) return
      clear()
      synced()
    },
    cancel() {
      latest++
      clear()
    },
  }
}
