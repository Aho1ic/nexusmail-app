import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'

// The shell decides which mail the user is looking at, and every request it makes
// has to describe exactly that view. A scope that drifts from the list — a stale
// account_id, a dropped search term, a cursor from another folder — shows one set of
// mail while acting on another, which is how mail goes missing.

class FakeSocket {
  static instances: FakeSocket[] = []
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onclose: (() => void) | null = null
  closed = 0
  constructor(public url: string) { FakeSocket.instances.push(this) }
  close() { this.closed += 1 }
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

const accounts = [
  { id: 1, email: 'work@qq.com', display_name: '工作', provider: 'qq', status: 'connected' },
  { id: 2, email: 'alt@163.com', display_name: '', provider: '163', status: 'backoff' },
]

const mailboxes = [
  { id: 11, account_id: 1, remote_name: 'INBOX', display_name: '收件箱', role: 'inbox', sync_mode: 'realtime' },
  { id: 12, account_id: 1, remote_name: 'Sent', display_name: '已发送', role: 'sent', sync_mode: 'periodic' },
]

function message(id: number, subject: string, extra: Record<string, unknown> = {}) {
  return {
    id, account_id: 1, direction: 'incoming', subject, sender: 'Sender <sender@example.com>',
    recipients: 'work@qq.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: 'preview',
    body_state: 'ready', body_text: 'body', received_at: 1767000000000,
    is_read: true, is_starred: false, has_attachments: false, ...extra,
  }
}

type Recorder = {
  feeds: URLSearchParams[]
  writes: Array<{ method: string; url: string; body: unknown }>
  all: string[]
}

type Options = {
  page?: (params: URLSearchParams, index: number) => unknown
  accountsReply?: () => Response
  detail?: (id: number) => Response
  patch?: (id: number, body: unknown) => Response
  batch?: (ids: number[], body: unknown) => Response
}

function stubAPI(options: Options = {}) {
  const recorder: Recorder = { feeds: [], writes: [], all: [] }
  let feedIndex = 0
  const gone = new Set<number>()
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    const method = (init?.method ?? 'GET').toUpperCase()
    recorder.all.push(`${method} ${url}`)
    if (method !== 'GET') recorder.writes.push({ method, url, body: init?.body ? JSON.parse(String(init.body)) : null })

    if (url === '/api/v1/accounts') return options.accountsReply?.() ?? json({ items: accounts })
    const folders = url.match(/^\/api\/v1\/accounts\/(\d+)\/mailboxes$/)
    // Folders are per account, so account 2 has none here: a stub that answered the
    // same list for every account could not tell a scoped view from an unscoped one.
    if (folders) return json({ items: mailboxes.filter(box => box.account_id === Number(folders[1])) })
    const detail = url.match(/^\/api\/v1\/messages\/(\d+)(?:\?earlier=fold)?$/)
    if (detail && method === 'GET') {
      return options.detail?.(Number(detail[1])) ?? json({ message: message(Number(detail[1]), `主题 ${detail[1]}`), attachments: [] })
    }
    if (detail && method === 'PATCH') {
      const body = init?.body ? JSON.parse(String(init.body)) : {}
      return options.patch?.(Number(detail[1]), body) ?? json(message(Number(detail[1]), `主题 ${detail[1]}`, body))
    }
    if (url === '/api/v1/messages/batch') {
      const { ids, ...body } = JSON.parse(String(init!.body)) as { ids: number[] }
      const reply = options.batch?.(ids, body)
      if (reply) return reply
      if (!('is_read' in body)) ids.forEach(id => gone.add(id))
      return json({ done: ids, failed: [] })
    }
    if (url.startsWith('/api/v1/messages?')) {
      const params = new URLSearchParams(url.slice(url.indexOf('?') + 1))
      recorder.feeds.push(params)
      const reply = await options.page?.(params, feedIndex++)
      return json(reply ?? { items: [message(1, '第一封'), message(2, '第二封')].filter(item => !gone.has(item.id)), unread_total: 0 })
    }
    const saved = { id: 9, account_id: 1, revision: 1, to: '[]', cc: '[]', bcc: '[]', subject: '', body_text: '', status: 'draft', remote_sync_state: 'dirty', updated_at: 0 }
    if (url === '/api/v1/drafts' && method === 'POST') return json(saved, 201)
    if (url === '/api/v1/drafts') return json({ items: [] })
    if (url === '/api/v1/drafts/9') return json(method === 'GET' ? { draft: saved, attachments: [] } : saved)
    return json({})
  }))
  return recorder
}

// Mail leaves the list at once and the server hears of it when the time to take it back is over, or when the page goes.
async function endTheWait() { await act(async () => { window.dispatchEvent(new Event('pagehide')); await Promise.resolve() }) }

const lastFeed = (recorder: Recorder) => recorder.feeds[recorder.feeds.length - 1]

// Each message row also carries its account name as a chip, so a sidebar row is
// addressed by the title it renders — display name, or the address when no name is
// set — and scoped to the sidebar landmark, which is the only place that title is a
// button by itself. The address no longer appears as a sublabel: rows are one line.
const navAccount = (email: string) => {
  const account = accounts.find(item => item.email === email)
  const title = (account?.display_name || email).replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  return within(screen.getByRole('complementary')).getByRole('button', { name: new RegExp(title) })
}
const findNavAccount = async (email: string) => {
  const account = accounts.find(item => item.email === email)
  const title = (account?.display_name || email).replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  return within(await screen.findByRole('complementary')).getByRole('button', { name: new RegExp(title) })
}

