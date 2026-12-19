import { useRef, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { CirclePower } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { toast } from '@/components/ui/toast'
import { api, ApiError, errorMessage } from '@/lib/api'
import { deviceRebootBlocked, type Device } from '@/lib/types'

type Confirmation = { leaseGeneration: number; leased: boolean }

export function DeviceRebootButton({ device, iconOnly = false, disabled = false }: { device: Device; iconOnly?: boolean; disabled?: boolean }) {
  const client = useQueryClient()
  const [confirmation, setConfirmation] = useState<Confirmation | null>(null)
  const [pending, setPending] = useState(false)
  const cancelButton = useRef<HTMLButtonElement>(null)
  const canRequest = !disabled && !pending && device.connectionState === 'online' && !deviceRebootBlocked(device)

  async function reboot() {
    if (!canRequest || !confirmation) return
    setPending(true)
    try {
      await api(`/devices/${encodeURIComponent(device.deviceId)}/reboot`, { method: 'POST', body: confirmation })
      toast.add({ title: '重启请求已受理', description: '设备重新上线后将自动检查启动与锁屏状态。', type: 'success' })
    } catch (error) {
      const unknown = error instanceof ApiError && ['ADB_RESULT_UNKNOWN', 'RESULT_UNKNOWN'].includes(error.code)
      toast.add({ title: unknown ? '重启结果未确认' : '未能重启设备', description: errorMessage(error), type: 'error', timeout: 0 })
    } finally {
      try { await client.invalidateQueries({ queryKey: ['devices'] }, { throwOnError: true }) }
      catch (error) { toast.add({ title: '无法读取设备最新状态', description: errorMessage(error), type: 'error', timeout: 0 }) }
      finally { setPending(false); setConfirmation(null) }
    }
  }

  return <Dialog open={confirmation !== null} onOpenChange={open => {
    if (pending) return
    if (!open) setConfirmation(null)
    else if (canRequest) setConfirmation({ leaseGeneration: device.leaseGeneration, leased: device.allocationState === 'leased' })
  }}>
    <DialogTrigger disabled={!canRequest} aria-label="重启设备" title={iconOnly ? '重启设备' : undefined} render={<Button variant={iconOnly ? 'ghost' : 'outline'} size={iconOnly ? 'icon-sm' : 'default'} />}>
      <CirclePower data-icon={iconOnly ? undefined : 'inline-start'} />{!iconOnly && '重启设备'}
    </DialogTrigger>
    <DialogContent showCloseButton={false} initialFocus={cancelButton}>
      <DialogHeader><DialogTitle>重启 {device.displayName}？</DialogTitle><DialogDescription>这将关闭当前投屏和 ADB 连接，手机暂时离线。{confirmation?.leased ? '当前 AI 租约保留，仍按原时间到期。' : ''}</DialogDescription></DialogHeader>
      <DialogFooter>
        <DialogClose disabled={pending} render={<Button ref={cancelButton} variant="outline" />}>取消</DialogClose>
        <Button variant="destructive" disabled={!canRequest} onClick={() => void reboot()}>{pending ? '正在发送…' : '确认重启'}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
