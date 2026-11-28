import { useState } from 'react'
import { Check, Copy, Link2, RefreshCw, RotateCw, Trash2 } from 'lucide-react'
import { copyText } from '../../lib/notifications'
import { formatFullDate } from '../../lib/format'
import { LoadError } from './LoadError'
import { unlimitedShareConfirm, unlimitedShareWarning } from './ShareDialog'
import type { PublicShare, TempMailboxSummary } from '../../types'

interface SharePanelProps {
  shares: PublicShare[]
  mailboxes: TempMailboxSummary[]
  loading: boolean
  error: string
  onRetry: () => void
  onRevoke: (share: PublicShare) => Promise<void>
  onChangeExpiry: (share: PublicShare, ttlHours: number) => Promise<void>
  onRotate: (share: PublicShare) => Promise<string>
  onNotice: (text: string) => void
}

const expiryOptions = [
  { hours: 1, label: '1 小时' },
  { hours: 24, label: '24 小时 (1 天)' },
  { hours: 168, label: '7 天' },
  { hours: 0, label: '不限期' },
]

// SharePanel is where a public link can be taken back. Creating one used to be the
// only operation the UI offered: the API's revoke, re-expire and rotate had no
// caller, so a link shared by mistake stayed readable until it expired on its own —
// or forever, for one created without an expiry.
//
// The full URL is never listed: only its hash is stored, so the list knows a link by
// its prefix. Rotating is the way to get a usable URL again, and that new URL is
// shown once, exactly like a freshly created one.
export function SharePanel({ shares, mailboxes, loading, error, onRetry, onRevoke, onChangeExpiry, onRotate, onNotice }: SharePanelProps) {
  const [rotated, setRotated] = useState<{ prefix: string; url: string } | null>(null)
  const [copied, setCopied] = useState(false)

  async function copyRotated() {
    if (!rotated) return
    const ok = await copyText(rotated.url)
    setCopied(ok)
    onNotice(ok ? '已复制新的分享链接' : '复制失败，请手动复制链接')
  }

  return (
    <section aria-label="公开分享列表" className="flex h-full w-full flex-col overflow-y-auto bg-white/70 p-6 backdrop-blur-xl">
      <div className="flex items-center justify-between border-b border-black/5 pb-4">
        <div>
          <h2 className="font-serif text-2xl font-bold text-ink">公开分享管理</h2>
          <p className="mt-1 text-xs text-black/50">
            撤销、改期或轮换已生成的只读外链。服务端只保存链接的哈希，完整链接只在生成或轮换时显示一次。
          </p>
        </div>
        <button type="button" onClick={onRetry} disabled={loading} className="button-secondary">
          <RotateCw size={14} className={loading ? 'animate-spin' : ''} />
          <span>刷新</span>
        </button>
      </div>

      {rotated && (
        <div role="status" className="mt-4 space-y-2 rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-3 text-xs text-emerald-900">
          <p>
            链接 <span className="font-mono">{rotated.prefix}…</span> 已轮换，旧链接已失效。新链接<strong>只显示这一次</strong>：
          </p>
          <div className="flex items-center gap-2">
            <input readOnly value={rotated.url} aria-label="新的分享链接" className="input flex-1 bg-white font-mono text-xs" />
            <button type="button" onClick={copyRotated} className="button-secondary px-3 py-2.5" aria-label="复制新的分享链接">
              {copied ? <Check size={16} className="text-pine" /> : <Copy size={16} />}
            </button>
            <button type="button" onClick={() => { setRotated(null); setCopied(false) }} className="button-secondary">
              完成
            </button>
          </div>
        </div>
      )}

      <div className="mt-4 space-y-3">
        {error && <LoadError message={error} onRetry={onRetry} />}
        {!error && !loading && shares.length === 0 && (
          <div className="grid h-40 place-items-center text-center text-xs text-black/40">
            暂无公开分享。在邮箱卡片或邮件详情中点击分享即可生成。
          </div>
        )}
        <ul className="space-y-3">
          {shares.map(share => (
            <ShareRow
              key={share.id}
              share={share}
              mailboxes={mailboxes}
              onRevoke={onRevoke}
              onChangeExpiry={onChangeExpiry}
              onRotated={(url) => { setCopied(false); setRotated({ prefix: share.token_prefix, url }) }}
              onRotate={onRotate}
              onNotice={onNotice}
            />
          ))}
        </ul>
      </div>
    </section>
  )
}

