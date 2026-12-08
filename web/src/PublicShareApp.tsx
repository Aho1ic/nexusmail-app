import { useCallback, useEffect, useMemo, useState } from 'react'
import { AlertCircle, ArrowLeft } from 'lucide-react'
import { formatFullDate } from './lib/format'
import { messageDocument } from './lib/messagehtml'
import { api, APIError } from './lib/api'
import type { PublicShareView, TempMessage } from './types'

export function PublicShareApp() {
  const token = window.location.pathname.replace(/^\/s\//, '')
  const [loading, setLoading] = useState(true)
  // 'gone' is the server's answer about the link; 'failed' is not getting one.
  const [error, setError] = useState<'' | 'gone' | 'failed'>('')
  const [shareData, setShareData] = useState<PublicShareView | null>(null)

  const [mailboxMessages, setMailboxMessages] = useState<TempMessage[]>([])
  const [cursor, setCursor] = useState<string | undefined>()
  const [loadingMore, setLoadingMore] = useState(false)
  const [moreFailed, setMoreFailed] = useState(false)
  const [selectedMsg, setSelectedMsg] = useState<TempMessage | null>(null)
  // Below md there is room for the list or the reader, not both: a fixed 320px list
  // left the reader about 40px at 375px. A mailbox share opens on its list.
  const [pane, setPane] = useState<'list' | 'detail'>('list')

  const loadShare = useCallback(async () => {
    try {
      setLoading(true)
      setError('')
      const res = await api.publicShare(token)
      setShareData(res)

      if (res.kind === 'temp_message' && res.message) {
        setSelectedMsg(res.message)
      } else if (res.kind === 'temp_mailbox') {
        const listRes = await api.publicShareMessages(token)
        setMailboxMessages(listRes.items || [])
        setCursor(listRes.next_cursor)
        if (listRes.items?.length) {
          setSelectedMsg(listRes.items[0])
        }
      }
    } catch (err) {
      setError(err instanceof APIError && err.status === 404 ? 'gone' : 'failed')
    } finally {
      setLoading(false)
    }
  }, [token])
  useEffect(() => { loadShare() }, [loadShare])

  async function loadMore() {
    if (!cursor) return
    setLoadingMore(true)
    setMoreFailed(false)
    try {
      const page = await api.publicShareMessages(token, new URLSearchParams({ cursor }))
      setMailboxMessages(items => [...items, ...(page.items || [])])
      setCursor(page.next_cursor)
    } catch {
      setMoreFailed(true)
    } finally {
      setLoadingMore(false)
    }
  }

  // The frame is a sandboxed opaque origin: contentDocument is null and the old
  // doc.write path silently rendered an empty body in a real browser. srcDoc is
  // the MessageDetail contract for untrusted mail HTML; the text fallback is
  // escaped so body content cannot inject markup into the frame document.
  const frameDoc = useMemo(() => {
    if (!selectedMsg) return ''
    const content =
      selectedMsg.body_html ||
      `<pre style="white-space: pre-wrap; font-family: sans-serif; font-size: 14px; line-height: 1.6; color: #1a1a1a;">${escapeText(selectedMsg.body_text || '')}</pre>`
    return messageDocument(content)
  }, [selectedMsg])

  if (loading) {
    return (
      <div className="flex h-screen w-screen items-center justify-center bg-[#f4f1e8]">
        <div className="text-sm font-semibold text-black/50">正在加载分享内容...</div>
      </div>
    )
  }

  if (error || !shareData) {
    return (
      <div className="flex h-screen w-screen items-center justify-center bg-[#f4f1e8] p-4">
        <div className="max-w-md rounded-panel border border-black/10 bg-white p-8 text-center shadow-glass-high">
          <AlertCircle size={32} className="mx-auto text-coral" />
          <h1 className="mt-4 font-serif text-xl font-bold text-ink">分享链接不可用</h1>
          <p className="mt-2 text-sm text-black/60">{error === 'failed' ? '暂时无法打开，请检查网络后重试' : '链接不存在或已过期'}</p>
          {error === 'failed' && (
            <button type="button" onClick={loadShare} className="mt-4 rounded-2xl bg-pine px-4 py-2 text-xs font-semibold text-white">重试</button>
          )}
        </div>
      </div>
    )
  }

  const isMailbox = shareData.kind === 'temp_mailbox'
  const showReader = !isMailbox || pane === 'detail'

  return (
    <div className="app-stage flex h-screen w-screen overflow-hidden p-2 text-ink md:p-4">
      <div className="relative flex h-full w-full overflow-hidden bg-white md:rounded-shell md:border md:border-white/60 md:shadow-stage">
        {/* Left pane for mailbox view */}
        {shareData.kind === 'temp_mailbox' && (
          <aside
            aria-label="分享的邮件列表"
            className={`${pane === 'list' ? 'flex' : 'hidden'} w-full shrink-0 flex-col overflow-y-auto border-r border-black/5 bg-paper/40 p-4 md:flex md:w-80`}
          >
            <h2 className="font-serif text-lg font-bold text-ink">公开分享邮箱</h2>
            <p className="mt-1 break-all font-mono text-xs text-black/60">{shareData.mailbox?.address}</p>

            <div className="mt-4 space-y-2">
              {mailboxMessages.length === 0 && (
                <div className="p-4 text-center text-xs text-black/40">该邮箱暂无邮件</div>
              )}
              {mailboxMessages.map(m => (
                <button
                  key={m.id}
                  type="button"
                  onClick={() => { setSelectedMsg(m); setPane('detail') }}
                  aria-current={selectedMsg?.id === m.id ? 'true' : undefined}
                  className={`block w-full rounded-card p-3 text-left transition ${
                    selectedMsg?.id === m.id
                      ? 'bg-sage/70 shadow-sm'
                      : 'bg-white hover:bg-paper'
                  }`}
                >
                  <span className="block truncate text-xs font-bold text-ink">{m.sender || m.envelope_from}</span>
                  <span className="block truncate text-xs text-black/80">{m.subject || '（无主题）'}</span>
                  <span className="mt-1 block text-[10px] text-black/40">{formatFullDate(m.received_at)}</span>
                </button>
              ))}
              {cursor && (
                <button type="button" disabled={loadingMore} onClick={loadMore} className="w-full rounded-2xl py-3 text-xs font-semibold text-pine/70 transition hover:bg-sage/40">
                  {loadingMore ? '加载中…' : moreFailed ? '加载失败，点击重试' : '加载更多'}
                </button>
              )}
            </div>
          </aside>
        )}

        {/* Main message viewer */}
        <main className={`${showReader ? 'flex' : 'hidden'} min-w-0 flex-1 flex-col overflow-hidden bg-white p-4 md:flex md:p-6`}>
          {isMailbox && (
            <button
              type="button"
              onClick={() => setPane('list')}
              className="mb-3 inline-flex w-fit items-center gap-1 text-xs font-semibold text-pine md:hidden"
            >
              <ArrowLeft size={14} />
              <span>返回列表</span>
            </button>
          )}
          {selectedMsg ? (
            <>
              <div className="border-b border-black/5 pb-4">
                <p className="text-[10px] font-bold uppercase tracking-wider text-pine/50">
                  {formatFullDate(selectedMsg.received_at)}
                </p>
                <h1 className="mt-2 break-words font-serif text-2xl font-bold text-ink">
                  {selectedMsg.subject || '（无主题）'}
                </h1>
                <p className="mt-2 text-xs text-black/60">
                  来自 <strong className="text-ink">{selectedMsg.sender || selectedMsg.envelope_from}</strong> 发给{' '}
                  <span className="font-mono">{selectedMsg.recipients}</span>
                </p>
              </div>

              <div className="flex-1 overflow-hidden pt-4">
                <iframe
                  title="邮件正文"
                  sandbox="allow-popups allow-popups-to-escape-sandbox"
                  referrerPolicy="no-referrer"
                  srcDoc={frameDoc}
                  className="h-full w-full rounded-card border border-black/5 bg-white"
                />
              </div>
            </>
          ) : (
            <div className="grid h-full place-items-center text-xs text-black/40">
              请选择左侧邮件查看
            </div>
          )}
        </main>
      </div>
    </div>
  )
}

function escapeText(value: string): string {
  return value
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}
