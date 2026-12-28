import { useEffect, useRef } from 'react'
import { Archive, CheckCheck, Layers, LoaderCircle, Mail, MailOpen, Menu, Paperclip, RefreshCw, Search, Star, Trash2, X } from 'lucide-react'
import { dateSections } from '../lib/dateSections'
import { displaySender, formatDate } from '../lib/format'
import { accountColor, chipStyle } from '../lib/accountColors'
import type { ListEntry } from '../lib/stack'
import type { Account, Message } from '../types'
import { ConnectionNotice, EmptyState } from './shared'
import { providerLabel } from './providers'

export type ListFilter = 'all' | 'unread' | 'starred' | 'attachments'
export type RowAction = 'read' | 'star' | 'archive' | 'trash'

const filters: { value: ListFilter; label: string }[] = [
  { value: 'all', label: '全部' },
  { value: 'unread', label: '未读' },
  { value: 'starred', label: '收藏' },
  { value: 'attachments', label: '有附件' },
]

type Props = {
  visible: boolean
  title?: string
  entries: ListEntry[]
  accountMap: Map<number, Account>
  selected: Message | null
  selectedStackKey: string | null
  unreadCount: number
  markingRead: boolean
  loading: boolean
  error: string
  query: string
  cursor?: string
  accountColors?: Record<string, string>
  accountTags?: Record<string, string>
  filter?: ListFilter
  onFilterChange?: (filter: ListFilter) => void
  // Inside the favourites view the starred filter is the view itself.
  showStarredFilter?: boolean
  canTrash?: boolean
  onRowAction?: (message: Message, action: RowAction) => void
  onOpenNav: () => void
  onMarkViewRead: () => void
  onRefresh: () => void
  onQueryChange: (value: string) => void
  onOpen: (message: Message) => void
  onOpenStack: (entry: Extract<ListEntry, { kind: 'stack' }>) => void
  onLoadMore: () => void
  revealID: number | null
}

