import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { FlipWorkspace, useFlipChrome } from './components/flip/FlipWorkspace'
import { APIError, api, isAuthenticated, onSessionInvalidated, type LogoutOutcome } from './lib/api'
import { listenForCopyRequests, registerServiceWorker, showOTPNotification } from './lib/notifications'
import { accountTag, loadPreferences, rememberPictures, savePreferences, type Preferences } from './lib/preferences'
import { accountColor } from './lib/accountColors'
import { messageOf } from './lib/format'
import { buildListEntries, resolveStackMode, type ListEntry } from './lib/stack'
import { senderEmail, senderLabel } from './lib/sender'
import { notificationsEnabled, notify, useRealtime } from './hooks/useRealtime'
import { useKeyboard, useListKeys } from './hooks/useKeyboard'
import { useDepartures, type Move, type Settled } from './hooks/useDepartures'
import { applyConditions, noConditions, type Conditions } from './lib/conditions'
import { AccountDialog } from './components/AccountDialog'
import { ChoiceSummary, type Choice } from './components/ChoiceBar'
import { Composer } from './components/Composer'
import { Login } from './components/Login'
import { MailboxNav } from './components/MailboxNav'
import { MessageDetail } from './components/MessageDetail'
import { MessageList } from './components/MessageList'
import { SenderThreadPane } from './components/SenderThreadPane'
import { OutboxDialog } from './components/OutboxDialog'
import { SettingsDialog } from './components/SettingsDialog'
import { UndoCapsule } from './components/UndoCapsule'
import { Welcome } from './components/shared'
import type { Account, Attachment, Draft, EventEnvelope, Mailbox, Message, MessageDetails, MessagePage, MessagePatch } from './types'
import type { ComposeMode } from './lib/compose'
import { forgetHeldCompose, heldCompose } from './lib/heldCompose'
import { forwardedFiles } from './lib/messagehtml'
import type { ListFilter, RowAction } from './components/MessageList'

type Pane = 'nav' | 'list' | 'detail'

const GatewayWorkspace = React.lazy(() => import('./components/gateway/GatewayWorkspace'))