describe('view scoping', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  async function boot(options: Options = {}) {
    const recorder = stubAPI(options)
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    return recorder
  }

  it('opens on every inbox and names the view', async () => {
    const recorder = await boot()
    expect(screen.getByRole('heading', { name: 'All Inboxes' })).toBeInTheDocument()
    // No account chosen: the server is asked for the inbox role across accounts.
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
    expect(lastFeed(recorder).get('account_id')).toBeNull()
    expect(lastFeed(recorder).get('limit')).toBe('40')
  })

  it('scopes to one account and titles the list with it', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))

    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('1'))
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
    expect(screen.getByRole('heading', { name: '工作' })).toBeInTheDocument()
    // The account's mailboxes are fetched so the folder list can expand.
    expect(recorder.all).toContain('GET /api/v1/accounts/1/mailboxes')
  })

  it('falls back to the address when an account has no display name', async () => {
    await boot()
    expect(navAccount('alt@163.com')).toBeInTheDocument()
  })

  // The list title sits on the toolbar's row, so it needs the guard the dialog headers
  // already carry: min-w-0 to let it shrink below its longest run, and overflow-wrap to
  // keep a run wider than its own column inside the title rather than past the pane,
  // which clips it. jsdom has no layout engine, so the outcome is asserted in web/e2e;
  // this pins the classes the layout depends on.
  it('guards a list title that cannot be shrunk', async () => {
    await boot()
    fireEvent.click(navAccount('alt@163.com'))

    const title = await screen.findByRole('heading', { name: 'alt@163.com' })
    expect(title.className).toContain('break-words')
    expect(title.parentElement?.className).toContain('min-w-0')
  })

  it('scopes to a mailbox and drops the folder role', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))
    fireEvent.click(await screen.findByRole('button', { name: '已发送' }))

    await waitFor(() => expect(lastFeed(recorder).get('mailbox_id')).toBe('12'))
    // mailbox_id is exact, so folder=inbox would contradict it.
    expect(lastFeed(recorder).get('folder')).toBeNull()
    expect(screen.getByRole('heading', { name: '已发送' })).toBeInTheDocument()
  })

  it('shows every starred message of every account in the favourites view', async () => {
    const recorder = await boot()
    fireEvent.click(screen.getByRole('button', { name: '收藏夹' }))

    // The starred view spans accounts and folder roles, so neither scope may ride
    // along — folder=inbox would silently drop starred mail filed elsewhere.
    await waitFor(() => expect(lastFeed(recorder).get('is_starred')).toBe('true'))
    expect(lastFeed(recorder).get('folder')).toBeNull()
    expect(lastFeed(recorder).get('account_id')).toBeNull()
    expect(screen.getByRole('heading', { name: '收藏夹' })).toBeInTheDocument()

    // Pressing it again stands still rather than spending another feed load.
    const scopedFeeds = recorder.feeds.length
    fireEvent.click(screen.getByRole('button', { name: '收藏夹' }))
    await act(async () => {})
    expect(recorder.feeds.length).toBe(scopedFeeds)

    // And choosing any account again drops the starred scope with the rest.
    fireEvent.click(navAccount('work@qq.com'))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('1'))
    expect(lastFeed(recorder).get('is_starred')).toBeNull()
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
  })

  it('returns to every inbox and clears both scopes', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))
    // Go all the way down to a folder first: returning from there is what has to
    // release both scopes, and a lingering mailbox_id would show one folder of one
    // account under a heading that claims to show everything.
    fireEvent.click(await screen.findByRole('button', { name: '已发送' }))
    await waitFor(() => expect(lastFeed(recorder).get('mailbox_id')).toBe('12'))

    fireEvent.click(screen.getByRole('button', { name: /All Inboxes/ }))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBeNull())
    expect(lastFeed(recorder).get('mailbox_id')).toBeNull()
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
    // Leaving another view for All Inboxes is also the reveal path, so it asks for
    // the wide page even when this stub has nothing unread to find.
    expect(lastFeed(recorder).get('limit')).toBe('100')
    expect(screen.getByRole('heading', { name: 'All Inboxes' })).toBeInTheDocument()
  })

  it('marks unread rows so the corner dot is not the only signal', async () => {
    await boot({ page: () => ({ items: [message(1, '第一封', { is_read: false }), message(2, '第二封')], unread_total: 1 }) })
    // The dot itself is aria-hidden decoration; this text is what carries the state
    // to a reader, and it must not appear on rows that are already read.
    expect(within(screen.getByRole('button', { name: /第一封/ })).getByText('未读')).toBeInTheDocument()
    expect(within(screen.getByRole('button', { name: /第二封/ })).queryByText('未读')).toBeNull()
  })

  it('jumps to unread mail that the first page could not reach', async () => {
    const reads = Array.from({ length: 50 }, (_, index) => message(index + 1, index === 0 ? '第一封' : `已读 ${index + 1}`))
    const unread = message(51, '深页未读', { is_read: false })
    const recorder = await boot({
      page: params => params.get('limit') === '100'
        ? { items: [...reads, unread], unread_total: 1 }
        : { items: reads.slice(0, 40), next_cursor: 'cursor-1', unread_total: 1 },
    })
    // This is the reported bug: the badge counts mail the list has never loaded.
    // Matched by subject text, not by accessible name: a row's name is computed from
    // its whole subtree, and this only asks whether the subject is on screen.
    expect(screen.queryByText('深页未读')).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: /All Inboxes/ }))
    // Waited on by the reveal marker rather than the row's accessible name. Nothing on
    // this path is timer-driven — the press loads synchronously, the stubbed fetch
    // settles in microtasks, the 250ms search debounce resolves to the same empty term
    // and the 80ms realtime coalesce needs a socket event this file never emits — so
    // the outcome is fixed and only the duration varies, which is what made this the
    // slowest test in the file: a name query rebuilds the name of all 51 rendered rows
    // on every poll and again to build a failure message, 4549 getComputedStyle calls
    // against 1755 for this shape. Charging each call a fixed cost to stand in for a
    // loaded machine, the name version crossed vitest's 5000ms test timeout at
    // 1200us/call where this one finished in 2285ms. The selector also keeps the marker
    // pinned to the pressable row.
    const row = await waitFor(() => {
      const revealed = document.querySelector<HTMLElement>('button[data-revealed]')
      if (!revealed) throw new Error('no row has been revealed yet')
      return revealed
    })

    expect(lastFeed(recorder).get('limit')).toBe('100')
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
    // The revealed row has to be the deep unread one, not merely some revealed row.
    expect(within(row).getByText('深页未读')).toBeInTheDocument()
    // Found, not opened: a jump that marked it read would destroy the thing the user
    // was looking for.
    expect(recorder.writes.filter(write => write.method === 'PATCH')).toHaveLength(0)
    expect(within(row).getByText('未读')).toBeInTheDocument()
    expect(screen.queryByRole('status')).toBeNull()
  })

  it('says so when the unread mail is past even the wide page', async () => {
    // The wide page is the whole reach of the jump. Beyond it the badge is still
    // right and the list still cannot show the mail, so the user is told rather than
    // left pressing a row that appears to do nothing.
    await boot({ page: () => ({ items: [message(1, '第一封'), message(2, '第二封')], next_cursor: 'cursor-1', unread_total: 1 }) })

    fireEvent.click(screen.getByRole('button', { name: /All Inboxes/ }))

    expect(await screen.findByRole('status')).toHaveTextContent('未读邮件不在最近 100 封内')
  })

  it('does not reload the unified inbox when there is nothing unread to find', async () => {
    const recorder = await boot()
    const before = recorder.feeds.length

    fireEvent.click(screen.getByRole('button', { name: /All Inboxes/ }))
    await act(async () => {})

    // Already here and the badge is clear: pressing the row again has nowhere to go,
    // so it must not spend a wide page on it.
    expect(recorder.feeds.length).toBe(before)
  })

  it('releases the mailbox scope when the account changes', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))
    fireEvent.click(await screen.findByRole('button', { name: '已发送' }))
    await waitFor(() => expect(lastFeed(recorder).get('mailbox_id')).toBe('12'))

    // Mailbox 12 belongs to account 1; carrying it to account 2 would ask for a
    // folder that account cannot see.
    fireEvent.click(navAccount('alt@163.com'))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('2'))
    expect(lastFeed(recorder).get('mailbox_id')).toBeNull()
    expect(lastFeed(recorder).get('folder')).toBe('inbox')
  })

  it('collapses back to the account view when its row is pressed again', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))
    fireEvent.click(await screen.findByRole('button', { name: '已发送' }))
    await waitFor(() => expect(lastFeed(recorder).get('mailbox_id')).toBe('12'))

    // The account does not change here, so nothing but the handler can reset the
    // mailbox — and without it the folder title would contradict the feed.
    fireEvent.click(navAccount('work@qq.com'))
    await waitFor(() => expect(lastFeed(recorder).get('mailbox_id')).toBeNull())
    expect(lastFeed(recorder).get('account_id')).toBe('1')
    expect(screen.getByRole('heading', { name: '工作' })).toBeInTheDocument()
  })

  it('shows only the selected account’s folders', async () => {
    await boot()
    expect(screen.queryByRole('button', { name: '收件箱' })).not.toBeInTheDocument()
    fireEvent.click(navAccount('work@qq.com'))
    expect(await screen.findByRole('button', { name: '收件箱' })).toBeInTheDocument()

    fireEvent.click(navAccount('alt@163.com'))
    await waitFor(() => expect(screen.queryByRole('button', { name: '收件箱' })).not.toBeInTheDocument())
  })

  it('folds the folder tree away when the account row is pressed again', async () => {
    const recorder = await boot()
    const row = navAccount('work@qq.com')
    fireEvent.click(row)
    expect(await screen.findByRole('button', { name: '收件箱' })).toBeInTheDocument()
    expect(row).toHaveAttribute('aria-expanded', 'true')
    const feeds = recorder.all.filter(entry => entry.startsWith('GET /api/v1/messages?')).length

    fireEvent.click(row)
    await waitFor(() => expect(screen.queryByRole('button', { name: '收件箱' })).not.toBeInTheDocument())
    expect(row).toHaveAttribute('aria-expanded', 'false')
    // Folding hides folders, it does not change what is listed: the account scope
    // stays and no request is spent re-fetching mail the user is already looking at.
    expect(lastFeed(recorder).get('account_id')).toBe('1')
    expect(recorder.all.filter(entry => entry.startsWith('GET /api/v1/messages?')).length).toBe(feeds)

    // And a third press brings them back, or the fold would be a one-way trip.
    fireEvent.click(row)
    expect(await screen.findByRole('button', { name: '收件箱' })).toBeInTheDocument()

    // Rows without a subtree must not claim one. All Inboxes reporting collapsed
    // would tell a screen reader there are folders under it to open.
    expect(screen.getByRole('button', { name: /All Inboxes/ })).not.toHaveAttribute('aria-expanded')
  })

  it('reopens the folder tree when returning to a folded account', async () => {
    await boot()
    const work = navAccount('work@qq.com')
    fireEvent.click(work)
    await screen.findByRole('button', { name: '收件箱' })
    fireEvent.click(work)
    await waitFor(() => expect(screen.queryByRole('button', { name: '收件箱' })).not.toBeInTheDocument())

    // Leaving for another account and coming back must not restore the folded state,
    // or the row would look selected with its folders silently withheld.
    fireEvent.click(navAccount('alt@163.com'))
    fireEvent.click(work)
    expect(await screen.findByRole('button', { name: '收件箱' })).toBeInTheDocument()
    expect(work).toHaveAttribute('aria-expanded', 'true')
  })
})

