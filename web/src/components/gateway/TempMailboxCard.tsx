import { useRef } from 'react'
import { Copy, Plus, Share2, Trash2, Pin, PinOff } from 'lucide-react'
import { copyText } from '../../lib/notifications'
import { useCountdown } from '../../hooks/useCountdown'
import type { TempMailboxSummary } from '../../types'

interface TempMailboxCardProps {
  summary: TempMailboxSummary
  onExtend: (id: number) => void
  onTogglePin: (id: number, currentPinned: boolean, remainingSeconds?: number) => void
  onDelete: (id: number) => void
  onShare: (id: number) => void
  onNotice: (text: string) => void
}

export function TempMailboxCard({
  summary,
  onExtend,
  onTogglePin,
  onDelete,
  onShare,
  onNotice,
}: TempMailboxCardProps) {
  const { mailbox } = summary
  const countdown = useCountdown(mailbox.expires_at)
  const lastRemainingSecondsRef = useRef<number | null>(null)

  if (countdown.remainingSeconds !== null && countdown.remainingSeconds > 0) {
    lastRemainingSecondsRef.current = countdown.remainingSeconds
  }

  async function handleCopy() {
    const ok = await copyText(mailbox.address)
    onNotice(ok ? `已复制地址 ${mailbox.address}` : `复制失败，地址为 ${mailbox.address}`)
  }

  // Pinned means "no expiry", which reaches the client as null or, from a server that
  // omits empty fields, as no key at all. The countdown already treats both as pinned;
  // reading `=== null` here rendered the omitted form as unpinned and made its toggle
  // pin the mailbox again, so it could never be unpinned.
  const isPinned = countdown.isPinned

  function handleTogglePinClick() {
    const resumeSeconds = isPinned ? (lastRemainingSecondsRef.current ?? undefined) : (countdown.remainingSeconds ?? undefined)
    onTogglePin(mailbox.id, isPinned, resumeSeconds)
  }
  return (
    <div className="card-lift rounded-panel border border-black/10 bg-white p-4 shadow-glass-high sm:p-5">
      {/* Row 1: Full Mailbox Address + Copy Button + Top-right Borderless Pin */}
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 flex-1 items-center gap-1.5">
          <span className="truncate font-mono text-base font-bold text-ink" title={mailbox.address}>
            {mailbox.address}
          </span>
          <button
            type="button"
            onClick={handleCopy}
            className="shrink-0 rounded-lg p-1 text-black/40 transition hover:bg-paper hover:text-ink active:scale-90"
            title="复制邮箱地址"
            aria-label="复制邮箱地址"
          >
            <Copy size={14} />
          </button>
        </div>

        {/* Top-Right Borderless Pin Button */}
        <button
          type="button"
          onClick={handleTogglePinClick}
          className={`shrink-0 p-1 transition active:scale-90 ${
            isPinned
              ? 'text-pine hover:text-pine/80'
              : 'text-black/30 hover:text-pine'
          }`}
          title={isPinned ? '取消长期保留（恢复倒计时）' : '设为长期保留邮箱'}
          aria-label={isPinned ? '取消长期保留' : '设为长期保留'}
        >
          {isPinned ? <PinOff size={16} /> : <Pin size={16} />}
        </button>
      </div>

      {mailbox.label && (
        <p className="mt-0.5 truncate text-[11px] text-black/45">{mailbox.label}</p>
      )}

      {/* Row 2: Counts + Countdown Capsule + Share & Delete on the same row */}
      <div className="mt-3 flex items-center justify-between gap-2 border-t border-black/5 pt-2.5 text-xs">
        <div className="flex min-w-0 items-center gap-2">
          <div className="flex shrink-0 items-center gap-1 text-black/50">
            <span>
              邮件 <span className="font-mono font-bold text-pine">{summary.message_count}</span>
            </span>
            <span className="text-black/25">·</span>
            <span>
              未读{' '}
              <span className={`font-mono font-bold ${summary.unread_count > 0 ? 'text-coral' : 'text-coral/60'}`}>
                {summary.unread_count}
              </span>
            </span>
          </div>

          {/* Countdown Capsule */}
          <div className="shrink-0">
            {isPinned ? (
              <div
                className="inline-flex items-center gap-1 rounded-full border border-pine/20 bg-pine/10 px-2 py-0.5 font-mono text-xs font-bold text-pine select-none shadow-xs"
                title="已长期保留（有效时间无限）"
              >
                <span className="text-xs leading-none font-sans font-bold">∞</span>
                <span className="text-[10px] font-sans font-medium">长期有效</span>
              </div>
            ) : (
              <button
                type="button"
                onClick={() => onExtend(mailbox.id)}
                className="group relative inline-flex items-center justify-center overflow-hidden rounded-full border border-pine/25 bg-sage/60 px-2 py-0.5 font-mono text-xs font-bold text-pine transition hover:border-pine/50 hover:bg-pine hover:text-white active:scale-95 shadow-xs"
                title="点击延长有效时间 30 分钟"
                aria-label="点击延长有效时间 30 分钟"
              >
                <span className="inline-flex items-center gap-1 group-hover:hidden">
                  <span className="h-1.5 w-1.5 rounded-full bg-pine animate-pulse" />
                  <span>{countdown.formatted}</span>
                </span>
                <span className="hidden items-center gap-0.5 group-hover:inline-flex">
                  <Plus size={12} className="stroke-[2.5]" />
                  <span className="font-sans text-[11px] font-semibold">+30m</span>
                </span>
              </button>
            )}
          </div>
        </div>

        {/* Actions: Share & Delete on the same row */}
        <div className="flex shrink-0 items-center gap-1">
          <button
            type="button"
            onClick={() => onShare(mailbox.id)}
            className="p-1 text-black/40 transition hover:text-ink active:scale-90"
            title="分享此邮箱"
            aria-label="分享此邮箱"
          >
            <Share2 size={14} />
          </button>
          <button
            type="button"
            onClick={() => onDelete(mailbox.id)}
            className="p-1 text-coral/70 transition hover:text-coral active:scale-90"
            title="销毁邮箱"
            aria-label="销毁邮箱"
          >
            <Trash2 size={14} />
          </button>
        </div>
      </div>
    </div>
  )
}