export function MessageList({ visible, title, entries, accountMap, selected, selectedStackKey, unreadCount, markingRead, loading, error, query, cursor, accountColors, accountTags = {}, filter = 'all', onFilterChange, showStarredFilter = true, canTrash = true, onRowAction, onOpenNav, onMarkViewRead, onRefresh, onQueryChange, onOpen, onOpenStack, onLoadMore, revealID }: Props) {
  return <section className={`${visible ? 'flex' : 'hidden'} md:flex pane-light w-full md:w-[390px] shrink-0 flex-col overflow-hidden border-r border-black/5 bg-[#fbfaf6] lg:border-r-0 xl:w-[420px] 2xl:w-[440px]`}>
    <header className="border-b border-black/5 px-5 pb-4 pt-5">
      <div className="flex items-center justify-between gap-3"><button onClick={onOpenNav} aria-label="打开文件夹" className="shrink-0 lg:hidden"><Menu size={21} /></button><div className="min-w-0 flex-1"><p className="text-[10px] font-bold uppercase tracking-[.2em] text-pine/40">Nexus stream</p><h1 className="break-words font-serif text-2xl text-balance">{title}</h1></div><div className="flex shrink-0 gap-1"><button onClick={onMarkViewRead} disabled={markingRead || unreadCount === 0} className="icon-button disabled:opacity-35" title={unreadCount ? `将当前视图的 ${unreadCount} 封未读邮件标记为已读` : '当前视图没有未读邮件'} aria-label="全部已读">{markingRead ? <LoaderCircle size={17} className="animate-spin" /> : <CheckCheck size={17} />}</button><button onClick={onRefresh} className="icon-button" aria-label="刷新"><RefreshCw size={17} className={loading ? 'animate-spin' : ''} /></button></div></div>
      <div className="relative mt-4"><Search className="absolute left-3 top-1/2 -translate-y-1/2 text-black/30" size={16} /><input value={query} onChange={event => onQueryChange(event.target.value)} className="w-full rounded-2xl border border-black/5 bg-white py-2.5 pl-9 pr-8 text-sm shadow-lift-1 outline-none ring-pine/20 transition focus:shadow-lift-2 focus:ring-2" placeholder="搜索主题、发件人或正文…" />{query && <button onClick={() => onQueryChange('')} aria-label="清空搜索" className="absolute right-2.5 top-1/2 -translate-y-1/2 text-black/30"><X size={15} /></button>}</div>
      {onFilterChange && <div role="radiogroup" aria-label="筛选" className="mt-3 flex flex-wrap gap-1.5">
        {filters.filter(item => showStarredFilter || item.value !== 'starred').map(item => {
          const label = item.value === 'unread' && unreadCount > 0 ? `未读 ${unreadCount}` : item.label
          return <button key={item.value} type="button" role="radio" aria-checked={filter === item.value} onClick={() => onFilterChange(item.value)} className={`rounded-full px-3 py-1 text-[11px] font-semibold transition ${filter === item.value ? 'bg-pine text-white shadow-lift-1' : 'bg-black/[.04] text-black/50 hover:bg-black/[.07]'}`}>{label}</button>
        })}
      </div>}
    </header>
    <div className="flex-1 overflow-y-auto p-2" aria-busy={loading}>
      <ConnectionNotice className="m-3" />
      {error && <div role="alert" className="m-3 rounded-card bg-red-50 p-3 text-xs text-red-700 shadow-lift-1">{error}</div>}
      {!loading && entries.length === 0 && (filter === 'all' ? <EmptyState /> : <p className="px-6 py-12 text-center text-xs text-black/40">{filter === 'unread' ? '当前范围没有未读邮件。' : filter === 'starred' ? '当前范围没有收藏的邮件。' : '当前范围没有带附件的邮件。'}</p>)}
      {/* Day headers sit between the list items rather than wrapping them, so
          the list stays one flat list of mail for assistive technology. */}
      <div role="list" aria-label="邮件列表">
        {dateSections(entries, entry => entry.kind === 'message' ? entry.message.received_at : entry.latest.received_at).map(section => <div key={section.key} role="presentation">
          <h2 aria-hidden="true" className="px-3 pb-1.5 pt-3 text-[10px] font-bold uppercase tracking-[.18em] text-black/30">{section.title}</h2>
          {section.items.map(entry => entry.kind === 'message'
            ? <div role="listitem" key={`m-${entry.message.id}`} className="group relative"><MessageRow message={entry.message} account={accountMap.get(entry.message.account_id)} accountColors={accountColors} tag={(accountTags[String(entry.message.account_id)] ?? '').trim()} active={selected?.id === entry.message.id} revealed={revealID === entry.message.id} onClick={() => onOpen(entry.message)} />
                {onRowAction && <RowActions message={entry.message} canTrash={canTrash && entry.message.direction === 'incoming'} onAction={action => onRowAction(entry.message, action)} />}</div>
            : <div role="listitem" key={`s-${entry.key}`}><StackRow entry={entry} account={accountMap.get(entry.latest.account_id)} accountColors={accountColors} tag={(accountTags[String(entry.latest.account_id)] ?? '').trim()} active={selectedStackKey === entry.key} onClick={() => onOpenStack(entry)} /></div>)}
        </div>)}
      </div>
      {cursor && <button disabled={loading} onClick={onLoadMore} className="my-3 w-full rounded-2xl py-3 text-xs font-semibold text-pine/60 transition hover:bg-sage/40">{loading ? '加载中…' : '加载更多'}</button>}
    </div>
  </section>
}

