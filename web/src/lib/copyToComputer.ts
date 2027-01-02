import { toast } from '@/components/ui/toast'
import { errorMessage } from './api'

export async function writeComputerClipboard(text: string) {
  if (window.isSecureContext && navigator.clipboard) {
    await navigator.clipboard.writeText(text)
    return
  }
  // LAN HTTP still supports Chromium's user-gesture copy command. Supplying the
  // text from the copy event keeps focus: blurring the phone releases held input.
  const supply = (event: ClipboardEvent) => {
    event.preventDefault()
    event.stopImmediatePropagation()
    event.clipboardData?.setData('text/plain', text)
  }
  window.addEventListener('copy', supply, true)
  try {
    if (!document.execCommand('copy')) throw new Error('浏览器拒绝复制到系统剪贴板')
  } finally {
    window.removeEventListener('copy', supply, true)
  }
}

export async function copyToComputer(text: string) {
  try {
    await writeComputerClipboard(text)
    toast.add({ title: '已复制到电脑剪贴板', type: 'success' })
  } catch (error) {
    toast.add({ title: '复制到电脑未完成', description: errorMessage(error), type: 'error' })
  }
}
