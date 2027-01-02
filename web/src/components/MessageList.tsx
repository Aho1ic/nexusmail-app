import { useEffect, useMemo, useRef } from 'react'
import { Archive, Check, CheckCheck, Layers, LoaderCircle, Mail, MailOpen, Menu, Paperclip, RefreshCw, Star, Trash2, X } from 'lucide-react'
import { dateSections } from '../lib/dateSections'
import { displaySender, formatDate } from '../lib/format'
import { accountColor, chipStyle } from '../lib/accountColors'
import { hasConditions, noConditions, type Conditions } from '../lib/conditions'
import { senderEmail, senderLabel } from '../lib/sender'
import type { ListEntry } from '../lib/stack'
import type { Account, Message } from '../types'
import { ChoiceBar, type Choice } from './ChoiceBar'
import { SearchBox, type Person } from './SearchBox'
import { ConnectionNotice, EmptyState } from './shared'
import { providerLabel } from './providers'
import { rowActionChoices, type RowAction } from '../lib/preferences'

export type ListFilter = 'all' | 'unread' | 'starred' | 'attachments'
export type { RowAction }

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
  // Which of them a row offers.
  rowActions?: readonly RowAction[]
  onOpenNav: () => void
  onMarkViewRead: () => void
  onRefresh: () => void
  onQueryChange: (value: string) => void
  onOpen: (message: Message) => void
  onOpenStack: (entry: Extract<ListEntry, { kind: 'stack' }>) => void
  onLoadMore: () => void
  revealID: number | null
  conditions?: Conditions
  onConditionsChange?: (conditions: Conditions) => void
  // The ticked mail, or null while nothing is.
  choice?: Choice | null
  // range: everything from the last one pressed to this one.
  onChoose?: (messages: Message[], range: boolean) => void
}