describe('search', () => {
  afterEach(() => { cleanup(); vi.useRealTimers() })
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  async function boot(options: Options = {}) {
    const recorder = stubAPI(options)
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    return recorder
  }

  const searchBox = () => screen.getByPlaceholderText('搜索主题、发件人或正文…')

  it('debounces typing into a single query and trims it', async () => {
    const recorder = await boot()
    const before = recorder.feeds.length

    for (const value of ['发', '发票', '发票 ']) fireEvent.change(searchBox(), { target: { value } })
    // Nothing yet: a request per keystroke would be three searches.
    expect(recorder.feeds.length).toBe(before)

    await vi.advanceTimersByTimeAsync(300)
    await waitFor(() => expect(recorder.feeds.length).toBe(before + 1))
    expect(lastFeed(recorder).get('query')).toBe('发票')
  })

  it('keeps the account scope while searching', async () => {
    const recorder = await boot()
    fireEvent.click(navAccount('work@qq.com'))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('1'))

    fireEvent.change(searchBox(), { target: { value: '发票' } })
    await vi.advanceTimersByTimeAsync(300)
    await waitFor(() => expect(lastFeed(recorder).get('query')).toBe('发票'))
    expect(lastFeed(recorder).get('account_id')).toBe('1')
  })

  it('clears the term and the filter with the clear control', async () => {
    const recorder = await boot()
    fireEvent.change(searchBox(), { target: { value: '发票' } })
    await vi.advanceTimersByTimeAsync(300)
    await waitFor(() => expect(lastFeed(recorder).get('query')).toBe('发票'))

    // The clear button only exists while a term is present.
    const clear = screen.getByRole('button', { name: '清空搜索' })
    fireEvent.click(clear)
    await vi.advanceTimersByTimeAsync(300)
    await waitFor(() => expect(lastFeed(recorder).get('query')).toBeNull())
    expect(searchBox()).toHaveValue('')
  })

  it('does not search on whitespace alone', async () => {
    const recorder = await boot()
    fireEvent.change(searchBox(), { target: { value: '   ' } })
    await vi.advanceTimersByTimeAsync(300)
    // A blank term is not a filter, so the unfiltered view stands.
    expect(lastFeed(recorder).get('query')).toBeNull()
  })

  it('reports an empty result rather than an empty screen', async () => {
    const recorder = await boot({ page: params => params.get('query') ? { items: [], unread_total: 0 } : undefined })
    fireEvent.change(searchBox(), { target: { value: '没有这封' } })
    await vi.advanceTimersByTimeAsync(300)
    expect(await screen.findByText('这里空空如也')).toBeInTheDocument()
    expect(lastFeed(recorder).get('query')).toBe('没有这封')
    // Not that the mail does not exist: older mail than was imported is not here to be found.
    expect(screen.getByText(/不含连接邮箱时已超过 30 天的旧邮件/)).toBeInTheDocument()
  })
})