// The Mac's row context menu, as hover actions. They sit beside the row button,
// not inside it — a button cannot hold buttons — and show on hover or when the
// keyboard focus is anywhere in the row.
function RowActions({ message, canTrash, onAction }: { message: Message; canTrash: boolean; onAction: (action: RowAction) => void }) {
  const button = 'grid h-7 w-7 place-items-center rounded-full text-black/45 transition hover:bg-black/[.06] hover:text-black/80'
  return <div className="pointer-events-none absolute bottom-3 right-3 z-10 flex gap-0.5 rounded-full bg-white/95 p-0.5 opacity-0 shadow-lift-1 transition group-hover:pointer-events-auto group-hover:opacity-100 group-focus-within:pointer-events-auto group-focus-within:opacity-100">
    <button type="button" className={button} onClick={() => onAction('read')} aria-label={message.is_read ? '标为未读' : '标为已读'} title={message.is_read ? '标为未读' : '标为已读'}>{message.is_read ? <Mail size={14} /> : <MailOpen size={14} />}</button>
    <button type="button" className={button} onClick={() => onAction('star')} aria-label={message.is_starred ? '取消收藏' : '收藏'} title={message.is_starred ? '取消收藏' : '收藏'}><Star size={14} className={message.is_starred ? 'fill-amber-400 text-amber-400' : ''} /></button>
    <button type="button" className={button} onClick={() => onAction('archive')} aria-label="归档" title="归档"><Archive size={14} /></button>
    {canTrash && <button type="button" className={button} onClick={() => onAction('trash')} aria-label="移到废纸篓" title="移到废纸篓"><Trash2 size={14} /></button>}
  </div>
}

function TagChip({ tag, color }: { tag: string; color: string }) {
  return <span style={{ color, borderColor: `${color}55` }} className="shrink-0 rounded-full border px-1.5 py-px text-[9px] font-bold">{tag}</span>
}

function StackRow({ entry, account, accountColors, tag, active, onClick }: { entry: Extract<ListEntry, { kind: 'stack' }>; account?: Account; accountColors?: Record<string, string>; tag?: string; active: boolean; onClick: () => void }) {
  const latest = entry.latest
  return <div className={`relative mb-2 ${active ? 'is-active' : ''}`}>
    {/* The layered cards sell "stack". When the row is selected the sheet under
        the button must not fight the sage fill — recolour it so the active state
        reads as one solid selected row, not a white card in front of green. */}
    <div aria-hidden className={`absolute inset-x-1 top-1 bottom-0 rounded-card border transition-colors ${active ? 'border-pine/15 bg-sage/70' : entry.unread ? 'border-black/5 bg-white' : 'border-black/5 bg-paper'}`} />
    <button
      onClick={onClick}
      aria-label={`${entry.label} 的 ${entry.messages.length} 封邮件`}
      aria-current={active ? 'true' : undefined}
      className={`relative z-10 w-full rounded-card p-4 text-left transition-colors ${active ? 'bg-sage shadow-lift-2' : entry.unread ? 'bg-white shadow-lift-1' : 'row-lift bg-[#fbfaf6] hover:bg-white'}`}
    >
      <div className="flex items-start justify-between gap-3">
        <div className="flex min-w-0 items-center gap-2">
          <Layers size={15} className="shrink-0 text-pine/50" />
          <div className={`truncate text-sm ${active || !entry.unread ? 'font-medium text-black/70' : 'font-bold'}`}>{entry.label}</div>
          {tag && <TagChip tag={tag} color={accountColor(entry.latest.account_id, accountColors)} />}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <time className="text-[10px] text-black/35">{formatDate(latest.received_at)}</time>
          <span className={`h-2 w-2 rounded-full ${entry.unread && !active ? 'bg-coral' : 'invisible'}`} aria-hidden />
        </div>
      </div>
      {entry.unread > 0 && <span className="sr-only">{entry.unread} 封未读</span>}
      <div className={`mt-1 truncate text-sm ${active ? 'font-medium text-black/75' : 'font-semibold text-black/70'}`}>{entry.messages.length} 封邮件 · {latest.subject || '（无主题）'}</div>
      <p className="mt-1.5 line-clamp-2 text-xs leading-5 text-black/40">{latest.snippet || '正文尚未同步'}</p>
      <div className="mt-3 flex items-center justify-between">
        {account
          ? <span style={chipStyle(accountColor(account.id, accountColors))} className="rounded-full px-2 py-1 text-[9px] font-bold tracking-wide">{account.display_name || providerLabel(account.provider)}</span>
          : <span className="rounded-full bg-black/[.04] px-2 py-1 text-[9px] font-bold tracking-wide text-black/35">Mail</span>}
        <span className={`rounded-full px-2 py-1 text-[9px] font-bold tracking-wide ${active ? 'bg-white/70 text-pine' : 'bg-pine/10 text-pine'}`}>{entry.messages.length}</span>
      </div>
    </button>
  </div>
}

