import { useCallback, useEffect, useRef, useState } from 'react'
import { Plus, Sparkles, Inbox, Globe, Shield, ScrollText, Layers, Link2 } from 'lucide-react'
import { APIError, api } from '../../lib/api'
import { messageOf } from '../../lib/format'
import { useFlipChrome } from '../flip/FlipWorkspace'
import { ConnectionNotice } from '../shared'
import { useCountdown, setServerSkew } from '../../hooks/useCountdown'
import { useRealtimeEvents, useRealtimeResync } from '../../hooks/useRealtime'
import { TempMailboxCard } from './TempMailboxCard'
import { ExpiryBanner } from './ExpiryBanner'
import { CreateMailboxDialog } from './CreateMailboxDialog'
import { TempMessageList } from './TempMessageList'
import { TempMessageReader } from './TempMessageReader'
import { DomainPoolPanel } from './DomainPoolPanel'
import { AddDomainDialog } from './AddDomainDialog'
import { PolicyEditor } from './PolicyEditor'
import { ShareDialog } from './ShareDialog'
import { SharePanel } from './SharePanel'
import { GatewayLogs } from './GatewayLogs'
import { LoadError } from './LoadError'
import type {
  Account,
  TempDomain,
  TempMailboxSummary,
  TempMessage,
  MailPolicy,
  GatewayLog,
  EventEnvelope,
  PublicShare,
} from '../../types'

type GatewayTab = 'mailboxes' | 'domains' | 'policies' | 'logs' | 'shares'

// One slot per list a tab shows. A load failure used to be swallowed, so an
// unreachable server rendered as an empty mailbox, domain pool or policy list.
type LoadErrors = Record<'mailboxes' | 'domains' | 'messages' | 'policies' | 'logs' | 'shares', string>
const noLoadErrors: LoadErrors = { mailboxes: '', domains: '', messages: '', policies: '', logs: '', shares: '' }

// Searches wait for a pause in typing, as the main feed's search does, instead of
// sending one request per keystroke.
const searchDebounceMs = 250