describe('pagination', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  it('offers more only while the server hands back a cursor', async () => {
    stubAPI({ page: () => ({ items: [message(1, '第一封')], unread_total: 0 }) })
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    expect(screen.queryByRole('button', { name: '加载更多' })).not.toBeInTheDocument()
  })

  it('appends the next page with the cursor the server gave', async () => {
    const recorder = stubAPI({
      page: (params, index) => index === 0
        ? { items: [message(1, '第一封')], next_cursor: 'cursor-1', unread_total: 0 }
        : { items: [message(2, '第二封')], unread_total: 0 },
    })
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))

    // Appended, not replaced: the first page stays on screen.
    expect(await screen.findByRole('button', { name: /第二封/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /第一封/ })).toBeInTheDocument()
    expect(lastFeed(recorder).get('cursor')).toBe('cursor-1')
    // Exhausted: no cursor came back, so the control retires.
    await waitFor(() => expect(screen.queryByRole('button', { name: '加载更多' })).not.toBeInTheDocument())
  })

  it('does not duplicate a row the next page repeats', async () => {
    stubAPI({
      page: (params, index) => index === 0
        ? { items: [message(1, '第一封'), message(2, '第二封')], next_cursor: 'cursor-1', unread_total: 0 }
        // A message that arrived mid-page shifts the window, so the boundary row
        // comes back a second time.
        : { items: [message(2, '第二封'), message(3, '第三封')], unread_total: 0 },
    })
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
    await screen.findByRole('button', { name: /第三封/ })
    expect(screen.getAllByRole('button', { name: /第二封/ })).toHaveLength(1)
  })

  // 2026-12-28 C1-06: more new mail than a page holds left a gap that neither load-more nor a refresh filled.
  describe('a refresh of a list that was paged down', () => {
    const range = (from: number, to: number) => Array.from({ length: from - to + 1 }, (_, index) => message(from - index, `第 ${from - index} 号`))
    const rows = () => screen.getAllByRole('button', { name: /第 \d+ 号/ }).map(row => Number(/第 (\d+) 号/.exec(row.textContent ?? '')?.[1]))
    // Answers like the server, four to a page: newest first, a cursor while there is more.
    async function paged(mail: { all: ReturnType<typeof message>[] }) {
      const recorder = stubAPI({
        page: params => {
          const before = Number(params.get('cursor') ?? Infinity)
          const rest = mail.all.filter(item => item.id < before)
          const items = rest.slice(0, 4)
          return { items, next_cursor: rest.length > 4 ? String(items.at(-1)!.id) : undefined, unread_total: 0 }
        },
      })
      render(<App />)
      fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(rows()).toHaveLength(8))
      return recorder
    }
    async function refresh() {
      await act(async () => { FakeSocket.instances[0].onmessage?.({ data: JSON.stringify({ type: 'NEW_EMAIL', sequence: 1, occurred_at: 0, data: {} }) }) })
    }

    it('keeps the older rows while the new page meets them', async () => {
      const mail = { all: range(20, 1) }
      await paged(mail)
      mail.all = [...range(21, 21), ...range(20, 1).filter(item => item.id !== 19)]
      await refresh()
      await waitFor(() => expect(rows()[0]).toBe(21))
      // Row 19 was removed elsewhere; the rest is what the server has, down to where the list had been read.
      expect(rows()).toEqual([21, 20, 18, 17, 16, 15, 14, 13])
    })

    // The history of an account that is being fetched comes in between: neither on the first page nor below the last row.
    it('reads the rows below the first page again once the refreshes pause', async () => {
      const mail = { all: range(20, 1).filter(item => item.id !== 15) }
      await paged(mail)
      expect(rows()).toEqual([20, 19, 18, 17, 16, 14, 13, 12])
      vi.useFakeTimers({ shouldAdvanceTime: true })
      try {
        mail.all = range(20, 1)
        await refresh()
        expect(rows()).not.toContain(15)
        await act(async () => { await vi.advanceTimersByTimeAsync(5100) })
        await waitFor(() => expect(rows()).toEqual([20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9]))
        // It goes on where the last page that was read ends.
        fireEvent.click(screen.getByRole('button', { name: '加载更多' }))
        await waitFor(() => expect(rows()).toEqual([20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5]))
      } finally { vi.useRealTimers() }
    })

    it('starts over when they do not meet, and load more goes on from there', async () => {
      const mail = { all: range(20, 1) }
      const recorder = await paged(mail)
      mail.all = range(26, 1)
      await refresh()
      await waitFor(() => expect(rows()[0]).toBe(26))
      expect(rows()).toEqual([26, 25, 24, 23])
      fireEvent.click(screen.getByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(rows()).toEqual([26, 25, 24, 23, 22, 21, 20, 19]))
      expect(lastFeed(recorder).get('cursor')).toBe('23')
    })
  })

  // Mail that arrived while the next page was on its way made that page void: the spinner stopped, the list was no
  // longer than before, and on a busy mailbox it happened again on the next press.
  describe('new mail while the next page is on its way', () => {
    const range = (from: number, to: number) => Array.from({ length: from - to + 1 }, (_, index) => message(from - index, `第 ${from - index} 号`))
    const rows = () => screen.getAllByRole('button', { name: /第 \d+ 号/ }).map(row => Number(/第 (\d+) 号/.exec(row.textContent ?? '')?.[1]))
    // Four to a page; the page behind a cursor waits until it is released, and a refresh for what it is given.
    async function held(mail: { all: ReturnType<typeof message>[]; refresh?: Promise<void> }) {
      let release = () => {}
      const gate = new Promise<void>(resolve => { release = resolve })
      const recorder = stubAPI({
        page: async (params, index) => {
          const before = Number(params.get('cursor') ?? Infinity)
          const rest = mail.all.filter(item => item.id < before)
          if (params.get('cursor')) await gate
          else if (index > 0) await mail.refresh
          const items = rest.slice(0, 4)
          return { items, next_cursor: rest.length > 4 ? String(items.at(-1)!.id) : undefined, unread_total: 0 }
        },
      })
      render(<App />)
      fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(lastFeed(recorder).get('cursor')).toBe('17'))
      return { recorder, release: async () => { await act(async () => { release(); await gate }) } }
    }
    async function arrive() {
      await act(async () => { FakeSocket.instances[0].onmessage?.({ data: JSON.stringify({ type: 'NEW_EMAIL', sequence: 1, occurred_at: 0, data: {} }) }) })
    }

    it('adds the page below the refreshed list', async () => {
      const mail = { all: range(20, 1) }
      const { release, recorder } = await held(mail)
      mail.all = range(21, 1)
      await arrive()
      await waitFor(() => expect(rows()[0]).toBe(21))
      // Still on its way, and says so.
      expect(screen.getByRole('button', { name: '加载中…' })).toBeDisabled()
      await release()
      await waitFor(() => expect(rows()).toEqual([21, 20, 19, 18, 17, 16, 15, 14, 13]))
      fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(rows()).toHaveLength(13))
      expect(lastFeed(recorder).get('cursor')).toBe('13')
    })

    // On a busy page both answers are there before React draws again. The refresh put its rows on the list last drawn,
    // without the page, while the cursor had moved past it: a page of mail was missing until the view was opened again.
    it('keeps the page when the refresh is answered before it was drawn', async () => {
      let answerRefresh = () => {}
      const mail = { all: range(20, 1), refresh: new Promise<void>(resolve => { answerRefresh = resolve }) }
      const { release, recorder } = await held(mail)
      mail.all = range(21, 1)
      await arrive()
      await waitFor(() => expect(lastFeed(recorder).get('cursor')).toBeNull())
      await act(async () => {
        await release()
        await new Promise(resolve => setTimeout(resolve))
        // The outer act draws nothing until it ends.
        expect(rows()).toEqual([20, 19, 18, 17])
        answerRefresh()
        await new Promise(resolve => setTimeout(resolve))
      })
      expect(rows()).toEqual([21, 20, 19, 18, 17, 16, 15, 14, 13])
      fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(rows()).toHaveLength(13))
      expect(rows()).toEqual([21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9])
      expect(lastFeed(recorder).get('cursor')).toBe('13')
    })

    it('drops the page when the refreshed list no longer meets it', async () => {
      const mail = { all: range(20, 1) }
      const { release, recorder } = await held(mail)
      mail.all = range(30, 1)
      await arrive()
      await waitFor(() => expect(rows()).toEqual([30, 29, 28, 27]))
      await release()
      expect(rows()).toEqual([30, 29, 28, 27])
      fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
      await waitFor(() => expect(rows()).toEqual([30, 29, 28, 27, 26, 25, 24, 23]))
      expect(lastFeed(recorder).get('cursor')).toBe('27')
    })

    it('drops the page when another view was opened meanwhile', async () => {
      const { release } = await held({ all: range(20, 1) })
      fireEvent.click(screen.getByRole('button', { name: '收藏夹' }))
      await waitFor(() => expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('收藏夹'))
      await screen.findByRole('button', { name: '加载更多' })
      await release()
      expect(rows()).toEqual([20, 19, 18, 17])
    })
  })

  it('drops the cursor when the view changes', async () => {
    const recorder = stubAPI({
      page: params => params.get('account_id')
        ? { items: [message(3, '第三封')], unread_total: 0 }
        : { items: [message(1, '第一封')], next_cursor: 'cursor-1', unread_total: 0 },
    })
    render(<App />)
    await screen.findByRole('button', { name: '加载更多' })

    fireEvent.click(navAccount('work@qq.com'))
    await screen.findByRole('button', { name: /第三封/ })
    // A cursor from the unscoped feed means nothing in the scoped one.
    expect(lastFeed(recorder).get('cursor')).toBeNull()
    expect(screen.queryByRole('button', { name: /第一封/ })).not.toBeInTheDocument()
  })
})