export default function App() {
  const [authenticated, setAuthenticated] = useState(isAuthenticated)
  const [logoutOutcome, setLogoutOutcome] = useState<LogoutOutcome | null>(null)
  useEffect(() => onSessionInvalidated(() => setAuthenticated(false)), [])
  if (!authenticated) return <Login logoutOutcome={logoutOutcome} onAuthenticated={() => { setLogoutOutcome(null); setAuthenticated(true) }} />
  return (
    <FlipWorkspace
      front={<MailboxApp onLogout={outcome => { setLogoutOutcome(outcome); setAuthenticated(false) }} />}
      back={
        <React.Suspense fallback={<div className="h-full w-full bg-paper" />}>
          <GatewayWorkspace />
        </React.Suspense>
      }
    />
  )
}
function MailboxApp({ onLogout }: { onLogout: (outcome: LogoutOutcome) => void }) {
  const [accounts, setAccounts] = useState<Account[]>([])
  const [mailboxes, setMailboxes] = useState<Mailbox[]>([])
  const [selectedAccount, setSelectedAccount] = useState<number | null>(null)
  const [selectedMailbox, setSelectedMailbox] = useState<number | null>(null)
  // The favourites view is a third axis beside account/mailbox: starred mail
  // across every account and folder, so it cannot be expressed as a mailbox scope.
  // Entering it releases the other two, and any scope change releases it.
  const [starredView, setStarredView] = useState(false)
  const [foldersCollapsed, setFoldersCollapsed] = useState(false)
  const [messages, showMessages] = useState<Message[]>([])
  // The list as it is now, which the last render need not have shown yet: two answers can come in before the next one,
  // and the second has to start from what the first left.
  const currentMessages = useRef(messages)
  const setMessages = useCallback((change: Message[] | ((items: Message[]) => Message[])) => {
    currentMessages.current = typeof change === 'function' ? change(currentMessages.current) : change
    showMessages(currentMessages.current)
  }, [])
  const [selected, setSelected] = useState<Message | null>(null)
  // The open message's id as of the last render, for work that settles later.
  const openMessageID = useRef<number | null>(null)
  openMessageID.current = selected?.id ?? null
  const [details, setDetails] = useState<MessageDetails | null>(null)
  const [query, setQuery] = useState('')
  const [debouncedQuery, setDebouncedQuery] = useState('')
  // What a search asks for beside its words. Like the query it narrows whichever view is on screen.
  const [conditions, setConditions] = useState<Conditions>(noConditions)
  const [cursor, setCursor] = useState<string | undefined>()
  const [unreadTotal, setUnreadTotal] = useState(0)
  const [revealID, setRevealID] = useState<number | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [pane, setPane] = useState<Pane>('list')
  const [showAccounts, setShowAccounts] = useState(false)
  // The account being signed in to again, from its card in the settings.
  const [renewing, setRenewing] = useState<Account | null>(null)
  // Mail the last session ended under is opened again.
  const [restored, setRestored] = useState(heldCompose)
  useEffect(forgetHeldCompose, [])
  const [showComposer, setShowComposer] = useState(Boolean(restored))
  const composerShown = useRef(showComposer)
  composerShown.current = showComposer
  const closeComposer = () => { setShowComposer(false); setRestored(null) }
  const [composerDraft, setComposerDraft] = useState<Draft | null>(null)
  // What the composer answers, if anything. Kept apart from `selected`: pressing
  // 写邮件 while a message is open is a new message, not a reply to it.
  const [composeSource, setComposeSource] = useState<{ mode: ComposeMode; message: Message; attachments: Attachment[] } | null>(null)
  // The list filter the Mac offers above its list. It narrows whichever view is
  // on screen, so it is part of viewParams and mark-all-read honours it.
  const [listFilter, setListFilter] = useState<ListFilter>('all')
  const [showOutbox, setShowOutbox] = useState(false)
  const [showSettings, setShowSettings] = useState(false)
  const [preferences, setPreferences] = useState<Preferences>(loadPreferences)
  const [toast, setToast] = useState('')
  const [markingRead, setMarkingRead] = useState(false)
  // Reading-pane fetch failure: the list error banner is the wrong place for
  // "this message could not be loaded", and leaving details null spun forever.
  const [detailError, setDetailError] = useState('')
  const [stackError, setStackError] = useState('')
  // Open sender stack in the reading pane. Null means the pane shows a message
  // (or the welcome card), which is the pre-stack behaviour.
  const [stackFocus, setStackFocus] = useState<{ key: string; label: string; email: string; messages: Message[]; loading: boolean } | null>(null)
  // Optimistic mark-read ids, keyed by the view they were opened in. The PATCH
  // that actually writes the flag first talks IMAP, so any feed load that lands
  // before the local write would otherwise flash the row (and the badge) back to
  // unread. Loads merge these pending ids back to read until the server agrees.
  const pendingReads = useRef(new Map<number, string>())
  const { active, setBlocking } = useFlipChrome()
  // notify() runs from the socket handler outside React, so the live value is
  // mirrored into a module ref instead of being read from state.
  useEffect(() => { notificationsEnabled.current = preferences.desktopNotifications }, [preferences.desktopNotifications])

  // The toast is the only feedback for a copy that was triggered from the
  // notification centre, where nothing else on screen changes.
  const announce = useCallback((text: string) => {
    setToast(text)
    window.setTimeout(() => setToast(current => (current === text ? '' : current)), 2600)
  }, [])

  useEffect(() => {
    void registerServiceWorker()
    // The worker cannot reach the clipboard, so it forwards the code here after
    // the notification button is pressed.
    return listenForCopyRequests(({ code, copied }) => announce(copied ? `已复制验证码 ${code}` : `复制失败，验证码为 ${code}`))
  }, [announce])

  const updatePreferences = useCallback((patch: Partial<Preferences>) => {
    setPreferences(current => { const next = { ...current, ...patch }; savePreferences(next); return next })
  }, [])

  const compose = useCallback((draft: Draft | null = null) => { setRestored(null); setComposerDraft(draft); setComposeSource(null); setShowComposer(true) }, [])

  // One definition of "the current view", shared by the feed and by mark-all-read
  // so the button can never act on a different set than the list shows — including
  // the search term, which hides mail the button must not touch.
  const viewParams = useCallback(() => {
    const params = new URLSearchParams()
    if (starredView) {
      params.set('is_starred', 'true')
    } else {
      if (selectedAccount) params.set('account_id', String(selectedAccount))
      if (selectedMailbox) params.set('mailbox_id', String(selectedMailbox)); else params.set('folder', 'inbox')
    }
    applyListFilter(params, listFilter)
    applyConditions(params, conditions)
    if (debouncedQuery) params.set('query', debouncedQuery)
    return params
  }, [starredView, selectedAccount, selectedMailbox, debouncedQuery, listFilter, conditions])

  // Applies in-flight mark-reads onto a freshly loaded page so switching views,
  // refreshing, or a realtime quiet reload cannot resurrect a row the user already
  // opened. Scoped by view key: a pending id from another mailbox must not lower
  // this view's badge.
  const applyPendingReads = useCallback((page: MessagePage): MessagePage => {
    if (pendingReads.current.size === 0) return page
    const scope = viewParams().toString()
    let forced = 0
    const items = page.items.map(item => {
      if (item.is_read) {
        pendingReads.current.delete(item.id)
        return item
      }
      if (pendingReads.current.get(item.id) !== scope) return item
      forced += 1
      return { ...item, is_read: true }
    })
    return { ...page, items, unread_total: Math.max((page.unread_total ?? 0) - forced, 0) }
  }, [viewParams])

  const loadAccounts = useCallback(async () => {
    try { const result = await api.accounts(); setAccounts(result.items) }
    catch (err) { setError(messageOf(err)) }
  }, [])

  // The account whose folders are on screen. Switching account clears the old
  // folders at once, and a response is kept only while its account is still the
  // one shown: account A's folders arriving after a switch to B would otherwise be
  // listed under B, and choosing one would show an empty feed.
  const mailboxesFor = useRef<number | null>(null)
  const loadMailboxes = useCallback(async (accountID: number | null) => {
    if (mailboxesFor.current !== accountID) { mailboxesFor.current = accountID; setMailboxes([]) }
    if (!accountID) return
    try {
      const items = (await api.mailboxes(accountID)).items
      if (mailboxesFor.current === accountID) setMailboxes(items)
    } catch (err) { if (mailboxesFor.current === accountID) setError(messageOf(err)) }
  }, [])

  // Set by the All Inboxes press, consumed by the next non-append load. A ref, not
  // state: the effect-driven load must see it in the same tick it was set, and a
  // state update would arrive one render too late.
  const pendingReveal = useRef(false)

  // Every load that writes into state carries a generation. The guard exists
  // because the abandoned view's response can arrive after the new one: switching
  // account or mailbox, or opening a second message, leaves the first request in
  // flight, and without this the later-resolving older response wins and renders a
  // view nobody is looking at. Bumped on entry, compared before every write.
  const generation = useRef(0)
  // True once the user has pulled extra pages. A quiet realtime refresh must not
  // collapse a paginated list back to page 1 and lose the loaded history.
  const loadedExtra = useRef(false)
  // The next page has a generation of its own: only a list that starts over voids it. It used to share the one above,
  // and mail arriving while the page was on its way threw the page away.
  const listStart = useRef(0)
  const loadingMore = useRef(false)

  // A refresh of a list that was paged down puts the first page on top of the rows below it. Older mail that came in among those, as
  // when the history of an account is being fetched, is in neither: once the refreshes pause, the rows are read again too.
  const rereadTimer = useRef<number | undefined>(undefined)
  const reread = useCallback(async () => {
    const start = listStart.current, newest = generation.current
    const moved = () => start !== listStart.current || newest !== generation.current
    const deepest = currentMessages.current.at(-1)
    if (loadingMore.current || !deepest) return
    const rows: Message[] = []
    let next: string | undefined
    let covered = false
    try {
      for (let pages = 0; pages < 10 && !covered; pages++) {
        const params = viewParams()
        params.set('limit', '100')
        if (next) params.set('cursor', next)
        const page = applyPendingReads(await api.messages(params))
        if (moved()) return
        rows.push(...page.items)
        next = page.next_cursor
        // The last row of the list may be gone itself.
        covered = !next || page.items.some(item => item.id === deepest.id) || (rows.at(-1)?.received_at ?? 0) < deepest.received_at
      }
    } catch { return } // The list stays as it is; the next refresh tries again.
    // Another page came meanwhile, or is on its way: it belongs below the rows that are there.
    if (loadingMore.current || currentMessages.current.at(-1)?.id !== deepest.id) return
    if (covered) {
      setMessages(rows)
      setCursor(next)
      return
    }
    // Paged down farther than this looks: what is below stays, and the cursor is theirs.
    const there = new Set(rows.map(item => item.id))
    const last = currentMessages.current.reduce((found, item, index) => there.has(item.id) ? index : found, -1)
    setMessages([...rows, ...currentMessages.current.slice(last + 1)])
  }, [viewParams, applyPendingReads, setMessages])
  const rereadSoon = useCallback(() => {
    window.clearTimeout(rereadTimer.current)
    rereadTimer.current = window.setTimeout(() => void reread(), 5000)
  }, [reread])
  useEffect(() => () => window.clearTimeout(rereadTimer.current), [viewParams])

  const loadMessages = useCallback(async (append = false, nextCursor?: string, quiet = false) => {
    const newest = append ? generation.current : ++generation.current
    // A list that starts over: whatever page was on its way belongs to the old one.
    const startOver = () => { listStart.current += 1; loadingMore.current = false }
    if (append) loadingMore.current = true
    else if (!quiet) startOver()
    const start = listStart.current
    const superseded = () => append ? start !== listStart.current : newest !== generation.current
    if (!quiet) setLoading(true)
    setError('')
    const params = viewParams()
    // The reveal load asks for the server's maximum page. The unread mail the badge
    // counts is regularly past row 40 — the reported case sat at row 69 — so a
    // default page could not contain the row it was sent to find.
    const revealing = !append && pendingReveal.current
    pendingReveal.current = false
    params.set('limit', revealing ? '100' : '40')
    if (nextCursor) params.set('cursor', nextCursor)
    try {
      const page = applyPendingReads(await api.messages(params))
      if (superseded()) return
      if (append) {
        loadedExtra.current = true
        setMessages(items => [...items, ...page.items.filter(item => !items.some(existing => existing.id === item.id))])
        setCursor(page.next_cursor)
      } else if (quiet && (loadedExtra.current || loadingMore.current)) {
        // Page 1 goes on top of what load-more already pulled, and the cursor still
        // points past the deepest loaded row - as long as the two meet. More new mail
        // than a page holds leaves a gap between them that neither load-more nor a
        // later refresh would fill, so the list starts over from page 1 then. It also
        // does when page 1 is all there is.
        const pageIDs = new Set(page.items.map(item => item.id))
        const deepest = currentMessages.current.reduce((last, item, index) => pageIDs.has(item.id) ? index : last, -1)
        if (page.next_cursor && deepest >= 0) {
          setMessages([...page.items, ...currentMessages.current.slice(deepest + 1)])
          rereadSoon()
        } else {
          startOver()
          loadedExtra.current = false
          setMessages(page.items)
          setCursor(page.next_cursor)
        }
      } else {
        if (!quiet) loadedExtra.current = false
        setMessages(page.items)
        setCursor(page.next_cursor)
      }
      // A refresh that began after this page was asked for has the newer count.
      if (newest === generation.current) setUnreadTotal(page.unread_total ?? 0)
      if (revealing) {
        // Same predicate as the badge's server-side count, so the row picked here is
        // one the badge is actually counting.
        const target = page.items.find(item => !item.is_read && item.direction === 'incoming')
        setRevealID(target?.id ?? null)
        if (!target && (page.unread_total ?? 0) > 0) announce('未读邮件不在最近 100 封内，可继续向下加载')
      }
    } catch (err) { if (!superseded()) setError(messageOf(err)) }
    // The spinner belongs to the newest load, so a superseded one must leave it up, and so must a refresh that ends
    // while the next page is still on its way.
    finally {
      if (append && !superseded()) loadingMore.current = false
      if (!superseded() && !loadingMore.current) setLoading(false)
    }
  }, [viewParams, announce, applyPendingReads, setMessages, rereadSoon])

  useEffect(() => { loadAccounts() }, [loadAccounts])
  // A stack belongs to one view. Leaving it must not keep the previous sender's
  // list on the reading pane under a different folder title.
  useEffect(() => { setStackFocus(null); setSelected(null); setDetails(null) }, [starredView, selectedAccount, selectedMailbox])
  // Keep an open sender stack in step with the feed: a quiet refresh or a
  // mark-read elsewhere must not leave a stale snapshot of read flags or hide
  // mail that just arrived from that sender in the loaded page.
  useEffect(() => {
    setStackFocus(current => {
      if (!current) return current
      const byID = new Map(messages.map(item => [item.id, item]))
      const extra = messages.filter(item => senderEmail(item) === current.email && !current.messages.some(row => row.id === item.id))
      const updated = current.messages.map(item => byID.get(item.id) ?? item)
      const next = extra.length > 0 ? [...updated, ...extra].sort((a, b) => b.received_at - a.received_at) : updated
      if (next.length === current.messages.length && next.every((item, index) => item.is_read === current.messages[index].is_read && item.id === current.messages[index].id)) {
        return current
      }
      return { ...current, messages: next }
    })
  }, [messages])
  // Only the folder list is loaded here. Clearing the selected mailbox belongs to
  // the two handlers that change the account, which do it in the same render — an
  // effect would clear it one render late and spend a feed request on a mailbox the
  // new account cannot see.
  useEffect(() => { loadMailboxes(selectedAccount) }, [selectedAccount, loadMailboxes])
  useEffect(() => { const timer = window.setTimeout(() => setDebouncedQuery(query.trim()), 250); return () => clearTimeout(timer) }, [query])
  useEffect(() => { loadMessages() }, [loadMessages])

  const refresh = useCallback(() => { loadAccounts(); loadMailboxes(selectedAccount); loadMessages() }, [loadAccounts, loadMailboxes, loadMessages, selectedAccount])
  // The newest refresh, for work that settles after the user may have moved on: a
  // closure's own refresh still targets the view it was created in.
  const latestRefresh = useRef(refresh)
  useEffect(() => { latestRefresh.current = refresh }, [refresh])
  // Realtime arrivals only need the message list — account list and mailbox
  // structure do not change on NEW_EMAIL / MESSAGE_UPDATED, so calling them
  // here only adds an extra REST round-trip to the hot path.
  const refreshQuietly = useCallback(() => { loadMessages(false, undefined, true) }, [loadMessages])

  // Keyed by message and code, not by message alone: the arrival pass only sees
  // the subject, so a later body pass may carry a better code that should still
  // reach the user, while a repeat of the same code must not notify twice.
  const notifiedCodes = useRef(new Set<string>())
  // Keep the set from growing for a long-lived tab: codes older than an hour
  // can safely notify again if the same OTP arrives twice after a reconnect.
  useEffect(() => {
    const timer = window.setInterval(() => {
      if (notifiedCodes.current.size > 64) notifiedCodes.current.clear()
    }, 60 * 60 * 1000)
    return () => window.clearInterval(timer)
  }, [])
  // The feed refresh cannot reach the open message: MessageDetail renders the
  // snapshot taken when it was opened, so a body that arrives afterwards left the
  // pane on "will refresh automatically" until the message was reopened. Only an
  // event naming this message re-fetches — the body-prefetch backlog emits these
  // in bursts, and the rest of them concern mail that is not on screen.
  const selectedID = selected?.id
  // Counted separately from the feed: a quiet feed refresh must not discard the
  // details of the message still on screen, and opening another message must
  // discard the previous one's details.
  const detailGeneration = useRef(0)
  const refreshOpenMessage = useCallback(async (messageID: number) => {
    if (messageID !== selectedID) return
    const current = detailGeneration.current
    try {
      const loaded = await api.message(messageID)
      // Same reason as the feed guard: this response can land after the user has
      // already opened something else.
      if (current === detailGeneration.current) { setDetails(loaded); setDetailError('') }
    } catch { /* the next event or a reopen retries */ }
  }, [selectedID])

  const handleEvent = useCallback((payload: EventEnvelope) => {
    const updatedID = typeof payload.data?.message_id === 'number' ? payload.data.message_id : 0
    if (payload.type === 'MESSAGE_UPDATED' && updatedID) void refreshOpenMessage(updatedID)
    // The account list is the only carrier of status and last_error, so the
    // connection dot, the sync-failure banner and the settings lines cannot move
    // without re-reading it. refreshQuietly deliberately skips it, which left the
    // one event that exists to report a status change unable to show one. Kept off
    // the NEW_EMAIL hot path by keying on this type alone.
    if (payload.type === 'ACCOUNT_STATUS') void loadAccounts()
    // A folder deleted or renamed at the provider: out of the sidebar, and off the screen if it is the open one.
    if (payload.type === 'MESSAGE_UPDATED' && payload.data?.mailbox_removed === true) {
      setSelectedMailbox(current => current === payload.data.mailbox_id ? null : current)
      void loadMailboxes(selectedAccount)
    }
    const code = typeof payload.data?.otp_code === 'string' ? payload.data.otp_code : ''
    // The code notification replaces the generic notice rather than adding to it,
    // so switching only the code notification off has to fall back to the generic
    // one instead of leaving the arrival silent.
    if (code && preferences.desktopNotifications && preferences.verificationCodeNotifications) {
      const key = `${updatedID}:${code}`
      if (notifiedCodes.current.has(key)) return
      notifiedCodes.current.add(key)
      const subject = typeof payload.data?.otp_subject === 'string' ? payload.data.otp_subject : ''
      void showOTPNotification(code, subject, updatedID)
      return
    }
    if (payload.type === 'NEW_EMAIL') notify()
  }, [loadAccounts, loadMailboxes, preferences.desktopNotifications, preferences.verificationCodeNotifications, refreshOpenMessage, selectedAccount])
  // The body-ready event of a message opened before the socket dropped may have been
  // missed, and nothing else reaches the reading pane (2026-12-01 R29).
  const openBodyReady = details?.message.body_state === 'ready'
  const resync = useCallback(() => {
    void loadAccounts()
    if (selectedID && !openBodyReady) void refreshOpenMessage(selectedID)
  }, [loadAccounts, openBodyReady, refreshOpenMessage, selectedID])
  // Answered means by the server itself: a proxy in front of a server that is down says 502.
  // A 401 has already ended the session in the transport by the time it is caught here.
  const checkSession = useCallback(async () => {
    try { setAccounts((await api.accounts()).items); return true }
    catch (err) { return err instanceof APIError && err.status < 500 }
  }, [])
  useRealtime(refreshQuietly, handleEvent, resync, checkSession)

  // --- mail that leaves the list, and mail that is ticked ---
  const afterDeparture = (result: Settled) => {
    if (result.done.size > 0) {
      const gone = currentMessages.current.filter(message => result.done.has(message.id) && !message.is_read && message.direction === 'incoming').length
      const stays = (message: Message) => !result.done.has(message.id)
      setMessages(items => items.filter(stays))
      setStackFocus(current => current && { ...current, messages: current.messages.filter(stays) })
      setUnreadTotal(total => Math.max(total - gone, 0))
      // A list asked for before the mail was gone may still be on its way, with the mail in it. This one takes its place.
      latestQuietRefresh.current()
    }
    if (result.failed.size > 0 && result.code !== 'authentication_required' && result.code !== 'unauthorized') {
      const why = result.code === 'provider_unavailable' ? '邮箱暂时连不上' : result.code === 'unreachable' ? '和服务器的连接断开了' : result.code === 'not_found' ? '邮箱里已经没有了' : '邮箱没有接受'
      announce(`${result.failed.size} 封没能${result.verb}，已放回列表：${why}`)
    }
  }
  const departures = useDepartures(afterDeparture)
  const latestQuietRefresh = useRef(refreshQuietly)
  useEffect(() => { latestQuietRefresh.current = refreshQuietly }, [refreshQuietly])
  // The list as it is shown: without the mail that is on its way out.
  const shown = useMemo(() => departures.hidden.size > 0 ? messages.filter(message => !departures.hidden.has(message.id)) : messages, [messages, departures.hidden])
  const accountMap = useMemo(() => new Map(accounts.map(account => [account.id, account])), [accounts])
  const ownAddresses = useMemo(() => accounts.map(account => account.email), [accounts])
  // The open folder's role decides which moves make sense: trashing from the trash
  // would be a no-op the list could not show.
  const currentRole = !starredView && selectedMailbox ? mailboxes.find(box => box.id === selectedMailbox)?.role ?? '' : ''
  const stackMode = resolveStackMode(preferences.stackBySender, preferences.stackConsecutive)
  const listEntries = useMemo(() => buildListEntries(shown, stackMode), [shown, stackMode])
  // Ticks belong to the view they were made in. Another folder, filter or search has none, and nobody has to clear them.
  const view = viewParams().toString()
  const [chosen, setChosen] = useState<Chosen>(none)
  const anchor = useRef<number | null>(null)
  const chosenMessages = useMemo(() => chosen.view === view ? shown.filter(message => chosen.ids.has(message.id)) : [], [chosen, view, shown])
  function choose(targets: Message[], range: boolean) {
    const order = listEntries.flatMap(entry => entry.kind === 'message' ? [entry.message] : entry.messages)
    const ids = new Set(chosenMessages.map(message => message.id))
    const from = range ? order.findIndex(message => message.id === (anchor.current ?? selected?.id)) : -1
    const to = order.findIndex(message => message.id === targets[targets.length - 1].id)
    if (from >= 0 && to >= 0) order.slice(Math.min(from, to), Math.max(from, to) + 1).concat(targets).forEach(message => ids.add(message.id))
    else if (targets.every(message => ids.has(message.id))) targets.forEach(message => ids.delete(message.id))
    else targets.forEach(message => ids.add(message.id))
    anchor.current = targets[0].id
    setChosen({ view, ids })
  }

  const choice: Choice | null = chosenMessages.length === 0 ? null : {
    messages: chosenMessages,
    isAll: chosenMessages.length === shown.length,
    hasMore: cursor !== undefined,
    canArchive: currentRole !== 'archive',
    canTrash: currentRole !== 'trash',
    currentMailboxID: starredView ? null : selectedMailbox,
    onAll: () => setChosen({ view, ids: new Set(shown.map(message => message.id)) }),
    onNone: () => setChosen(none),
    onArchive: () => archive(chosenMessages),
    onMove: box => moveTo(chosenMessages, box),
    onRead: read => { void markChosen(chosenMessages, read) },
    onTrash: () => trash(chosenMessages),
  }

  async function markViewRead() {
    setMarkingRead(true)
    try {
      const result = await api.markAllRead(viewParams())
      // A full refresh, not a local map: the unread badges are derived from the
      // loaded page, so a partial update would leave stale counts behind. The pass
      // talks IMAP for every account in the view and can outlast a view switch, so
      // it is the view on screen now that is reloaded. This closure's refresh would
      // reload the abandoned view, and its newer generation would then beat the
      // current view's load and paint the old mail under the new title.
      latestRefresh.current()
      if (result.updated === 0) announce('当前视图没有未读邮件')
      else if (result.partial) announce(`已标记 ${result.updated} 封，部分账户同步失败`)
      else if (result.capped) announce(`已标记 ${result.updated} 封，仍有未读邮件，可再次点击`)
      else announce(`已标记 ${result.updated} 封为已读`)
    } catch (err) { setError(messageOf(err)) } finally { setMarkingRead(false) }
  }

  async function openMessage(message: Message) {
    // The highlight has served its purpose once the row is opened; leaving it on
    // would keep ringing a row the user is already reading.
    setStackFocus(null)
    setStackError('')
    setDetailError('')
    setSelected(message); setPane('detail'); setDetails(null); setRevealID(null)
    if (!message.is_read) {
      const scope = viewParams().toString()
      pendingReads.current.set(message.id, scope)
      setMessages(items => items.map(item => item.id === message.id ? { ...item, is_read: true } : item))
      // The badge tracks the server total, so opening a message has to draw it down
      // here as well; otherwise the count only moves on the next feed load.
      setUnreadTotal(total => Math.max(total - 1, 0))
      // The failure is rolled back rather than swallowed. The row is drawn read
      // before the server has agreed, so a discarded error left the UI claiming
      // read while the message was still unread everywhere else — and the user only
      // found out on the next feed load, which is what "it went unread again after
      // refreshing" looks like. Undoing it puts the truth back on screen at once.
      api.patchMessage(message.id, { is_read: true }).catch(err => {
        pendingReads.current.delete(message.id)
        setMessages(items => items.map(item => item.id === message.id ? { ...item, is_read: false } : item))
        setUnreadTotal(total => total + 1)
        // A 401 is not a mark-read failure. The session lapsed, the transport has
        // already cleared it and the app is on its way to the login screen, so
        // blaming this action - in the server's own English, at that - described the
        // wrong problem to the one user who cannot act on it.
        if (err instanceof APIError && err.status === 401) return
        announce(`标记已读失败：${messageOf(err)}`)
      })
    }
    const current = ++detailGeneration.current
    try {
      const loaded = await api.message(message.id)
      // Clicking A then B resolves last-response-wins without this: A's response can
      // land after B's and would render A's subject, sender and body under B's
      // highlighted row.
      if (current !== detailGeneration.current) return
      setDetails(loaded)
      setDetailError('')
    } catch (err) {
      if (current !== detailGeneration.current) return
      setDetailError(messageOf(err))
    }
  }

  // One PATCH on one message, from the reading pane, a list row or a shortcut.
  // The message a change is for is fixed when the button is pressed; a response
  // that lands after another message was opened updates the list and nothing else.
  // The provider answers first, so nothing changes on screen until it agreed.
  async function mutate(target: Message, patch: Pick<MessagePatch, 'is_read' | 'is_starred'>, notice?: string) {
    try {
      const updated = await api.patchMessage(target.id, patch)
      if (patch.is_read === false) pendingReads.current.delete(target.id)
      if (patch.is_read !== undefined && patch.is_read !== target.is_read && target.direction === 'incoming') {
        setUnreadTotal(total => Math.max(total + (patch.is_read ? -1 : 1), 0))
      }
      replaceRows([updated])
      if (openMessageID.current === target.id) {
        setSelected(updated)
        setDetails(current => current && current.message.id === updated.id ? { ...current, message: { ...current.message, ...updated } } : current)
      }
      if (notice) announce(notice)
    } catch (err) {
      if (err instanceof APIError && err.status === 401) return
      setError(messageOf(err))
    }
  }
  const mutateMessage = (patch: Parameters<typeof mutate>[1], notice?: string) => { if (selected) void mutate(selected, patch, notice) }

  function replaceRows(rows: Message[]) {
    const byID = new Map(rows.map(row => [row.id, row]))
    const replaced = (items: Message[]) => items.map(item => byID.get(item.id) ?? item)
    setMessages(replaced)
    setStackFocus(current => current && { ...current, messages: replaced(current.messages) })
  }

  // Mail leaves the list at once and the provider is told a little later, so that it can be taken back (useDepartures).
  // said takes the count behind it when there are several: "已归档", "已归档 3 封".
  function depart(targets: Message[], move: Move, said: (count: string) => string, verb: string) {
    // A local copy of sent mail has nothing at the provider to move; archiving it is noted here alone.
    const going = move.archive ? targets : targets.filter(message => message.direction === 'incoming')
    if (going.length === 0) { announce('这是存在本机的已发送副本，只能归档'); return }
    departures.leave(going, move, said(going.length > 1 ? ` ${going.length} 封` : ''), verb)
    setChosen(none)
    if (openMessageID.current !== null && going.some(message => message.id === openMessageID.current)) {
      setSelected(null); setDetails(null); setStackFocus(null); setPane('list')
    }
  }
  const archive = (targets: Message[]) => depart(targets, { archive: true }, count => `已归档${count}`, '归档')
  const trash = (targets: Message[]) => depart(targets, { trash: true }, count => count ? `已把${count}移到废纸篓` : '已移到废纸篓', '删除')
  const junk = (targets: Message[]) => depart(targets, { junk: true }, count => count ? `已把${count}移到垃圾邮件` : '已移到垃圾邮件', '移到垃圾邮件')
  const moveTo = (targets: Message[], box: Mailbox) => {
    const name = `「${box.display_name || box.remote_name}」`
    depart(targets, { mailbox_id: box.id }, count => count ? `已把${count}移到${name}` : `已移到${name}`, '移动')
  }

  function rowAction(target: Message, action: RowAction) {
    if (action === 'read') void mutate(target, { is_read: !target.is_read })
    else if (action === 'star') void mutate(target, { is_starred: !target.is_starred })
    else if (action === 'archive') archive([target])
    else trash([target])
  }

  // One request for an account's mail, like a departure; the rows change once the provider agreed.
  async function markChosen(targets: Message[], read: boolean) {
    setChosen(none)
    const going = targets.filter(message => message.is_read !== read)
    const accountsOf = new Map<number, number[]>()
    for (const message of going) accountsOf.set(message.account_id, [...accountsOf.get(message.account_id) ?? [], message.id])
    const done = new Set<number>()
    let problem = ''
    await Promise.all(Array.from(accountsOf.values(), async ids => {
      try { (await api.patchMessages(ids, { is_read: read })).done.forEach(id => done.add(id)) }
      catch (err) { if (!(err instanceof APIError && err.status === 401)) problem = messageOf(err) }
    }))
    const changed = going.filter(message => done.has(message.id))
    if (!read) changed.forEach(message => pendingReads.current.delete(message.id))
    replaceRows(changed.map(message => ({ ...message, is_read: read })))
    const counted = changed.filter(message => message.direction === 'incoming').length
    setUnreadTotal(total => Math.max(total + (read ? -counted : counted), 0))
    if (openMessageID.current !== null && done.has(openMessageID.current)) setSelected(current => current && { ...current, is_read: read })
    if (changed.length < going.length) announce(`${going.length - changed.length} 封没能标记${problem ? `：${problem}` : ''}`)
    else announce(`已把 ${changed.length} 封标为${read ? '已读' : '未读'}`)
  }

  // Reply, reply all and forward start from the loaded detail when there is one:
  // it carries the body to quote and the attachments a forward re-attaches, which
  // the feed row does not.
  // Without the detail a reply quotes the snippet. A forward waits for it: the row
  // does not say which files there are, and one sent without them looks complete.
  async function answer(mode: ComposeMode) {
    if (!selected) return
    let loaded = details && details.message.id === selected.id ? details : null
    if (mode === 'forward' && loaded?.message.body_state !== 'ready') {
      announce('正在取回原邮件…')
      try { loaded = await api.message(selected.id) } catch (err) {
        if (err instanceof APIError && err.status === 401) return
        announce(`原邮件没能取回，暂时不能转发：${messageOf(err)}`)
        return
      }
      // Another mail is open by now, or something else is being written.
      if (openMessageID.current !== selected.id || composerShown.current) return
      if (loaded.message.body_state !== 'ready') { announce('原邮件的正文和附件还没有取到，请稍后再转发'); return }
    }
    setComposerDraft(null)
    // Only what the row lacks is taken from the detail; the row stays the source of
    // the subject and addresses the list shows.
    const message = loaded ? { ...selected, body_text: loaded.message.body_text ?? selected.body_text, reply_to: loaded.message.reply_to ?? selected.reply_to } : selected
    setComposeSource({ mode, message, attachments: mode === 'forward' ? forwardedFiles(loaded?.message.body_html, loaded?.attachments ?? []) : [] })
    setShowComposer(true)
  }

  // Optimistically mark a batch of unread mail read, scoped so a later load
  // cannot resurrect it, and PATCH each id. Shared by openMessage and the
  // consecutive-stack path.
  function markReadIDs(ids: number[], source?: Message[]) {
    if (ids.length === 0) return
    const scope = viewParams().toString()
    const idSet = new Set(ids)
    for (const id of ids) pendingReads.current.set(id, scope)
    setMessages(items => items.map(item => idSet.has(item.id) ? { ...item, is_read: true } : item))
    if (source) {
      setStackFocus(current => current && source.some(row => idSet.has(row.id))
        ? { ...current, messages: current.messages.map(item => idSet.has(item.id) ? { ...item, is_read: true } : item) }
        : current)
    }
    setUnreadTotal(total => Math.max(total - ids.length, 0))
    for (const id of ids) {
      api.patchMessage(id, { is_read: true }).catch(() => {
        pendingReads.current.delete(id)
        setMessages(items => items.map(row => row.id === id ? { ...row, is_read: false } : row))
        setUnreadTotal(total => total + 1)
      })
    }
  }

  // Opening a stack replaces the reading pane with that sender's mail list. The
  // consecutive mode also marks the stack read: the user has acknowledged the
  // batch by choosing to look at it, which is what the advanced setting promises.
  async function openStack(entry: Extract<ListEntry, { kind: 'stack' }>) {
    setSelected(null)
    setDetails(null)
    setDetailError('')
    setStackError('')
    setPane('detail')
    setStackFocus({ key: entry.key, label: entry.label, email: entry.email, messages: entry.messages, loading: true })
    if (stackMode === 'consecutive') {
      markReadIDs(entry.messages.filter(item => !item.is_read).map(item => item.id), entry.messages)
    }
    try {
      const params = new URLSearchParams()
      params.set('sender', entry.email)
      params.set('limit', '100')
      if (selectedAccount) params.set('account_id', String(selectedAccount))
      if (starredView) params.set('is_starred', 'true')
      else if (selectedMailbox) params.set('mailbox_id', String(selectedMailbox))
      else params.set('folder', 'inbox')
      applyListFilter(params, listFilter)
      applyConditions(params, { period: conditions.period })
      const page = await api.messages(params)
      const merged = applyPendingReads(page).items
      setStackFocus(current => current && current.key === entry.key
        ? { ...current, messages: merged, loading: false }
        : current)
      // The server page can hold unread mail past the loaded feed subset. The
      // consecutive promise is "opening the stack marks it read", so finish the
      // job for those ids too.
      if (stackMode === 'consecutive') {
        markReadIDs(merged.filter(item => !item.is_read).map(item => item.id), merged)
      }
    } catch (err) {
      // The already-shown local subset stays: a failed expand must not blank the pane.
      setStackError(messageOf(err))
      setStackFocus(current => current && current.key === entry.key ? { ...current, loading: false } : current)
    }
  }

  // The shortcuts are bound to window and every dialog renders as a sibling of the
  // still-mounted mailbox, so without this 'e' archived the message behind an open
  // dialog — destructive, and not undoable from this UI — and 'c' mounted a second
  // composer over the first.
  const dialogOpen = showAccounts || renewing !== null || showComposer || showOutbox || showSettings
  useEffect(() => { setBlocking(dialogOpen) }, [dialogOpen, setBlocking])
  const keyActions = {
    reply: () => answer('reply'),
    replyAll: () => answer('replyAll'),
    forward: () => answer('forward'),
    trash: () => { if (selected && selected.direction === 'incoming' && currentRole !== 'trash') trash([selected]) },
    toggleRead: () => { if (selected) mutateMessage({ is_read: !selected.is_read }) },
    toggleStar: () => { if (selected) mutateMessage({ is_starred: !selected.is_starred }) },
  }
  useKeyboard(active && preferences.keyboardShortcuts && !choice, dialogOpen, shown, selected, openMessage, () => compose(), () => { if (selected) archive([selected]) }, keyActions)
  useListKeys(active && !dialogOpen, {
    undo: departures.undo,
    chooseAll: shown.length > 0 ? () => setChosen({ view, ids: new Set(shown.map(message => message.id)) }) : undefined,
    chooseNone: choice ? () => setChosen(none) : undefined,
  })

  // The local session ends either way. Swallowing the failure rather than letting
  // `finally` re-throw keeps a rejected DELETE from escaping the click handler as
  // an unhandled rejection, which is all the caller would ever see of it.
  // api.logout never leaves this browser signed in; it reports whether the server
  // revoked the session too, which the login screen then says.
  // What is still held back is sent first: nobody would be left to send it. The server goes on without us, so a slow
  // provider keeps nobody from signing out.
  async function logout() {
    await Promise.race([departures.flush(), new Promise(resolve => window.setTimeout(resolve, 3000))])
    onLogout(await api.logout())
  }

  // The deleted account may be the one on screen, and its mailboxes and mail went
  // with it. Releasing the scope is enough to reload both: the folder effect and the
  // feed effect already key off it. refresh() cannot be used here — it would read
  // the pre-update selectedAccount and spend a folder request on an account the
  // server has just forgotten.
  function forgetAccount(id: number) {
    loadAccounts()
    if (selectedAccount !== id) { loadMessages(); return }
    setSelectedAccount(null); setSelectedMailbox(null); setSelected(null); setDetails(null); setPane('list')
  }
  // The server counts the whole view; the loaded page only holds 40 rows, so
  // counting locally reported "0 unread" on any view whose unread mail sits past
  // the first page and left mark-all-read disabled with work still to do. The page
  // count is the floor for the case where a local read has not been counted yet.
  // Mail that is leaving is not counted any more, though the server still counts it.
  const unreadCount = useMemo(() => {
    const leaving = messages.filter(item => departures.hidden.has(item.id) && !item.is_read && item.direction === 'incoming').length
    return Math.max(unreadTotal - leaving, shown.filter(item => !item.is_read).length)
  }, [unreadTotal, messages, shown, departures.hidden])
  const listTitle = starredView
    ? '收藏夹'
    : selectedMailbox
      ? mailboxes.find(box => box.id === selectedMailbox)?.display_name
      : selectedAccount ? accountMap.get(selectedAccount)?.display_name || accountMap.get(selectedAccount)?.email : 'All Inboxes'

  // Pressing All Inboxes when the badge shows unread mail is a request to be taken
  // to that mail, not just to the top of the list. Leaving another view changes
  // viewParams and the existing effect issues the load, so the flag alone redirects
  // it; standing on All Inboxes already changes nothing, so the load is explicit.
  function selectAll() {
    const already = !starredView && selectedAccount === null && selectedMailbox === null
    setStarredView(false)
    setSelectedAccount(null)
    setSelectedMailbox(null)
    setPane('list')
    if (already && unreadCount === 0) return
    pendingReveal.current = true
    if (already) void loadMessages()
  }

  // The favourites view holds every starred message of every account, newest
  // first — the feed's own order — so the press only has to switch the view axis.
  // Standing on it already changes nothing, and re-pressing must not spend a load.
  function selectStarred() {
    if (starredView) return
    setStarredView(true)
    setSelectedAccount(null)
    setSelectedMailbox(null)
    setPane('list')
  }

  // Pressing the account row toggles its folder tree. The collapse branch is only
  // reachable once the row already stands for the current view — account selected,
  // no folder under it — so the first press out of a folder still does what it always
  // did and releases the mailbox scope. Collapsing leaves the scope alone: it hides
  // the folder list, it does not change which mail is listed, so no feed request.
  // The pane is left alone too, or on a narrow screen the collapse would be hidden
  // behind the feed the moment it happened.
  function selectAccount(id: number) {
    if (!starredView && selectedAccount === id && !selectedMailbox) { setFoldersCollapsed(current => !current); return }
    setStarredView(false)
    setSelectedAccount(id)
    setSelectedMailbox(null)
    setFoldersCollapsed(false)
    setPane('list')
  }

  // Three stacked layers: the lit stage, the frosted shell floating on it, and the
  // panes floating inside the shell. The orbs sit behind the shell and are decorative
  // only — they are hidden below md, where the shell is full-bleed and no gutter shows.
  // The gutter is deliberately thin and does not grow with the viewport: it exists
  // only to give the shell's radius and shadow somewhere to land. At 8px the shell is
  // within 0.5% of the full viewport, and dropping to 0 would buy that back at the
  // cost of clipping the shadow against the screen edge.
  return <div className="relative h-full w-full overflow-hidden text-ink">
    {/* No width cap: the shell fills the viewport. The old 1680px cap was the real
        source of the empty margin — on a 2560px screen it left 440px unused on each
        side, against 36px from the padding. (Written without the bracket syntax on
        purpose: Tailwind scans comments too, and spelling the class out here made it
        emit the dead rule this change removes.) Wide screens are safe because the
        reading pane caps its own measure — see the h1 and the prose block there — so
        the extra width becomes margin around the article rather than 200-character
        lines.
        The frosted frame is only visible in the padding that starts at lg — at md the
        panes cover the shell edge to edge, so the blur is composited there for
        nothing. Hence the glass is an lg treatment and md stays opaque. */}
    <div className="relative flex h-full w-full overflow-hidden bg-white md:rounded-shell md:border md:border-white/60 md:shadow-stage lg:gap-2.5 lg:bg-white/55 lg:p-2.5 lg:backdrop-blur-2xl">
      {/* The nav overlays the panes between md and lg, so it needs a way out that is
          not a folder click. Below md it covers the shell whole and there is nothing
          to dismiss onto, hence md-only. */}
      {pane === 'nav' && <button aria-label="关闭文件夹" onClick={() => setPane('list')} className="absolute inset-0 z-20 hidden bg-ink/25 md:block lg:hidden" />}
      <MailboxNav visible={pane === 'nav'} accounts={accounts} mailboxes={mailboxes} selectedAccount={selectedAccount} selectedMailbox={selectedMailbox} unreadCount={unreadCount} foldersCollapsed={foldersCollapsed} starredActive={starredView}
        onCompose={() => compose()}
        onSelectAll={selectAll}
        onSelectStarred={selectStarred}
        onSelectAccount={selectAccount}
        onSelectMailbox={id => { setStarredView(false); setSelectedMailbox(id); setPane('list') }}
        onShowOutbox={() => setShowOutbox(true)} onShowAccounts={() => setShowAccounts(true)} onShowSettings={() => setShowSettings(true)} onLogout={logout} />

      <MessageList visible={pane === 'list'} title={listTitle} entries={listEntries} accountMap={accountMap} selected={selected} selectedStackKey={stackFocus?.key ?? null} unreadCount={unreadCount} accountColors={preferences.accountColors} accountTags={preferences.accountTags}
        filter={listFilter} onFilterChange={setListFilter} showStarredFilter={!starredView} canTrash={currentRole !== 'trash'} onRowAction={rowAction} rowActions={preferences.rowActions}
        markingRead={markingRead} loading={loading} error={error} query={query} cursor={cursor}
        onOpenNav={() => setPane('nav')} onMarkViewRead={markViewRead} onRefresh={refresh} onQueryChange={setQuery}
        onOpen={openMessage} onOpenStack={openStack} onLoadMore={() => loadMessages(true, cursor)} revealID={revealID}
        conditions={conditions} onConditionsChange={setConditions} choice={choice} onChoose={choose} />

      {/* The reading pane is the top layer: pure white and the strongest shadow of
          the three. The radius and shadow are inline rather than via .pane-light so
          the higher elevation cannot be overwritten by that class's own lg rule. */}
      <main className={`${pane === 'detail' ? 'flex' : 'hidden'} md:flex min-w-0 flex-1 flex-col overflow-hidden bg-white lg:rounded-panel lg:shadow-glass-high`}>
        {choice
          ? <ChoiceSummary messages={choice.messages} accountName={id => accountMap.get(id)?.display_name || accountMap.get(id)?.email || '邮箱'} />
          : stackFocus
          ? <SenderThreadPane label={stackFocus.label} email={stackFocus.email} messages={stackFocus.messages.filter(message => !departures.hidden.has(message.id))} loading={stackFocus.loading} error={stackError}
              onBack={() => { setStackFocus(null); setPane('list') }}
              onOpen={openMessage} />
          : selected
            ? <MessageDetail selected={selected} details={details} loadError={detailError} autoLoadRemoteImages={preferences.autoLoadRemoteImages} tag={accountTag(preferences, selected.account_id)} accountColor={accountColor(selected.account_id, preferences.accountColors)} currentMailboxID={starredView ? null : selectedMailbox} canTrash={selected.direction === 'incoming' && currentRole !== 'trash'}
                onBack={() => setPane('list')} onStar={() => mutateMessage({ is_starred: !selected.is_starred })} onArchive={() => archive([selected])} onJunk={() => junk([selected])}
                onTrash={() => trash([selected])} onToggleRead={() => mutateMessage({ is_read: !selected.is_read }, selected.is_read ? '已标为未读' : '已标为已读')}
                onMove={box => moveTo([selected], box)}
                onReply={() => { void answer('reply') }} onReplyAll={() => { void answer('replyAll') }} onForward={() => { void answer('forward') }}
                onNotice={announce} own={ownAddresses} mailbox={accountMap.get(selected.account_id)?.email} askBeforeLinks={preferences.askBeforeLinks}
                textSize={preferences.textSize} onTextSize={textSize => updatePreferences({ textSize })}
                pictureSenders={preferences.pictureSenders} onRememberPictures={(address, remember) => updatePreferences({ pictureSenders: rememberPictures(preferences.pictureSenders, address, remember) })} />
            : <Welcome count={unreadCount} />}
      </main>
    </div>
    {showAccounts && <AccountDialog onClose={() => setShowAccounts(false)} onCreated={() => { setShowAccounts(false); loadAccounts() }} />}
    {renewing && <AccountDialog account={renewing} onClose={() => setRenewing(null)} onCreated={() => { setRenewing(null); announce(`${renewing.email} 已重新登录`); loadAccounts() }} />}
    {showOutbox && <OutboxDialog onClose={() => setShowOutbox(false)} onEdit={draft => { setShowOutbox(false); compose(draft) }} />}
    {showComposer && <Composer accounts={accounts} restored={restored} replyTo={restored ? restored.replyTo : composerDraft ? null : composeSource?.message ?? null} mode={restored ? restored.mode : composeSource?.mode} sourceAttachments={composeSource?.attachments} signatures={preferences.signatures} initialDraft={composerDraft} onClose={closeComposer} onSent={() => { closeComposer(); refresh() }} />}
    {showSettings && <SettingsDialog preferences={preferences} accounts={accounts} onChange={updatePreferences} onClose={() => setShowSettings(false)} onAddAccount={() => { setShowSettings(false); setShowAccounts(true) }} onRenewAccount={account => { setShowSettings(false); setRenewing(account) }} onDeleted={forgetAccount} onRestored={() => void loadAccounts()} onLogout={logout} />}
    {departures.current && <UndoCapsule departure={departures.current} onUndo={departures.undo} />}
    {toast && <div role="status" className={`pointer-events-none fixed left-1/2 ${departures.current ? 'bottom-20' : 'bottom-6'} z-50 -translate-x-1/2 rounded-full bg-pine px-5 py-2.5 text-xs font-semibold text-white shadow-lift-4`}>{toast}</div>}
  </div>
}

// The ticked mail and the view it was ticked in.
type Chosen = { view: string; ids: ReadonlySet<number> }
const none: Chosen = { view: '', ids: new Set() }

// The list filter as feed parameters. "starred" inside the favourites view is
// already the scope, so setting it again changes nothing.
function applyListFilter(params: URLSearchParams, filter: ListFilter) {
  if (filter === 'unread') params.set('is_read', 'false')
  else if (filter === 'starred') params.set('is_starred', 'true')
  else if (filter === 'attachments') params.set('has_attachments', 'true')
}
