import { Search, RotateCw, Copy } from 'lucide-react'
import { formatDate, displaySender } from '../../lib/format'
import { copyText } from '../../lib/notifications'
import { LoadError } from './LoadError'
import type { TempMessage } from '../../types'

interface TempMessageListProps {
  messages: TempMessage[]
  selected: TempMessage | null
  loading: boolean
  // A failed load replaces the empty state, which would otherwise claim there is no mail.
  error?: string
  onRetry?: () => void
  query: string
  onQueryChange: (q: string) => void
  onRefresh: () => void
  onSelect: (msg: TempMessage) => void
  // Set while the mailbox holds older mail than the list shows.
  onLoadMore?: () => void
  loadingMore?: boolean
  onNotice: (text: string) => void
}

export function TempMessageList({
  messages,
  selected,
  loading,
  error = '',
  onRetry,
  query,
  onQueryChange,
  onRefresh,
  onSelect,
  onLoadMore,
  loadingMore = false,
  onNotice,
}: TempMessageListProps) {
  return (
    <div className="flex h-full w-full flex-col overflow-hidden bg-white/70 backdrop-blur-xl">
      {/* Header & Search */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b border-black/5 p-4">
        <div className="relative min-w-0 flex-1">
          <Search size={15} className="absolute left-3 top-1/2 -translate-y-1/2 text-black/40" />
          <input
            type="text"
            value={query}
            onChange={e => onQueryChange(e.target.value)}
            placeholder="搜索邮件主题、发件人或正文..."
            className="input pl-9"
          />
        </div>
        <button
          type="button"
          onClick={onRefresh}
          disabled={loading}
          className="rounded-xl border border-black/10 bg-white p-2.5 text-black/60 shadow-sm transition hover:bg-paper active:scale-95 disabled:opacity-40"
          title="刷新邮件"
          aria-label="刷新邮件"
        >
          <RotateCw size={15} className={loading ? 'animate-spin' : ''} />
        </button>
      </div>

      {/* Message Feed */}
      <div className="flex-1 overflow-y-auto p-3 space-y-2">
        {error && <LoadError message={error} onRetry={onRetry} />}

        {messages.length === 0 && !loading && !error && (
          <div className="grid h-48 place-items-center text-center text-xs text-black/40">
            暂无收到的临时邮件
          </div>
        )}

        {messages.map(msg => {
          const isSelected = selected?.id === msg.id

          // The row opens through the button inside its heading, stretched over the
          // whole card by its ::after, so the full card stays clickable while the
          // keyboard and screen readers get one real control per message. The code
          // chip sits above the stretch as a sibling button; a button nested in a
          // button is invalid and unreachable.
          return (
            <div
              key={msg.id}
              className={`row-lift relative rounded-card p-3.5 transition focus-within:ring-2 focus-within:ring-pine/30 ${
                isSelected
                  ? 'bg-sage/70 shadow-lift-1'
                  : 'bg-white/80 hover:bg-white'
              }`}
            >
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2">
                    <span
                      className={`h-2 w-2 shrink-0 rounded-full ${msg.is_read ? 'invisible' : 'bg-coral'}`}
                      aria-hidden
                    />
                    <span className={`truncate text-sm ${!msg.is_read ? 'font-bold text-ink' : 'font-medium text-black/65'}`}>
                      {displaySender(msg.sender || msg.envelope_from)}
                    </span>
                    {!msg.is_read && <span className="sr-only">未读</span>}
                  </div>
                  <h3 className={`mt-1 truncate text-xs ${!msg.is_read ? 'font-semibold text-black/85' : 'text-black/55'}`}>
                    <button
                      type="button"
                      onClick={() => onSelect(msg)}
                      aria-current={isSelected ? 'true' : undefined}
                      className="block w-full truncate text-left outline-none after:absolute after:inset-0 after:rounded-card after:content-['']"
                    >
                      {msg.subject || '（无主题）'}
                    </button>
                  </h3>
                  <p className="mt-1 line-clamp-2 text-xs leading-5 text-black/40">
                    {msg.snippet || msg.body_text}
                  </p>
                </div>

                <div className="shrink-0 text-right">
                  <time className="text-[10px] text-black/35">
                    {formatDate(msg.received_at)}
                  </time>
                </div>
              </div>

              {msg.otp_code && (
                <div className="relative z-10 mt-2.5 flex items-center">
                  <button
                    type="button"
                    onClick={async () => {
                      const ok = await copyText(msg.otp_code!)
                      onNotice(ok ? `已复制验证码 ${msg.otp_code}` : `复制失败，验证码为 ${msg.otp_code}`)
                    }}
                    className="inline-flex items-center gap-1.5 rounded-full border border-pine/20 bg-sage/60 px-3 py-1 font-mono text-xs font-bold tracking-[.15em] text-pine shadow-xs transition hover:border-pine/40 hover:bg-sage hover:text-ink active:scale-95"
                    title={`点击复制验证码 ${msg.otp_code}`}
                    aria-label={`复制验证码 ${msg.otp_code}`}
                  >
                    <span>{msg.otp_code}</span>
                    <Copy size={12} className="opacity-70" />
                  </button>
                </div>
              )}
            </div>
          )
        })}

        {onLoadMore && (
          <button
            type="button"
            disabled={loading || loadingMore}
            onClick={onLoadMore}
            className="w-full rounded-2xl py-3 text-xs font-semibold text-pine/60 transition hover:bg-sage/40"
          >
            {loadingMore ? '加载中…' : '加载更多'}
          </button>
        )}
      </div>
    </div>
  )
}