describe('message actions', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  async function openFirst(options: Options = {}) {
    const recorder = stubAPI(options)
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: /第一封/ }))
    await screen.findByRole('button', { name: '回复' })
    return recorder
  }

  it('stars through the server and reflects what came back', async () => {
    const recorder = await openFirst()
    fireEvent.click(screen.getByRole('button', { name: '星标' }))

    await waitFor(() => expect(recorder.writes.some(write => write.url === '/api/v1/messages/1' && (write.body as { is_starred?: boolean }).is_starred === true)).toBe(true))
  })

  it('unstars a starred message rather than starring it again', async () => {
    const recorder = await openFirst({
      page: () => ({ items: [message(1, '第一封', { is_starred: true })], unread_total: 0 }),
      detail: id => json({ message: message(id, '第一封', { is_starred: true }), attachments: [] }),
    })
    fireEvent.click(screen.getByRole('button', { name: '星标' }))
    await waitFor(() => expect(recorder.writes.at(-1)?.body).toEqual({ is_starred: false }))
  })

  it('archives, removes the row and clears the reading pane', async () => {
    const recorder = await openFirst()
    fireEvent.click(screen.getByRole('button', { name: '归档 (e)' }))

    expect(screen.queryByRole('button', { name: /第一封/ })).not.toBeInTheDocument()
    expect(recorder.writes.some(write => write.url === '/api/v1/messages/batch')).toBe(false)
    await endTheWait()
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ method: 'POST', url: '/api/v1/messages/batch', body: { ids: [1], archive: true } }))
    // The pane cannot keep showing mail that is no longer in the view.
    expect(screen.getByText('收件箱已就绪')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /第二封/ })).toBeInTheDocument()
  })

  it('says that an action was rejected and puts the message back', async () => {
    await openFirst({ batch: () => json({ done: [], failed: [{ id: 1, code: 'provider_unavailable' }] }) })
    fireEvent.click(screen.getByRole('button', { name: '归档 (e)' }))
    expect(screen.queryByRole('button', { name: /第一封/ })).not.toBeInTheDocument()
    await endTheWait()

    expect(await screen.findByText('1 封没能归档，已放回列表：邮箱暂时连不上')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /第一封/ })).toBeInTheDocument()
  })

  it('surfaces a failed detail load without losing the list', async () => {
    await openFirst({ detail: () => json({ error: { code: 'not_found', message: '邮件不存在' } }, 404) })
    expect(await screen.findByText('邮件不存在')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /第二封/ })).toBeInTheDocument()
  })

  it('opens the composer as a reply to the message being read', async () => {
    await openFirst()
    fireEvent.click(screen.getByRole('button', { name: '回复' }))
    expect(await screen.findByLabelText('收件人')).toHaveValue('sender@example.com')
    // The reply is built from the feed row, which is what the shell holds as the
    // selection; the detail payload only fills the reading pane.
    expect(screen.getByLabelText('主题')).toHaveValue('Re: 第一封')
  })
})