export default function GatewayWorkspace() {
  const { face, active, flip, flipping, setBlocking } = useFlipChrome()
  const [activeTab, setActiveTab] = useState<GatewayTab>('mailboxes')

  // Data states
  const [mailboxes, setMailboxes] = useState<TempMailboxSummary[]>([])
  const [selectedMailboxID, setSelectedMailboxID] = useState<number | null>(null)
  const [domains, setDomains] = useState<TempDomain[]>([])
  const [messages, setMessages] = useState<TempMessage[]>([])
  const [messageCursor, setMessageCursor] = useState<string | undefined>()
  const [loadingMore, setLoadingMore] = useState(false)
  const [selectedMessage, setSelectedMessage] = useState<TempMessage | null>(null)
  const [policies, setPolicies] = useState<MailPolicy[]>([])
  const [logs, setLogs] = useState<GatewayLog[]>([])
  const [shares, setShares] = useState<PublicShare[]>([])
  const [accounts, setAccounts] = useState<Account[]>([])
  const [loadErrors, setLoadErrors] = useState<LoadErrors>(noLoadErrors)

  // UI / Dialog states
  const [showCreateMailbox, setShowCreateMailbox] = useState(false)
  const [showAddDomain, setShowAddDomain] = useState(false)
  const [shareConfig, setShareConfig] = useState<{ kind: 'temp_message' | 'temp_mailbox'; targetID: number } | null>(null)
  const [messageQuery, setMessageQuery] = useState('')
  const [debouncedMessageQuery, setDebouncedMessageQuery] = useState('')
  const [logModule, setLogModule] = useState('')
  const [logQuery, setLogQuery] = useState('')
  const [debouncedLogQuery, setDebouncedLogQuery] = useState('')
  const [loading, setLoading] = useState(false)
  const [sharesLoading, setSharesLoading] = useState(false)
  const [toast, setToast] = useState('')

  const activeMailbox = mailboxes.find(m => m?.mailbox?.id === selectedMailboxID) ?? mailboxes[0]
  const activeMailboxID = activeMailbox?.mailbox.id
  const countdown = useCountdown(activeMailbox?.mailbox?.expires_at)

  // Mail opened from the log may be in another mailbox. The switch closes the message on screen, so the one to open is
  // handed over it.
  const openAfterSwitch = useRef<TempMessage | null>(null)

  useEffect(() => {
    setSelectedMessage(openAfterSwitch.current)
    openAfterSwitch.current = null
    // The previous mailbox's mail must not stand in for this one's while it loads,
    // or under this one's error if the load fails.
    setMessages([])
    setMessageCursor(undefined)
  }, [activeMailboxID])

  const announce = useCallback((text: string) => {
    setToast(text)
    setTimeout(() => setToast(current => (current === text ? '' : current)), 3000)
  }, [])

  // Manage modal blocking for 3D flip prevention
  const anyModalOpen = showCreateMailbox || showAddDomain || shareConfig !== null
  useEffect(() => {
    setBlocking(anyModalOpen)
  }, [anyModalOpen, setBlocking])

  const reportLoad = useCallback((key: keyof LoadErrors, err: unknown) => {
    const message = err === null ? '' : messageOf(err)
    setLoadErrors(current => (current[key] === message ? current : { ...current, [key]: message }))
  }, [])

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedMessageQuery(messageQuery.trim()), searchDebounceMs)
    return () => window.clearTimeout(timer)
  }, [messageQuery])
  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedLogQuery(logQuery.trim()), searchDebounceMs)
    return () => window.clearTimeout(timer)
  }, [logQuery])

  // Every load that a later one can supersede carries a generation, bumped on entry
  // and compared before any write: searching "a" then "ab" leaves both requests in
  // flight, and without this whichever answered last won — usually the older one.
  const generations = useRef({ mailboxes: 0, messages: 0, logs: 0, shares: 0 })

  // Initial load & data fetches
  const loadMailboxes = useCallback(async () => {
    const current = ++generations.current.mailboxes
    try {
      const res = await api.gatewayMailboxes()
      if (current !== generations.current.mailboxes) return
      setServerSkew(res.server_time)
      const items = res.items || []
      setMailboxes(items)
      // Functional, so this loader does not depend on the selection. It used to, and
      // every mailbox switch re-created it and re-ran the mount effect below, which
      // refetched mailboxes, domains, policies and accounts for a switch that needs
      // only the new mailbox's mail.
      setSelectedMailboxID(selected => selected ?? items[0]?.mailbox.id ?? null)
      reportLoad('mailboxes', null)
    } catch (err) {
      if (current === generations.current.mailboxes) reportLoad('mailboxes', err)
    }
  }, [reportLoad])

  const loadDomains = useCallback(async () => {
    try {
      const res = await api.gatewayDomains()
      setDomains(res || [])
      reportLoad('domains', null)
    } catch (err) {
      reportLoad('domains', err)
    }
  }, [reportLoad])

  const messageParams = useCallback((mailboxID?: number) => {
    const params = new URLSearchParams()
    if (mailboxID) params.set('mailbox_id', String(mailboxID))
    if (debouncedMessageQuery) params.set('query', debouncedMessageQuery)
    params.set('limit', '50')
    return params
  }, [debouncedMessageQuery])

  // The list the user has paged down, named by its parameters. A refresh re-reads the
  // first page only, so for that list the older rows on screen are kept below it;
  // otherwise every arriving message would collapse the list to one page.
  const pagedView = useRef('')
  const shownMessages = useRef(messages)
  useEffect(() => { shownMessages.current = messages }, [messages])

  const loadMessages = useCallback(async (mailboxID?: number) => {
    const current = ++generations.current.messages
    setLoading(true)
    try {
      const params = messageParams(mailboxID)
      const res = await api.gatewayMessages(params)
      if (current !== generations.current.messages) return
      const first = res.items || []
      const last = first[first.length - 1]
      const overlap = last ? shownMessages.current.findIndex(item => item.id === last.id) : -1
      if (pagedView.current === params.toString() && res.next_cursor && overlap >= 0) {
        setMessages([...first, ...shownMessages.current.slice(overlap + 1)])
      } else {
        pagedView.current = ''
        setMessages(first)
        setMessageCursor(res.next_cursor)
      }
      reportLoad('messages', null)
    } catch (err) {
      if (current === generations.current.messages) reportLoad('messages', err)
    } finally {
      // The spinner belongs to the newest load.
      if (current === generations.current.messages) setLoading(false)
    }
  }, [messageParams, reportLoad])

  // Older mail (2026-12-01 R88). A refresh or a switch that starts meanwhile wins: the
  // page read here may no longer follow what the list then shows, and the button is
  // still there.
  async function loadMoreMessages() {
    if (!messageCursor) return
    const current = generations.current.messages
    const params = messageParams(activeMailboxID)
    const view = params.toString()
    params.set('cursor', messageCursor)
    setLoadingMore(true)
    try {
      const res = await api.gatewayMessages(params)
      if (current !== generations.current.messages) return
      pagedView.current = view
      setMessages(shown => [...shown, ...(res.items || [])])
      setMessageCursor(res.next_cursor)
    } catch (err) {
      if (current === generations.current.messages) announce(`加载更多失败：${messageOf(err)}`)
    } finally {
      setLoadingMore(false)
    }
  }

  const loadPolicies = useCallback(async () => {
    try {
      const res = await api.gatewayPolicies()
      setPolicies(res || [])
      reportLoad('policies', null)
    } catch (err) {
      reportLoad('policies', err)
    }
  }, [reportLoad])

  const loadLogs = useCallback(async () => {
    const current = ++generations.current.logs
    try {
      const params = new URLSearchParams()
      if (logModule) params.set('module', logModule)
      if (debouncedLogQuery) params.set('query', debouncedLogQuery)
      params.set('limit', '50')
      const res = await api.gatewayLogs(params)
      if (current !== generations.current.logs) return
      setLogs(res.items || [])
      reportLoad('logs', null)
    } catch (err) {
      if (current === generations.current.logs) reportLoad('logs', err)
    }
  }, [logModule, debouncedLogQuery, reportLoad])

  const loadShares = useCallback(async () => {
    const current = ++generations.current.shares
    setSharesLoading(true)
    try {
      const res = await api.gatewayShares()
      if (current !== generations.current.shares) return
      setShares(res || [])
      reportLoad('shares', null)
    } catch (err) {
      if (current === generations.current.shares) reportLoad('shares', err)
    } finally {
      if (current === generations.current.shares) setSharesLoading(false)
    }
  }, [reportLoad])

  useEffect(() => {
    loadMailboxes()
    loadDomains()
    loadPolicies()
    // Forward actions may only send through a connected primary account; the
    // editor disables that action type when this list holds no `connected` row.
    api.accounts().then(res => setAccounts(res.items || [])).catch(() => setAccounts([]))
  }, [loadMailboxes, loadDomains, loadPolicies])

  // One effect per tab, so a change that concerns one list never reloads another.
  useEffect(() => {
    if (activeTab === 'mailboxes') loadMessages(activeMailboxID)
  }, [activeTab, activeMailboxID, loadMessages])
  useEffect(() => {
    if (activeTab === 'logs') loadLogs()
  }, [activeTab, loadLogs])
  useEffect(() => {
    if (activeTab === 'shares') loadShares()
  }, [activeTab, loadShares])

  // Realtime events handling
  useRealtimeEvents((envelope: EventEnvelope) => {
    if (envelope.type === 'TEMP_MAIL_RECEIVED') {
      loadMailboxes()
      loadMessages(activeMailbox?.mailbox.id)
      announce(`收到新邮件: ${envelope.data.subject ?? ''}`)
    } else if (envelope.type === 'TEMP_MAILBOX_UPDATED') {
      loadMailboxes()
    } else if (envelope.type === 'TEMP_DOMAIN_UPDATED') {
      loadDomains()
    }
  })

  // Realtime reconnect resync
  useRealtimeResync(() => {
    loadMailboxes()
    loadDomains()
    if (activeTab === 'mailboxes') loadMessages(activeMailbox?.mailbox.id)
  })

  // Action handlers
  async function handleExtend(id: number) {
    try {
      await api.extendGatewayMailbox(id)
      loadMailboxes()
      announce('邮箱已成功续期 30 分钟')
    } catch (err) {
      announce('续期失败')
    }
  }

  async function handleTogglePin(id: number, currentPinned: boolean, remainingSeconds?: number) {
    try {
      await api.patchGatewayMailbox(id, {
        pinned: !currentPinned,
        remaining_seconds: remainingSeconds,
      })
      loadMailboxes()
      announce(!currentPinned ? '邮箱已设为长期保留' : '邮箱已恢复倒计时')
    } catch {
      announce('操作失败')
    }
  }

  async function handleDeleteMailbox(id: number) {
    if (!window.confirm('确定要销毁此临时邮箱及其全部邮件吗？此操作不可逆。')) return
    try {
      await api.deleteGatewayMailbox(id)
      loadMailboxes()
      setSelectedMailboxID(null)
      announce('邮箱已销毁')
    } catch {
      announce('销毁失败')
    }
  }

  async function handleQuickRandom() {
    try {
      const mb = await api.createGatewayMailbox({ mode: 'single' })
      loadMailboxes()
      setSelectedMailboxID(mb.id)
      announce(`已创建临时邮箱 ${mb.address}`)
    } catch {
      announce('快速创建邮箱失败，请检查是否已添加域名')
    }
  }

  async function handleRevokeShare(share: PublicShare) {
    await api.deleteGatewayShare(share.id)
    announce(`分享链接 ${share.token_prefix}… 已撤销`)
    loadShares()
  }

  async function handleChangeShareExpiry(share: PublicShare, ttlHours: number) {
    // 0 is the API's "no expiry"; the panel has already confirmed that choice.
    await api.patchGatewayShare(share.id, ttlHours)
    announce(ttlHours > 0 ? '分享有效期已更新' : '分享链接已设为不限期')
    loadShares()
  }

  async function handleRotateShare(share: PublicShare) {
    const res = await api.rotateGatewayShare(share.id)
    loadShares()
    return res.share_url
  }

  async function handleDeleteMessage(id: number) {
    try {
      await api.deleteGatewayMessage(id)
      setSelectedMessage(null)
      loadMessages(activeMailbox?.mailbox.id)
      announce('邮件已删除')
    } catch {
      announce('删除失败')
    }
  }

  const handleSelectMessage = useCallback(async (msg: TempMessage) => {
    setSelectedMessage(msg)
    if (!msg.is_read) {
      setMessages(prev => prev.map(m => (m.id === msg.id ? { ...m, is_read: true } : m)))
      setMailboxes(prev =>
        prev.map(summary => {
          if (summary.mailbox.id === msg.mailbox_id) {
            return {
              ...summary,
              unread_count: Math.max(0, summary.unread_count - 1),
            }
          }
          return summary
        }),
      )
      try {
        await api.patchGatewayMessage(msg.id, true)
      } catch {
        setMessages(prev => prev.map(m => (m.id === msg.id ? { ...m, is_read: false } : m)))
        setMailboxes(prev =>
          prev.map(summary => {
            if (summary.mailbox.id === msg.mailbox_id) {
              return {
                ...summary,
                unread_count: summary.unread_count + 1,
              }
            }
            return summary
          }),
        )
      }
    }
  }, [])

  function showPolicyLog(policy: MailPolicy) {
    setLogModule('policy')
    setLogQuery(policy.name)
    setDebouncedLogQuery(policy.name.trim())
    setActiveTab('logs')
  }

  async function openLoggedMessage(id: number) {
    let message: TempMessage
    try {
      message = await api.gatewayMessage(id)
    } catch (err) {
      announce(err instanceof APIError && err.status === 404 ? '这封邮件已经不在了，可能被删除，也可能随临时邮箱一起到期清理' : `邮件打开失败：${messageOf(err)}`)
      return
    }
    setActiveTab('mailboxes')
    if (message.mailbox_id !== activeMailboxID && mailboxes.some(m => m.mailbox.id === message.mailbox_id)) {
      openAfterSwitch.current = message
      setSelectedMailboxID(message.mailbox_id)
    }
    void handleSelectMessage(message)
  }

  return (
    <div className="flex h-full w-full overflow-hidden text-ink">
      {/* Outer Shell matching host design language */}
      <div className="relative flex h-full min-h-0 w-full flex-col overflow-hidden bg-white md:rounded-shell md:border md:border-white/60 md:shadow-stage lg:gap-2.5 lg:bg-white/55 lg:p-2.5 lg:backdrop-blur-2xl xl:flex-row">
        {/* Navigation Sidebar */}
        <aside className="pane-dark flex shrink-0 flex-wrap items-center overflow-hidden bg-pine text-white xl:w-[220px] xl:flex-col xl:items-stretch 2xl:w-[260px]">
          <div className="min-w-0 flex-1 px-4 py-3 xl:flex-none xl:p-5">
            <div className="flex items-center justify-between">
              <h1 tabIndex={-1} className="font-serif text-base font-bold tracking-tight outline-none 2xl:text-lg">
                TempMail Gateway
              </h1>
              <button
                type="button"
                onClick={flip}
                disabled={flipping}
                className="rounded-lg p-1.5 text-white/70 transition hover:bg-white/10 hover:text-white active:scale-95 disabled:opacity-40"
                title="返回主邮箱 (G)"
                aria-label="返回主邮箱"
              >
                <Layers size={18} />
              </button>
            </div>
            <p className="mt-1 hidden text-xs text-white/50 xl:block">自建临时邮箱与入站网关</p>
          </div>

          {/* Tab Navigation */}
          <nav className="order-last flex w-full gap-1 overflow-x-auto px-3 pb-3 xl:order-none xl:flex-1 xl:flex-col xl:px-4">
            <button
              type="button"
              onClick={() => setActiveTab('mailboxes')}
              className={`flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-2xl px-2 py-2.5 text-xs font-semibold transition xl:w-full xl:gap-2 xl:px-3 ${
                activeTab === 'mailboxes' ? 'bg-white/15 text-white' : 'text-white/60 hover:bg-white/10 hover:text-white'
              }`}
            >
              <Inbox size={16} />
              <span>临时邮箱</span>
            </button>
            <button
              type="button"
              onClick={() => setActiveTab('domains')}
              className={`flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-2xl px-2 py-2.5 text-xs font-semibold transition xl:w-full xl:gap-2 xl:px-3 ${
                activeTab === 'domains' ? 'bg-white/15 text-white' : 'text-white/60 hover:bg-white/10 hover:text-white'
              }`}
            >
              <Globe size={16} />
              <span>域名池</span>
            </button>
            <button
              type="button"
              onClick={() => setActiveTab('policies')}
              className={`flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-2xl px-2 py-2.5 text-xs font-semibold transition xl:w-full xl:gap-2 xl:px-3 ${
                activeTab === 'policies' ? 'bg-white/15 text-white' : 'text-white/60 hover:bg-white/10 hover:text-white'
              }`}
            >
              <Shield size={16} />
              <span>自动化策略</span>
            </button>
            <button
              type="button"
              onClick={() => setActiveTab('logs')}
              className={`flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-2xl px-2 py-2.5 text-xs font-semibold transition xl:w-full xl:gap-2 xl:px-3 ${
                activeTab === 'logs' ? 'bg-white/15 text-white' : 'text-white/60 hover:bg-white/10 hover:text-white'
              }`}
            >
              <ScrollText size={16} />
              <span>系统日志</span>
            </button>
            <button
              type="button"
              onClick={() => setActiveTab('shares')}
              className={`flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-2xl px-2 py-2.5 text-xs font-semibold transition xl:w-full xl:gap-2 xl:px-3 ${
                activeTab === 'shares' ? 'bg-white/15 text-white' : 'text-white/60 hover:bg-white/10 hover:text-white'
              }`}
            >
              <Link2 size={16} />
              <span>公开分享</span>
            </button>
          </nav>

          <div className="p-3 xl:border-t xl:border-white/10 xl:p-4">
            <button
              type="button"
              onClick={handleQuickRandom}
              aria-label="一键随机邮箱"
              className="flex w-full items-center justify-center gap-2 rounded-2xl bg-white/20 px-4 py-2.5 text-xs font-semibold text-white shadow-sm transition hover:bg-white/30 active:scale-95"
            >
              <Sparkles size={14} />
              <span className="hidden sm:inline">一键随机邮箱</span>
            </button>
          </div>
        </aside>

        {/* Tab View Router */}
        {activeTab === 'mailboxes' ? (
          <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden md:flex-row lg:gap-2.5">
            {/* Left Pane: Active & other Mailbox Cards */}
            <section aria-label="临时邮箱卡片" className={`pane-light min-h-0 max-h-[40%] w-full shrink-0 flex-col space-y-4 overflow-y-auto p-4 md:max-h-none md:w-[280px] 2xl:w-[340px] ${selectedMessage ? 'hidden md:flex' : 'flex'}`}>
              <div className="flex items-center justify-between pb-1">
                <span className="text-xs font-bold uppercase tracking-wider text-black/50">当前邮箱</span>
                <button
                  type="button"
                  onClick={() => setShowCreateMailbox(true)}
                  className="inline-flex items-center gap-1 text-xs font-semibold text-pine hover:underline"
                >
                  <Plus size={14} />
                  <span>新建</span>
                </button>
              </div>

              <ConnectionNotice />
              {loadErrors.mailboxes && <LoadError message={loadErrors.mailboxes} onRetry={loadMailboxes} />}

              {activeMailbox ? (
                <>
                  <TempMailboxCard
                    summary={activeMailbox}
                    onExtend={handleExtend}
                    onTogglePin={handleTogglePin}
                    onDelete={handleDeleteMailbox}
                    onShare={id => setShareConfig({ kind: 'temp_mailbox', targetID: id })}
                    onNotice={announce}
                  />

                  <ExpiryBanner
                    remainingSeconds={countdown.remainingSeconds}
                    isPinned={countdown.isPinned}
                    onExtend={() => handleExtend(activeMailbox.mailbox.id)}
                    onNotice={announce}
                  />
                </>
              ) : !loadErrors.mailboxes && (
                <div className="rounded-panel border border-black/10 bg-white p-6 text-center text-xs text-black/40">
                  暂无活动邮箱，点击上方新建
                </div>
              )}

              {/* Other mailboxes list */}
              {mailboxes.length > 1 && (
                <div className="pt-2">
                  <span className="text-[11px] font-bold uppercase tracking-wider text-black/40">其他邮箱</span>
                  <div className="mt-2 space-y-1.5">
                    {mailboxes
                      .filter(m => m.mailbox.id !== activeMailbox?.mailbox.id)
                      .map(m => (
                        <button
                          key={m.mailbox.id}
                          type="button"
                          onClick={() => setSelectedMailboxID(m.mailbox.id)}
                          className="row-lift flex w-full items-center justify-between gap-2 rounded-xl bg-white p-2.5 text-left text-xs shadow-sm"
                        >
                          <span className="truncate font-mono font-medium text-ink">
                            {m.mailbox.address}
                          </span>
                          <span className="shrink-0 text-[11px] text-black/40">
                            {m.message_count} 封
                          </span>
                        </button>
                      ))}
                  </div>
                </div>
              )}
            </section>

            {/* Viewport media queries keep list/reader in one slot below 1536px.
                Keep both mounted so resizing preserves the frame and list state. */}
            <section aria-label="临时邮件列表" className={`pane-light min-h-0 min-w-0 flex-1 flex-col overflow-hidden 2xl:w-[320px] 2xl:flex-none ${selectedMessage ? 'hidden 2xl:flex' : 'flex'}`}>
              <TempMessageList
                messages={messages}
                selected={selectedMessage}
                loading={loading}
                error={loadErrors.messages}
                onRetry={() => loadMessages(activeMailboxID)}
                query={messageQuery}
                onQueryChange={setMessageQuery}
                onRefresh={() => loadMessages(activeMailbox?.mailbox.id)}
                onSelect={handleSelectMessage}
                onLoadMore={messageCursor ? loadMoreMessages : undefined}
                loadingMore={loadingMore}
                onNotice={announce}
              />
            </section>

            {/* Right Pane: Message Reader */}
            <main aria-label="临时邮件详情" className={`pane-light min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-white ${selectedMessage ? 'flex' : 'hidden 2xl:flex'}`}>
              <TempMessageReader
                message={selectedMessage}
                onBack={() => setSelectedMessage(null)}
                onDelete={handleDeleteMessage}
                onShare={id => setShareConfig({ kind: 'temp_message', targetID: id })}
                onNotice={announce}
              />
            </main>
          </div>
        ) : activeTab === 'domains' ? (
          <div className="pane-light flex flex-1 flex-col overflow-hidden">
            <DomainPoolPanel
              domains={domains}
              loading={loading}
              error={loadErrors.domains}
              onRetry={loadDomains}
              onAddDomain={() => setShowAddDomain(true)}
              onCheckDomain={async id => {
                try {
                  await api.checkGatewayDomain(id)
                  loadDomains()
                  announce('已触发域名巡检')
                } catch {
                  announce('巡检失败')
                }
              }}
              onToggleStatus={async (id, currentStatus) => {
                const newStatus = currentStatus === 'disabled' ? 'active' : 'disabled'
                try {
                  await api.patchGatewayDomain(id, { status: newStatus })
                  loadDomains()
                  announce(`域名已${newStatus === 'active' ? '启用' : '停用'}`)
                } catch {
                  announce('操作失败')
                }
              }}
              onDeleteDomain={async id => {
                if (!window.confirm('确定要删除此域名吗？')) return
                try {
                  await api.deleteGatewayDomain(id)
                  loadDomains()
                  announce('域名已删除')
                } catch {
                  announce('删除失败（域名下可能有活跃邮箱）')
                }
              }}
            />
          </div>
        ) : activeTab === 'policies' ? (
          <div className="pane-light flex flex-1 flex-col overflow-hidden">
            <PolicyEditor
              policies={policies}
              messages={messages}
              accounts={accounts}
              loading={loading}
              error={loadErrors.policies}
              onRetry={loadPolicies}
              onSavePolicy={async (input, existing) => {
                if (existing) {
                  await api.patchGatewayPolicy(existing.id, existing.revision, input)
                } else {
                  await api.createGatewayPolicy(input)
                }
                loadPolicies()
                announce('策略已保存')
              }}
              onDeletePolicy={async id => {
                await api.deleteGatewayPolicy(id)
                loadPolicies()
                announce('策略已删除')
              }}
              onTestPolicy={async (pID, mID) => {
                return api.testGatewayPolicy(pID, mID)
              }}
              onShowLog={showPolicyLog}
              onNotice={announce}
            />
          </div>
        ) : activeTab === 'shares' ? (
          <div className="pane-light flex flex-1 flex-col overflow-hidden">
            <SharePanel
              shares={shares}
              mailboxes={mailboxes}
              loading={sharesLoading}
              error={loadErrors.shares}
              onRetry={loadShares}
              onRevoke={handleRevokeShare}
              onChangeExpiry={handleChangeShareExpiry}
              onRotate={handleRotateShare}
              onNotice={announce}
            />
          </div>
        ) : (
          <div className="pane-light flex flex-1 flex-col overflow-hidden">
            <GatewayLogs
              logs={logs}
              loading={loading}
              error={loadErrors.logs}
              onRetry={loadLogs}
              module={logModule}
              query={logQuery}
              onModuleChange={setLogModule}
              onQueryChange={setLogQuery}
              onRefresh={loadLogs}
              onOpenMessage={id => void openLoggedMessage(id)}
            />
          </div>
        )}
      </div>

      {/* Dialog Modals */}
      {showCreateMailbox && (
        <CreateMailboxDialog
          domains={domains}
          onClose={() => setShowCreateMailbox(false)}
          onCreate={async input => {
            const mb = await api.createGatewayMailbox(input)
            loadMailboxes()
            setSelectedMailboxID(mb.id)
            announce(`邮箱 ${mb.address} 已创建`)
          }}
        />
      )}

      {showAddDomain && (
        <AddDomainDialog
          onClose={() => setShowAddDomain(false)}
          onAdd={async input => {
            const dom = await api.createGatewayDomain(input)
            loadDomains()
            return dom
          }}
          onFetchDNS={async id => {
            return api.gatewayDomainDNS(id)
          }}
        />
      )}

      {shareConfig && (
        <ShareDialog
          kind={shareConfig.kind}
          targetID={shareConfig.targetID}
          onClose={() => setShareConfig(null)}
          onCreateShare={async (kind, targetID, ttlHours) => {
            const res = await api.createGatewayShare({ kind, target_id: targetID, ttl_hours: ttlHours })
            return res.share_url
          }}
          onNotice={announce}
        />
      )}

      {/* Floating Toast Notification */}
      {toast && (
        <div
          role="status"
          className="pointer-events-none fixed bottom-6 left-1/2 z-50 -translate-x-1/2 rounded-full bg-pine px-5 py-2.5 text-xs font-semibold text-white shadow-lift-4"
        >
          {toast}
        </div>
      )}
    </div>
  )
}