export function MessageList({ visible, title, entries, accountMap, selected, selectedStackKey, unreadCount, markingRead, loading, error, query, cursor, accountColors, accountTags = {}, filter = 'all', onFilterChange, showStarredFilter = true, canTrash = true, onRowAction, rowActions = rowActionChoices, onOpenNav, onMarkViewRead, onRefresh, onQueryChange, onOpen, onOpenStack, onLoadMore, revealID, conditions = noConditions, onConditionsChange, choice = null, onChoose }: Props) {
  const chosen = useMemo(() => new Set(choice?.messages.map(message => message.id)), [choice])
  const people = useMemo(() => {
    const found = new Map<string, Person>()
    for (const entry of entries) {
      const message = entry.kind === 'message' ? entry.message : entry.latest
      if (message.direction === 'incoming') found.set(senderEmail(message), { label: senderLabel(message), email: senderEmail(message) })
    }
    return Array.from(found.values())
  }, [entries])
  // What a press on a row means: a tick while mail is being ticked or with a modifier held, otherwise the row is opened.
  const press = (messages: Message[], open: () => void) => (event: React.MouseEvent) => {
    if (onChoose && (choice || event.metaKey || event.ctrlKey || event.shiftKey)) onChoose(messages, event.shiftKey)
    else open()
  }
  return <section className={`${visible ? 'flex' : 'hidden'} md:flex pane-light w-full md:w-[390px] shrink-0 flex-col overflow-hidden border-r border-black/5 bg-[#fbfaf6] lg:border-r-0 xl:w-[420px] 2xl:w-[440px]`}>
    <header className="border-b border-black/5 px-5 pb-4 pt-5">
      <div className="flex items-center justify-between gap-3"><button onClick={onOpenNav} aria-label="打开文件夹" className="shrink-0 lg:hidden"><Menu size={21} /></button><div className="min-w-0 flex-1"><p className="truncate text-[10px] font-bold uppercase tracking-[.2em] text-pine/40">{choice ? choice.isAll && choice.hasMore ? `${title ?? ''} · 只选了已列出的` : title : 'Nexus stream'}</p><h1 className="break-words font-serif text-2xl text-balance">{choice ? `已选 ${choice.messages.length} 封` : title}</h1></div>{choice ? <div className="flex h-9 shrink-0 items-center gap-1"><button type="button" onClick={choice.onAll} disabled={choice.isAll} className="h-8 rounded-full bg-black/[.05] px-3.5 text-xs font-semibold text-pine transition hover:bg-black/[.08] disabled:opacity-35">全选</button><button type="button" onClick={choice.onNone} aria-label="不选了" title="不选了（Esc）" className="grid h-8 w-8 place-items-center text-black/45 hover:text-black/80"><X size={17} /></button></div> : <div className="flex shrink-0 gap-1"><button onClick={onMarkViewRead} disabled={markingRead || unreadCount === 0} className="icon-button disabled:opacity-35" title={unreadCount ? `将当前视图的 ${unreadCount} 封未读邮件标记为已读` : '当前视图没有未读邮件'} aria-label="全部已读">{markingRead ? <LoaderCircle size={17} className="animate-spin" /> : <CheckCheck size={17} />}</button><button onClick={onRefresh} className="icon-button" aria-label="刷新"><RefreshCw size={17} className={loading ? 'animate-spin' : ''} /></button></div>}</div>
      <SearchBox query={query} onQueryChange={onQueryChange} conditions={conditions} onConditionsChange={onConditionsChange} people={people} />
      {choice ? <ChoiceBar choice={choice} /> : onFilterChange && <div role="radiogroup" aria-label="筛选" className="mt-3 flex flex-wrap gap-1.5">
        {filters.filter(item => showStarredFilter || item.value !== 'starred').map(item => {
          const label = item.value === 'unread' && unreadCount > 0 ? `未读 ${unreadCount}` : item.label
          return <button key={item.value} type="button" role="radio" aria-checked={filter === item.value} onClick={() => onFilterChange(item.value)} className={`rounded-full px-3 py-1 text-[11px] font-semibold transition ${filter === item.value ? 'bg-pine text-white shadow-lift-1' : 'bg-black/[.04] text-black/50 hover:bg-black/[.07]'}`}>{label}</button>
        })}
      </div>}
    </header>
    <div className="flex-1 overflow-y-auto p-2" aria-busy={loading}>
      <ConnectionNotice className="m-3" />
      {error && <div role="alert" className="m-3 rounded-card bg-red-50 p-3 text-xs text-red-700 shadow-lift-1">{error}</div>}
      {!loading && entries.length === 0 && (filter === 'all' ? <EmptyState searching={query.trim() !== '' || hasConditions(conditions)} /> : <p className="px-6 py-12 text-center text-xs text-black/40">{filter === 'unread' ? '当前范围没有未读邮件。' : filter === 'starred' ? '当前范围没有收藏的邮件。' : '当前范围没有带附件的邮件。'}</p>)}
      {/* Day headers sit between the list items rather than wrapping them, so
          the list stays one flat list of mail for assistive technology. */}
      <div role="list" aria-label="邮件列表">
        {dateSections(entries, entry => entry.kind === 'message' ? entry.message.received_at : entry.latest.received_at).map(section => <div key={section.key} role="presentation">
          <h2 aria-hidden="true" className="px-3 pb-1.5 pt-3 text-[10px] font-bold uppercase tracking-[.18em] text-black/30">{section.title}</h2>
          {section.items.map(entry => entry.kind === 'message'
            ? <div role="listitem" key={`m-${entry.message.id}`} className="group relative"><Ticking onLongPress={onChoose && (() => onChoose([entry.message], false))}><MessageRow message={entry.message} account={accountMap.get(entry.message.account_id)} accountColors={accountColors} tag={(accountTags[String(entry.message.account_id)] ?? '').trim()} active={selected?.id === entry.message.id} revealed={revealID === entry.message.id} chosen={choice ? chosen.has(entry.message.id) : null} onClick={press([entry.message], () => onOpen(entry.message))} /></Ticking>
                {onChoose && <Tick on={chosen.has(entry.message.id)} choosing={choice !== null} label={`${displaySender(entry.message.sender)}：${entry.message.subject || '（无主题）'}`} onClick={range => onChoose([entry.message], range)} />}
                {onRowAction && !choice && <RowActions message={entry.message} shown={rowActions.filter(action => action !== 'trash' || (canTrash && entry.message.direction === 'incoming'))} onAction={action => onRowAction(entry.message, action)} />}</div>
            : <div role="listitem" key={`s-${entry.key}`} className="group relative"><Ticking onLongPress={onChoose && (() => onChoose(entry.messages, false))}><StackRow entry={entry} account={accountMap.get(entry.latest.account_id)} accountColors={accountColors} tag={(accountTags[String(entry.latest.account_id)] ?? '').trim()} active={selectedStackKey === entry.key} chosen={choice ? entry.messages.every(message => chosen.has(message.id)) : null} onClick={press(entry.messages, () => onOpenStack(entry))} /></Ticking>
                {onChoose && <Tick on={entry.messages.every(message => chosen.has(message.id))} choosing={choice !== null} label={`${entry.label} 的 ${entry.messages.length} 封邮件`} onClick={range => onChoose(entry.messages, range)} />}</div>)}
        </div>)}
      </div>
      {cursor && <button disabled={loading} onClick={onLoadMore} className="my-3 w-full rounded-2xl py-3 text-xs font-semibold text-pine/60 transition hover:bg-sage/40">{loading ? '加载中…' : '加载更多'}</button>}
    </div>
  </section>
}