describe('session and refresh', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  it('reloads accounts, folders and mail on refresh', async () => {
    const recorder = stubAPI()
    render(<App />)
    fireEvent.click(await findNavAccount('work@qq.com'))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('1'))
    const before = recorder.all.length

    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(recorder.all.length).toBeGreaterThan(before))
    const after = recorder.all.slice(before)
    expect(after).toContain('GET /api/v1/accounts')
    expect(after).toContain('GET /api/v1/accounts/1/mailboxes')
    expect(after.some(entry => entry.startsWith('GET /api/v1/messages?'))).toBe(true)
  })

  it('ends the session on the server and returns to the key screen', async () => {
    const recorder = stubAPI()
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })

    fireEvent.click(screen.getByRole('button', { name: /退出/ }))
    expect(await screen.findByLabelText('API Key')).toBeInTheDocument()
    expect(recorder.writes.at(-1)).toMatchObject({ method: 'DELETE', url: '/api/v1/auth/session' })
    // The stored token has to go, or a reload would land in a dead mailbox.
    expect(sessionStorage.getItem('nexusmail.csrf')).toBeNull()
    expect(screen.getByRole('status')).toHaveTextContent('服务器上的会话已撤销')
  })

  it('returns to the key screen even when the logout call fails', async () => {
    stubAPI()
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    // Locally the session is over regardless of what the server says.
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch') }))

    fireEvent.click(screen.getByRole('button', { name: /退出/ }))
    expect(await screen.findByLabelText('API Key')).toBeInTheDocument()
    // ...but it must not claim the server revoked a session it could not reach.
    expect(screen.getByRole('status')).toHaveTextContent('服务器上的会话尚未撤销')
    expect(screen.getByRole('status')).not.toHaveTextContent('已撤销。')
  })

  it('falls back to the key screen when the session has expired server-side', async () => {
    stubAPI({ accountsReply: () => json({ error: { code: 'unauthorized', message: 'authentication required' } }, 401) })
    render(<App />)
    // A 401 on the accounts probe means the cookie is gone; showing an error
    // banner over an empty mailbox would leave no way back in.
    expect(await screen.findByLabelText('API Key')).toBeInTheDocument()
  })

  it('reports a non-401 account failure without ending the session', async () => {
    stubAPI({ accountsReply: () => json({ error: { code: 'internal', message: '账户列表读取失败' } }, 500) })
    render(<App />)
    expect(await screen.findByText('账户列表读取失败')).toBeInTheDocument()
    expect(screen.queryByLabelText('API Key')).not.toBeInTheDocument()
  })

  it('reports a failed feed load', async () => {
    stubAPI({ page: () => { throw new Error('unused') } })
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: mailboxes })
      if (url.startsWith('/api/v1/messages')) return json({ error: { code: 'internal', message: '邮件列表读取失败' } }, 500)
      return json({})
    }))
    render(<App />)
    expect(await screen.findByText('邮件列表读取失败')).toBeInTheDocument()
  })

  it('reports a failed folder load', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ error: { code: 'internal', message: '文件夹读取失败' } }, 500)
      if (url.startsWith('/api/v1/messages')) return json({ items: [message(1, '第一封')], unread_total: 0 })
      return json({})
    }))
    render(<App />)
    fireEvent.click(await findNavAccount('work@qq.com'))
    expect(await screen.findByText('文件夹读取失败')).toBeInTheDocument()
  })

  it('keeps one socket across view changes and closes it on logout', async () => {
    const recorder = stubAPI()
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    expect(FakeSocket.instances).toHaveLength(1)

    fireEvent.click(navAccount('work@qq.com'))
    await waitFor(() => expect(lastFeed(recorder).get('account_id')).toBe('1'))
    expect(FakeSocket.instances).toHaveLength(1)

    fireEvent.click(screen.getByRole('button', { name: /退出/ }))
    await screen.findByLabelText('API Key')
    expect(FakeSocket.instances[0].closed).toBeGreaterThan(0)
  })
})

