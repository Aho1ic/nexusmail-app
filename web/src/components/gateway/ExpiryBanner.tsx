import { useEffect, useRef } from 'react'
import { AlertTriangle, Clock } from 'lucide-react'

interface ExpiryBannerProps {
  remainingSeconds: number | null
  isPinned: boolean
  onExtend: () => void
  onNotice?: (text: string) => void
}

export function ExpiryBanner({
  remainingSeconds,
  isPinned,
  onExtend,
  onNotice,
}: ExpiryBannerProps) {
  const alerted5Min = useRef(false)
  const alerted1Min = useRef(false)

  useEffect(() => {
    if (isPinned || remainingSeconds === null) {
      alerted5Min.current = false
      alerted1Min.current = false
      return
    }

    if (remainingSeconds <= 300 && remainingSeconds > 60 && !alerted5Min.current) {
      alerted5Min.current = true
      onNotice?.('邮箱将在 5 分钟后过期，建议及时续期')
    }

    if (remainingSeconds <= 60 && remainingSeconds > 0 && !alerted1Min.current) {
      alerted1Min.current = true
      onNotice?.('邮箱即将在 1 分钟内过期！')
    }

    if (remainingSeconds > 300) {
      alerted5Min.current = false
      alerted1Min.current = false
    }
  }, [remainingSeconds, isPinned, onNotice])

  if (isPinned || remainingSeconds === null || remainingSeconds > 300) {
    return null
  }

  const isCritical = remainingSeconds <= 60

  return (
    <div
      role="alert"
      className={`flex items-center justify-between gap-3 rounded-card px-4 py-2.5 text-xs font-semibold shadow-sm transition ${
        isCritical
          ? 'border border-coral/30 bg-coral/15 text-coral'
          : 'border border-amber-500/30 bg-amber-500/10 text-amber-900'
      }`}
    >
      <div className="flex items-center gap-2">
        {isCritical ? <AlertTriangle size={15} /> : <Clock size={15} />}
        <span>
          {isCritical ? '邮箱即将过期（不足 1 分钟）' : '邮箱将在 5 分钟内过期'}
        </span>
      </div>
      <button
        type="button"
        onClick={onExtend}
        className="rounded-lg bg-white px-2.5 py-1 text-xs font-bold shadow-sm transition hover:bg-paper active:scale-95"
      >
        立即续期 +30m
      </button>
    </div>
  )
}