function MessageRow({ message, account, accountColors, tag, active, revealed, onClick }: { message: Message; account?: Account; accountColors?: Record<string, string>; tag?: string; active: boolean; revealed: boolean; onClick: () => void }) {
  const node = useRef<HTMLButtonElement>(null)
  useEffect(() => {
    if (!revealed) return
    const row = node.current
    if (!row) return
    let box: HTMLElement | null = row.parentElement
    while (box) {
      const overflow = getComputedStyle(box).overflowY
      if (overflow === 'auto' || overflow === 'scroll') break
      box = box.parentElement
    }
    if (!box) { row.scrollIntoView?.({ block: 'center', inline: 'nearest' }); return }
    const boxRect = box.getBoundingClientRect()
    const rowRect = row.getBoundingClientRect()
    const centered = box.scrollTop + rowRect.top - boxRect.top - (boxRect.height - rowRect.height) / 2
    box.scrollTop = Math.max(centered, 0)
  }, [revealed])
  return <button ref={node} onClick={onClick} data-revealed={revealed ? '' : undefined} style={{ contentVisibility: 'auto', containIntrinsicSize: '144px' }} className={`group relative mb-1 w-full rounded-card p-4 text-left ${active ? 'bg-sage shadow-lift-2 transition' : !message.is_read ? 'bg-white' : 'row-lift hover:bg-white'} ${revealed ? 'ring-2 ring-coral' : ''}`}>
    <div className="flex items-start justify-between gap-3"><div className="flex min-w-0 items-center gap-1.5"><div className={`truncate text-sm ${!message.is_read ? 'font-bold' : 'font-medium text-black/65'}`}>{displaySender(message.sender)}</div>{tag && <TagChip tag={tag} color={accountColor(message.account_id, accountColors)} />}</div><div className="flex shrink-0 items-center gap-1.5"><time className="text-[10px] text-black/35">{formatDate(message.received_at)}</time><span className={`h-2 w-2 rounded-full ${message.is_read ? 'invisible' : 'bg-coral'}`} aria-hidden /></div></div>
    {!message.is_read && <span className="sr-only">未读</span>}
    <div className={`mt-1 truncate text-sm ${!message.is_read ? 'font-semibold' : 'text-black/55'}`}>{message.subject || '（无主题）'}</div>
    <p className="mt-1.5 line-clamp-2 text-xs leading-5 text-black/40">{message.snippet || '正文尚未同步'}</p>
    <div className="mt-3 flex items-center justify-between">{account
      ? <span style={chipStyle(accountColor(account.id, accountColors))} className="rounded-full px-2 py-1 text-[9px] font-bold tracking-wide">{account.display_name || providerLabel(account.provider)}</span>
      : <span className="rounded-full bg-black/[.04] px-2 py-1 text-[9px] font-bold tracking-wide text-black/35">Mail</span>}<div className="flex gap-2 text-black/25">{message.has_attachments && <Paperclip size={13} />}{message.is_starred && <Star size={13} className="fill-amber-400 text-amber-400" />}</div></div>
  </button>
}