describe('dialogs and panes', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  async function boot() {
    const recorder = stubAPI()
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    return recorder
  }

  it('opens the outbox and hands a draft to the composer for editing', async () => {
    const editable = {
      id: 5, account_id: 1, revision: 2, to: JSON.stringify(['her@example.com']), cc: '[]', bcc: '[]',
      subject: '待续', body_text: '草稿正文', status: 'failed', remote_sync_state: 'synced', updated_at: 0,
    }
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: mailboxes })
      if (url === '/api/v1/drafts') return json({ items: [editable] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [message(1, '第一封')], unread_total: 0 })
      return json({})
    }))
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: /草稿与发件箱/ }))

    fireEvent.click(await screen.findByText('编辑'))
    // The outbox closes and the composer opens on that draft, not a blank one.
    expect(await screen.findByLabelText('收件人')).toHaveValue('her@example.com')
    expect(screen.getByLabelText('主题')).toHaveValue('待续')
    expect(screen.queryByText('草稿与发件箱', { selector: 'h2' })).not.toBeInTheDocument()
  })

  it('opens the connect dialog from the sidebar and from settings', async () => {
    await boot()
    fireEvent.click(screen.getByRole('button', { name: /连接邮箱/ }))
    expect(await screen.findByRole('heading', { name: '连接邮箱' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '关闭' }))
    await waitFor(() => expect(screen.queryByRole('heading', { name: '连接邮箱' })).not.toBeInTheDocument())

    fireEvent.click(screen.getByRole('button', { name: '设置' }))
    fireEvent.click(await within(await screen.findByRole('dialog', { name: '设置' })).findByRole('button', { name: /连接邮箱/ }))
    // Settings gets out of the way rather than stacking two dialogs.
    expect(await screen.findByRole('heading', { name: '连接邮箱' })).toBeInTheDocument()
    expect(screen.queryByRole('dialog', { name: '设置' })).not.toBeInTheDocument()
  })

  it('reloads the account list after one is connected', async () => {
    const recorder = await boot()
    fireEvent.click(screen.getByRole('button', { name: /连接邮箱/ }))
    await screen.findByRole('heading', { name: '连接邮箱' })

    fireEvent.click(screen.getByRole('button', { name: /^QQ\b/ }))
    fireEvent.change(screen.getByLabelText('显示名称'), { target: { value: '新号' } })
    fireEvent.change(screen.getByLabelText('邮箱地址'), { target: { value: 'new@qq.com' } })
    fireEvent.change(screen.getByLabelText('授权码'), { target: { value: 'code' } })
    const before = recorder.all.filter(entry => entry === 'GET /api/v1/accounts').length
    fireEvent.submit(screen.getByRole('button', { name: '继续' }).closest('form') as HTMLFormElement)

    await waitFor(() => expect(recorder.all.filter(entry => entry === 'GET /api/v1/accounts').length).toBeGreaterThan(before))
    expect(screen.queryByRole('heading', { name: '连接邮箱' })).not.toBeInTheDocument()
  })

  it('refreshes the feed after a message is sent and closes the composer', async () => {
    const recorder = await boot()
    fireEvent.click(screen.getByRole('button', { name: '写邮件' }))
    fireEvent.change(await screen.findByLabelText('收件人'), { target: { value: 'a@example.com' } })
    const before = recorder.all.length
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))

    await waitFor(() => expect(screen.queryByLabelText('收件人')).not.toBeInTheDocument())
    // The sent copy shows up in the feed only if it is reloaded.
    expect(recorder.all.slice(before).some(entry => entry.startsWith('GET /api/v1/messages?'))).toBe(true)
  })

  it('lets the composer be abandoned without sending', async () => {
    const recorder = await boot()
    fireEvent.click(screen.getByRole('button', { name: '写邮件' }))
    await screen.findByLabelText('收件人')
    fireEvent.click(screen.getByRole('button', { name: '关闭' }))
    await waitFor(() => expect(screen.queryByLabelText('收件人')).not.toBeInTheDocument())
    expect(recorder.writes).toHaveLength(0)
  })

  // Below the md breakpoint the three panes are shown one at a time, and the only
  // way between them is these two buttons. Which pane is current is carried in a
  // class, so it is asserted there rather than through visibility.
  it('moves between the folder list, the feed and the reading pane on a narrow screen', async () => {
    await boot()
    const aside = screen.getByRole('button', { name: /All Inboxes/ }).closest('aside') as HTMLElement
    const feed = screen.getByLabelText('邮件列表').closest('section') as HTMLElement
    expect(feed.className).toContain('flex')
    expect(aside.className).toContain('hidden')

    fireEvent.click(screen.getByRole('button', { name: '打开文件夹' }))
    await waitFor(() => expect(aside.className).toContain('flex'))
    expect(feed.className).toContain('hidden')

    // Choosing a folder hands the screen back to the feed.
    fireEvent.click(screen.getByRole('button', { name: /All Inboxes/ }))
    await waitFor(() => expect(feed.className).toContain('flex'))

    // Opening mail hands it to the reading pane, and the back button returns.
    fireEvent.click(screen.getByRole('button', { name: /第一封/ }))
    await screen.findByRole('button', { name: '回复' })
    expect(feed.className).toContain('hidden')
    fireEvent.click(screen.getByRole('button', { name: '返回列表' }))
    await waitFor(() => expect(feed.className).toContain('flex'))
  })
})