// The circle that ticks a row. It stands over the dot of unread mail, which makes way for it, so nothing moves.
function Tick({ on, choosing, label, onClick }: { on: boolean; choosing: boolean; label: string; onClick: (range: boolean) => void }) {
  return <button type="button" role="checkbox" aria-checked={on} aria-label={`选择 ${label}`} onClick={event => onClick(event.shiftKey)} className={`absolute right-1.5 top-2 z-20 grid h-8 w-8 place-items-center transition-opacity focus-visible:opacity-100 ${choosing ? '' : 'opacity-0 group-focus-within:opacity-100 group-hover:opacity-100 [@media(hover:none)]:hidden'}`}>
    <span className={`grid h-[18px] w-[18px] place-items-center rounded-full ${on ? 'bg-pine text-white' : 'bg-white shadow-[inset_0_0_0_1.5px_rgba(19,32,27,.28)]'}`}>{on && <Check size={12} strokeWidth={3} />}</span>
  </button>
}

// A finger has nothing to hover with: holding it on a row ticks it. The press that ends the hold is not one on the row.
function Ticking({ onLongPress, children }: { onLongPress?: () => void; children: React.ReactNode }) {
  const timer = useRef<number | undefined>(undefined)
  const held = useRef(false)
  const start = useRef({ x: 0, y: 0 })
  const stop = () => window.clearTimeout(timer.current)
  useEffect(() => stop, [])
  return <div
    onPointerDown={event => {
      held.current = false
      start.current = { x: event.clientX, y: event.clientY }
      if (event.pointerType !== 'touch' || !onLongPress) return
      stop()
      timer.current = window.setTimeout(() => { held.current = true; onLongPress() }, 450)
    }}
    onPointerMove={event => { if (Math.abs(event.clientX - start.current.x) + Math.abs(event.clientY - start.current.y) > 8) stop() }}
    onPointerUp={stop} onPointerCancel={stop}
    onClickCapture={event => { if (held.current) { held.current = false; event.stopPropagation(); event.preventDefault() } }}
    onContextMenu={event => { if (held.current) event.preventDefault() }}
    className="[@media(hover:none)]:select-none [-webkit-touch-callout:none]">{children}</div>
}

// The dot of unread mail, in a place as wide as the circle that takes it over.
function UnreadDot({ show, choosing }: { show: boolean; choosing: boolean }) {
  return <span aria-hidden className="-mr-1 grid h-[18px] w-[18px] shrink-0 place-items-center"><span className={`h-2 w-2 rounded-full ${show && !choosing ? 'bg-coral [@media(hover:hover)]:group-focus-within:invisible [@media(hover:hover)]:group-hover:invisible' : 'invisible'}`} /></span>
}

// The Mac's row context menu, as hover actions. They sit beside the row button,
// not inside it — a button cannot hold buttons — and show on hover or when the
// keyboard focus is anywhere in the row.
function RowActions({ message, shown, onAction }: { message: Message; shown: readonly RowAction[]; onAction: (action: RowAction) => void }) {
  if (shown.length === 0) return null
  const button = 'grid h-7 w-7 place-items-center rounded-full text-black/45 transition hover:bg-black/[.06] hover:text-black/80'
  return <div className="pointer-events-none absolute bottom-3 right-3 z-10 flex gap-0.5 rounded-full bg-white/95 p-0.5 opacity-0 shadow-lift-1 transition group-hover:pointer-events-auto group-hover:opacity-100 group-focus-within:pointer-events-auto group-focus-within:opacity-100">
    {shown.includes('read') && <button type="button" className={button} onClick={() => onAction('read')} aria-label={message.is_read ? '标为未读' : '标为已读'} title={message.is_read ? '标为未读' : '标为已读'}>{message.is_read ? <Mail size={14} /> : <MailOpen size={14} />}</button>}
    {shown.includes('star') && <button type="button" className={button} onClick={() => onAction('star')} aria-label={message.is_starred ? '取消收藏' : '收藏'} title={message.is_starred ? '取消收藏' : '收藏'}><Star size={14} className={message.is_starred ? 'fill-amber-400 text-amber-400' : ''} /></button>}
    {shown.includes('archive') && <button type="button" className={button} onClick={() => onAction('archive')} aria-label="归档" title="归档"><Archive size={14} /></button>}
    {shown.includes('trash') && <button type="button" className={button} onClick={() => onAction('trash')} aria-label="移到废纸篓" title="移到废纸篓"><Trash2 size={14} /></button>}
  </div>
}

