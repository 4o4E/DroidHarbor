import type { ClipboardCopy } from '@/lib/clipboardSync'
import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from 'react'
import { useClipboardSync } from './useClipboardSync'

type ClipboardEntry = { id: number; text: string }
type HistoryState = Record<string, ClipboardEntry[]>
const Context = createContext<{ entries: HistoryState; record: (deviceId: string, copy: ClipboardCopy) => void; clear: (deviceId: string) => void } | null>(null)

// Only device-origin clipboard messages enter this per-page history.
export function ClipboardHistoryProvider({ children }: { children: ReactNode }) {
  const [entries, setEntries] = useState<HistoryState>({})
  const syncToComputer = useClipboardSync()
  const record = useCallback((deviceId: string, copy: ClipboardCopy) => {
    const { text } = copy
    if (!text) return
    syncToComputer(copy)
    setEntries(current => {
      const previous = current[deviceId] ?? []
      if (previous[0]?.text === text) return current
      const id = (previous[0]?.id ?? 0) + 1
      return { ...current, [deviceId]: [{ id, text }, ...previous].slice(0, 20) }
    })
  }, [syncToComputer])
  const clear = useCallback((deviceId: string) => setEntries(current => ({ ...current, [deviceId]: [] })), [])
  const value = useMemo(() => ({ entries, record, clear }), [entries, record, clear])
  return <Context value={value}>{children}</Context>
}
export function useClipboardHistory(deviceId: string) {
  const history = useContext(Context)
  if (!history) throw new Error('ClipboardHistoryProvider 未挂载')
  const record = useCallback((copy: ClipboardCopy) => history.record(deviceId, copy), [deviceId, history.record])
  return { entries: history.entries[deviceId] ?? [], record, clear: () => history.clear(deviceId) }
}
