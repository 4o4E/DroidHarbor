import { useCallback, useEffect, useRef } from 'react'
import { toast } from '@/components/ui/toast'
import { errorMessage } from '@/lib/api'
import { createClipboardSync, type ClipboardCopy } from '@/lib/clipboardSync'
import { writeComputerClipboard } from '@/lib/copyToComputer'
import { useSystemPreferences } from '@/lib/queries'

const NOTICE_ID = 'clipboard-sync'

function showFailure(error: unknown, retry: () => Promise<void>) {
  const reason = !document.hasFocus() ? '此窗口不在前台，浏览器不允许写入电脑剪贴板。'
    : !window.isSecureContext ? '网页通过 HTTP 打开，浏览器只允许在操作网页后的几秒内写入电脑剪贴板。'
      : errorMessage(error)
  // The fixed ID updates one notice, so repeated phone copies cannot pile up.
  toast.add({ id: NOTICE_ID, title: '手机剪贴板未自动同步', description: reason, type: 'error', timeout: 0, actionProps: { children: '复制到电脑', onClick: () => { void retry() } } })
}

// The setting only gates this browser's write, so changing it never touches the media session.
export function useClipboardSync() {
  const enabled = useSystemPreferences().data?.clipboardSync ?? false
  const sync = useRef<ReturnType<typeof createClipboardSync> | null>(null)
  useEffect(() => {
    if (!enabled) return
    // The main and compact windows share one computer clipboard: a write by the
    // focused window resolves the other's failure. Clipboard text is never sent.
    const windows = new BroadcastChannel('droidharbor-clipboard-sync')
    const current = createClipboardSync({
      write: writeComputerClipboard,
      synced: copy => windows.postMessage(copy),
      failed: showFailure,
      clear: () => toast.close(NOTICE_ID),
    })
    windows.onmessage = event => current.complete(event.data)
    sync.current = current
    return () => {
      sync.current = null
      current.cancel()
      windows.close()
    }
  }, [enabled])
  return useCallback((copy: ClipboardCopy) => { void sync.current?.push(copy) }, [])
}