function TagChip({ tag, color }: { tag: string; color: string }) {
  return <span style={{ color, borderColor: `${color}55` }} className="shrink-0 rounded-full border px-1.5 py-px text-[9px] font-bold">{tag}</span>
}

function StackRow({ entry, account, accountColors, tag, active: opened, chosen, onClick }: { entry: Extract<ListEntry, { kind: 'stack' }>; account?: Account; accountColors?: Record<string, string>; tag?: string; active: boolean; chosen: boolean | null; onClick: (event: React.MouseEvent) => void }) {
  const latest = entry.latest
  const active = chosen ?? opened
  return <div className={`relative mb-2 ${active ? 'is-active' : ''}`}>
    {/* The layered cards sell "stack". When the row is selected the sheet under
        the button must not fight the sage fill — recolour it so the active state
        reads as one solid selected row, not a white card in front of green. */}
    <div aria-hidden className={`absolute inset-x-1 top-1 bottom-0 rounded-card border transition-colors ${active ? 'border-pine/15 bg-sage/70' : entry.unread ? 'border-black/5 bg-white' : 'border-black/5 bg-paper'}`} />
    <button
      onClick={onClick}
      aria-label={`${entry.label} 的 ${entry.messages.length} 封邮件`}
      aria-current={opened ? 'true' : undefined}
      className={`relative z-10 w-full rounded-card p-4 text-left transition-colors ${active ? 'bg-sage shadow-lift-2' : entry.unread ? 'bg-white shadow-lift-1' : 'row-lift bg-[#fbfaf6] hover:bg-white'}`}
    >
      <div className="flex items-start justify-between gap-3">
        <div className="flex min-w-0 items-center gap-2">
          <Layers size={15} className="shrink-0 text-pine/50" />
          <div className={`truncate text-sm ${active || !entry.unread ? 'font-medium text-black/70' : 'font-bold'}`}>{entry.label}</div>
          {tag && <TagChip tag={tag} color={accountColor(entry.latest.account_id, accountColors)} />}
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <time className="text-[10px] text-black/35">{formatDate(latest.received_at)}</time>
          <UnreadDot show={entry.unread > 0 && !active} choosing={chosen !== null} />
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

function MessageRow({ message, account, accountColors, tag, active: opened, chosen, revealed, onClick }: { message: Message; account?: Account; accountColors?: Record<string, string>; tag?: string; active: boolean; chosen: boolean | null; revealed: boolean; onClick: (event: React.MouseEvent) => void }) {
  // While mail is ticked the fill says what is ticked, not what is open.
  const active = chosen ?? opened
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
    <div className="flex items-start justify-between gap-3"><div className="flex min-w-0 items-center gap-1.5"><div className={`truncate text-sm ${!message.is_read ? 'font-bold' : 'font-medium text-black/65'}`}>{displaySender(message.sender)}</div>{tag && <TagChip tag={tag} color={accountColor(message.account_id, accountColors)} />}</div><div className="flex shrink-0 items-center gap-2"><time className="text-[10px] text-black/35">{formatDate(message.received_at)}</time><UnreadDot show={!message.is_read} choosing={chosen !== null} /></div></div>
    {!message.is_read && <span className="sr-only">未读</span>}
    <div className={`mt-1 truncate text-sm ${!message.is_read ? 'font-semibold' : 'text-black/55'}`}>{message.subject || '（无主题）'}</div>
    <p className="mt-1.5 line-clamp-2 text-xs leading-5 text-black/40">{message.snippet || '正文尚未同步'}</p>
    <div className="mt-3 flex items-center justify-between">{account
      ? <span style={chipStyle(accountColor(account.id, accountColors))} className="rounded-full px-2 py-1 text-[9px] font-bold tracking-wide">{account.display_name || providerLabel(account.provider)}</span>
      : <span className="rounded-full bg-black/[.04] px-2 py-1 text-[9px] font-bold tracking-wide text-black/35">Mail</span>}<div className="flex gap-2 text-black/25">{message.has_attachments && <Paperclip size={13} />}{message.is_starred && <Star size={13} className="fill-amber-400 text-amber-400" />}</div></div>
  </button>
}