function ShareRow({
  share, mailboxes, onRevoke, onChangeExpiry, onRotate, onRotated, onNotice,
}: {
  share: PublicShare
  mailboxes: TempMailboxSummary[]
  onRevoke: (share: PublicShare) => Promise<void>
  onChangeExpiry: (share: PublicShare, ttlHours: number) => Promise<void>
  onRotate: (share: PublicShare) => Promise<string>
  onRotated: (url: string) => void
  onNotice: (text: string) => void
}) {
  const [ttlHours, setTtlHours] = useState(24)
  const [busy, setBusy] = useState(false)

  const kindLabel = share.kind === 'temp_mailbox' ? '邮箱分享' : '邮件分享'
  const address = share.temp_mailbox_id != null
    ? mailboxes.find(item => item.mailbox.id === share.temp_mailbox_id)?.mailbox.address
    : undefined
  const target = share.kind === 'temp_mailbox'
    ? address ?? `邮箱 #${share.temp_mailbox_id ?? '?'}`
    : `邮件 #${share.temp_message_id ?? '?'}`
  // Pinned-style "no expiry" reaches the client as null or as an omitted field.
  const expires = share.expires_at ?? null
  const expired = expires !== null && expires <= Date.now()

  async function run(action: () => Promise<void>, failure: string) {
    setBusy(true)
    try {
      await action()
    } catch (err) {
      onNotice(`${failure}：${err instanceof Error ? err.message : '未知错误'}`)
    } finally {
      setBusy(false)
    }
  }

  function revoke() {
    if (!window.confirm(`撤销后链接 ${share.token_prefix}… 立即失效，任何人都无法再通过它查看。确定撤销吗？`)) return
    void run(() => onRevoke(share), '撤销失败')
  }

  function changeExpiry() {
    if (ttlHours <= 0 && !window.confirm(unlimitedShareConfirm)) return
    void run(() => onChangeExpiry(share, ttlHours), '更新有效期失败')
  }

  function rotate() {
    if (!window.confirm(`轮换后链接 ${share.token_prefix}… 立即失效，并生成一个只显示一次的新链接。确定轮换吗？`)) return
    void run(async () => onRotated(await onRotate(share)), '轮换失败')
  }

  return (
    <li aria-label={`${kindLabel} ${share.token_prefix}`} className="rounded-panel border border-black/10 bg-white p-4 shadow-glass">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <p className="flex items-center gap-1.5 text-sm font-bold text-ink">
            <Link2 size={14} className="shrink-0 text-pine" />
            <span>{kindLabel}</span>
            <span className="truncate font-mono text-xs font-medium text-black/60">{target}</span>
          </p>
          <p className="mt-1 text-[11px] text-black/50">
            链接 <span className="font-mono">{share.token_prefix}…</span> · 创建于 {formatFullDate(share.created_at)}
          </p>
          <p className={`mt-1 text-[11px] font-semibold ${expired ? 'text-coral' : expires === null ? 'text-amber-800' : 'text-black/60'}`}>
            {expires === null ? '不限期' : expired ? `已过期（${formatFullDate(expires)}）` : `有效至 ${formatFullDate(expires)}`}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <select
            value={ttlHours}
            onChange={event => setTtlHours(Number(event.target.value))}
            aria-label="新的有效期"
            className="input w-auto py-1.5 text-xs"
          >
            {expiryOptions.map(option => <option key={option.hours} value={option.hours}>{option.label}</option>)}
          </select>
          <button type="button" onClick={changeExpiry} disabled={busy} className="button-secondary" title={ttlHours <= 0 ? unlimitedShareWarning : undefined}>
            更新有效期
          </button>
          <button type="button" onClick={rotate} disabled={busy} className="button-secondary">
            <RefreshCw size={12} />
            <span>轮换链接</span>
          </button>
          <button type="button" onClick={revoke} disabled={busy} className="button-secondary text-coral">
            <Trash2 size={12} />
            <span>撤销</span>
          </button>
        </div>
      </div>
    </li>
  )
}