describe('mail actions brought over from the Mac app', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    FakeSocket.instances = []
    vi.unstubAllGlobals()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  async function openFirst(options: Options = {}) {
    const recorder = stubAPI(options)
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: /第一封/ }))
    await screen.findByRole('button', { name: '回复' })
    return recorder
  }

  it('moves the open message to the trash and takes it off the list', async () => {
    const recorder = await openFirst()
    fireEvent.click(within(screen.getByRole('main')).getByRole('button', { name: '移到废纸篓' }))
    expect(screen.queryByRole('button', { name: /第一封/ })).not.toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent('已移到废纸篓')
    await endTheWait()
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ url: '/api/v1/messages/batch', body: { ids: [1], trash: true } }))
  })

  it('marks a read message unread from the reading pane', async () => {
    const recorder = await openFirst()
    fireEvent.click(within(screen.getByRole('main')).getByRole('button', { name: '标为未读' }))
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ url: '/api/v1/messages/1', body: { is_read: false } }))
  })

  it('moves a message into a folder of its own account', async () => {
    const recorder = await openFirst()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    fireEvent.click(screen.getByRole('menuitem', { name: '移动到…' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: '已发送' }))
    expect(await screen.findByRole('status')).toHaveTextContent('已移到「已发送」')
    expect(screen.queryByRole('button', { name: /第一封/ })).not.toBeInTheDocument()
    await endTheWait()
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ url: '/api/v1/messages/batch', body: { ids: [1], mailbox_id: 12 } }))
  })

  it('acts on a row from its hover actions without opening it', async () => {
    const recorder = stubAPI()
    render(<App />)
    const row = (await screen.findByRole('button', { name: /第二封/ })).closest('[role="listitem"]') as HTMLElement
    fireEvent.click(within(row).getByRole('button', { name: '收藏' }))
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ url: '/api/v1/messages/2', body: { is_starred: true } }))
    expect(recorder.all.some(line => line === 'GET /api/v1/messages/2')).toBe(false)
  })

  it('narrows the view with the filter chips and keeps mark-all-read on the same set', async () => {
    const recorder = stubAPI({ page: () => ({ items: [message(1, '第一封', { is_read: false })], unread_total: 1 }) })
    render(<App />)
    await screen.findByRole('button', { name: /第一封/ })
    fireEvent.click(screen.getByRole('radio', { name: '有附件' }))
    await waitFor(() => expect(lastFeed(recorder).get('has_attachments')).toBe('true'))
    fireEvent.click(screen.getByRole('radio', { name: /未读/ }))
    await waitFor(() => expect(lastFeed(recorder).get('is_read')).toBe('false'))
    expect(lastFeed(recorder).get('has_attachments')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '全部已读' }))
    await waitFor(() => expect(recorder.all.some(line => line.startsWith('POST /api/v1/messages/mark-read?') && line.includes('is_read=false'))).toBe(true))
  })

  it('opens 写邮件 as a new message even while a message is open', async () => {
    await openFirst()
    fireEvent.click(within(screen.getByRole('complementary')).getByRole('button', { name: /写邮件/ }))
    expect(await screen.findByLabelText('收件人')).toHaveValue('')
    expect(screen.getByLabelText('主题')).toHaveValue('')
  })

  it('answers with reply all and forward from the reading pane', async () => {
    await openFirst()
    fireEvent.click(screen.getByRole('button', { name: '转发' }))
    expect(await screen.findByLabelText('主题')).toHaveValue('Fwd: 第一封')
    expect(screen.getByLabelText('收件人')).toHaveValue('')
  })

  // 2026-12-28 C1-03: a forward opened before the message was there went without its files, and nothing said so.
  it('waits for the original before it forwards', async () => {
    let state = 'pending'
    const file = { id: 5, message_id: 1, filename: '报价.pdf', content_type: 'application/pdf', size_bytes: 10, content_id: '' }
    await openFirst({ detail: id => json({ message: message(id, `主题 ${id}`, { body_state: state, body_text: state === 'ready' ? '全文' : undefined }), attachments: state === 'ready' ? [file] : [] }) })
    fireEvent.click(screen.getByRole('button', { name: '转发' }))
    expect(await screen.findByText('原邮件的正文和附件还没有取到，请稍后再转发')).toBeInTheDocument()
    expect(screen.queryByLabelText('主题')).not.toBeInTheDocument()
    state = 'ready'
    fireEvent.click(screen.getByRole('button', { name: '转发' }))
    expect(await screen.findByLabelText('主题')).toHaveValue('Fwd: 第一封')
    expect(within(screen.getByRole('list', { name: '随信附件' })).getByText(/报价\.pdf/)).toBeInTheDocument()
    expect((screen.getByPlaceholderText('写点什么…') as HTMLTextAreaElement).value).toContain('全文')
  })

  // Second review of 2026-12-28, N-41: Gmail and Outlook give ordinary attachments a Content-ID, and Apple Mail shows a PDF
  // inline. Only what the text shows as a picture is left out.
  it('forwards every file but the pictures of the text', async () => {
    const file = (id: number, filename: string, content_id = '') => ({ id, message_id: 1, filename, content_type: 'application/octet-stream', size_bytes: 10, content_id, fetch_state: 'ready' })
    await openFirst({ detail: id => json({
      message: message(id, `主题 ${id}`, { body_state: 'ready', body_text: '全文', body_html: '<p>全文 <img src="cid:logo@x"></p>' }),
      attachments: [file(5, '报价.pdf', '<f_abc123>'), file(6, 'logo.png', '<logo@x>'), file(7, '合同.docx')],
    }) })
    fireEvent.click(screen.getByRole('button', { name: '转发' }))
    const list = await screen.findByRole('list', { name: '随信附件' })
    expect(within(list).getAllByRole('listitem').map(item => item.textContent)).toEqual([expect.stringContaining('报价.pdf'), expect.stringContaining('合同.docx')])
  })

  // N-22: the forward came when a reply was being written, and the window called itself one.
  it('does not turn a reply that was opened meanwhile into the forward', async () => {
    let answer: ((response: Response) => void) | undefined
    let asked = 0
    await openFirst({ detail: id => {
      const ready = json({ message: message(id, `主题 ${id}`, { body_state: 'ready', body_text: '全文' }), attachments: [] })
      asked++
      return asked === 1 ? json({ message: message(id, `主题 ${id}`, { body_state: 'pending' }), attachments: [] }) : new Promise<Response>(resolve => { answer = () => resolve(ready) }) as unknown as Response
    } })
    fireEvent.click(screen.getByRole('button', { name: '转发' }))
    await waitFor(() => expect(asked).toBe(2))
    fireEvent.click(screen.getByRole('button', { name: '回复' }))
    expect(await screen.findByLabelText('主题')).toHaveValue('Re: 第一封')
    await act(async () => { answer!(json({})); await Promise.resolve() })
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(screen.getByRole('heading', { name: '回复' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { name: '转发' })).not.toBeInTheDocument()
  })

  it('runs the reply, unread and trash shortcuts on the open message', async () => {
    const recorder = await openFirst()
    fireEvent.keyDown(window, { key: 'u' })
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ body: { is_read: false } }))
    fireEvent.keyDown(window, { key: '#' })
    expect(screen.getByRole('status')).toHaveTextContent('已移到废纸篓')
    await endTheWait()
    await waitFor(() => expect(recorder.writes.at(-1)).toMatchObject({ body: { ids: [1], trash: true } }))
  })

  it('shows a mailbox tag on rows of the tagged account', async () => {
    localStorage.setItem('nexusmail.preferences', JSON.stringify({ accountTags: { '1': '公司' } }))
    stubAPI()
    render(<App />)
    const row = (await screen.findByRole('button', { name: /第一封/ }))
    expect(within(row).getByText('公司')).toBeInTheDocument()
  })
})
