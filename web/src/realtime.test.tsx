import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'

class FakeSocket {
  static instances: FakeSocket[] = []
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onclose: (() => void) | null = null
  closed = false
  constructor(public url: string) { FakeSocket.instances.push(this) }
  close() { this.closed = true }
  emit(type: string, data: Record<string, unknown> = {}) { this.onmessage?.({ data: JSON.stringify({ type, sequence: 1, occurred_at: Date.now(), data }) }) }
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

const account = { id: 1, email: 'mail@example.com', display_name: 'Mail', provider: 'qq', status: 'connected' }

function message(id: number, subject: string) {
  return {
    id, account_id: 1, direction: 'incoming', subject, sender: 'Sender <sender@example.com>',
    recipients: 'mail@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: 'preview',
    body_state: 'ready', received_at: Date.now(), is_read: false, is_starred: false, has_attachments: false,
  }
}

describe('realtime mail delivery', () => {
  // Without teardown every render's aside stays in the document, and landmark
  // queries meant for the current app resolve to the oldest stale one.
  afterEach(cleanup)

  beforeEach(() => {
    sessionStorage.clear()
    FakeSocket.instances = []
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  function stubAPI(messages: () => unknown[]) {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts?') || url === '/api/v1/accounts') return json({ items: [account] })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url.startsWith('/api/v1/messages')) return json({ items: messages() })
      return json({})
    }))
  }

  it('renders a message pushed over the socket without a manual refresh', async () => {
    let inbox: unknown[] = []
    stubAPI(() => inbox)
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    await act(async () => { FakeSocket.instances[0].onopen?.() })

    inbox = [message(1, 'Instant delivery')]
    await act(async () => { FakeSocket.instances[0].emit('NEW_EMAIL') })

    expect(await screen.findByText('Instant delivery')).toBeInTheDocument()
  })

  // A frame that is not JSON should never arrive: the server writes json.Marshal
  // output and the keepalive is a ping the browser answers without surfacing it
  // here. But an unhandled throw in onmessage drops the resync that frame was
  // about to schedule, so the socket has to keep working across a bad one.
  it('survives a frame that is not JSON and still delivers the next event', async () => {
    let inbox: unknown[] = []
    stubAPI(() => inbox)
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    const socket = FakeSocket.instances[0]
    await act(async () => { socket.onopen?.() })

    await act(async () => { socket.onmessage?.({ data: 'not json at all' }) })
    await act(async () => { socket.onmessage?.({ data: '{"truncated":' }) })

    inbox = [message(1, 'Arrived after the bad frame')]
    await act(async () => { socket.emit('NEW_EMAIL') })

    expect(await screen.findByText('Arrived after the bad frame')).toBeInTheDocument()
    expect(socket.closed).toBe(false)
  })

  // Valid JSON that is not an envelope reaches the type check, which must not
  // throw on a missing type either.
  it('ignores a well-formed frame that carries no event type', async () => {
    stubAPI(() => [])
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    const socket = FakeSocket.instances[0]

    await act(async () => { socket.onmessage?.({ data: 'null' }) })
    await act(async () => { socket.onmessage?.({ data: '{"sequence":1}' }) })

    expect(socket.closed).toBe(false)
  })

  it('keeps a single socket alive across view changes so no event is missed', async () => {
    stubAPI(() => [message(1, 'Existing mail')])
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    expect(await screen.findByText('Existing mail')).toBeInTheDocument()

    // Selecting an account rebuilds the message loader; the socket must survive.
    // The row is named by its title line only — the address no longer repeats as a
    // sublabel — so it is scoped to the sidebar landmark, where 'Mail' is unique.
    await act(async () => { within(screen.getByRole('complementary')).getByRole('button', { name: 'Mail' }).click() })
    await waitFor(() => expect(screen.getByRole('heading', { name: 'Mail' })).toBeInTheDocument())

    expect(FakeSocket.instances).toHaveLength(1)
    expect(FakeSocket.instances[0].closed).toBe(false)
  })

  // The account list is the only carrier of status, and the client re-reads it on
  // mount and on ACCOUNT_STATUS. Measured against the running gateway, 60s with no
  // interaction produced exactly one account read (the mount) and zero
  // ACCOUNT_STATUS frames, so a page that snapshotted a transient status kept that
  // dot until a manual reload — which is how both accounts read as offline for
  // twelve minutes after a container restart while the server held 'connected'.
  // A session transition is sent once, so a socket that was down for it has to
  // resync on open instead of waiting for the next event.
  it('re-reads the account list when the socket opens so a transient status recovers', async () => {
    let accountReads = 0
    let status = 'connecting'
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts')) { accountReads++; return json({ items: [{ ...account, status }] }) }
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [] })
      return json({})
    }))
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))

    // The mount read landed while the account was still connecting: offline dot.
    await waitFor(() => expect(dotClass()).toContain('bg-white/30'))
    expect(accountReads).toBe(1)

    // The server has finished connecting by the time the socket is up. Nothing but
    // the resync on open can tell this client that.
    status = 'connected'
    await act(async () => { FakeSocket.instances[0].onopen?.() })
    await waitFor(() => expect(dotClass()).toContain('bg-emerald-300'))
  })

  it('takes a folder deleted at the provider out of the sidebar and off the screen', async () => {
    const box = (id: number, role: string, name: string) => ({ id, account_id: 1, remote_name: name, display_name: name, role, sync_mode: 'periodic' })
    let folders = [box(1, 'inbox', 'INBOX'), box(2, '', 'Projects')]
    const lists: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts') && !url.includes('/mailboxes')) return json({ items: [account] })
      if (url.includes('/mailboxes')) return json({ items: folders })
      if (url.startsWith('/api/v1/messages')) { lists.push(url); return json({ items: [] }) }
      return json({})
    }))
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    const sidebar = within(screen.getByRole('complementary'))
    await act(async () => { (await sidebar.findByRole('button', { name: 'Mail' })).click() })
    await act(async () => { (await sidebar.findByRole('button', { name: /Projects/ })).click() })
    await waitFor(() => expect(lists.at(-1)).toContain('mailbox_id=2'))

    folders = folders.slice(0, 1)
    await act(async () => { FakeSocket.instances[0].emit('MESSAGE_UPDATED', { bulk: true, account_id: 1, mailbox_id: 2, mailbox_removed: true }) })
    await waitFor(() => expect(sidebar.queryByRole('button', { name: /Projects/ })).not.toBeInTheDocument())
    await waitFor(() => expect(lists.at(-1)).not.toContain('mailbox_id=2'))
  })

  // The other half of the same contract: once the gateway does report the account
  // is back, the dot has to follow without a reload.
  it('turns the connection dot green when the gateway reports a status change', async () => {
    let status = 'connecting'
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts')) return json({ items: [{ ...account, status }] })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [] })
      return json({})
    }))
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    const socket = FakeSocket.instances[0]
    await act(async () => { socket.onopen?.() })
    await waitFor(() => expect(dotClass()).toContain('bg-white/30'))

    status = 'connected'
    await act(async () => { socket.emit('ACCOUNT_STATUS') })

    await waitFor(() => expect(dotClass()).toContain('bg-emerald-300'))
  })
})

// 2026-12-28 C1-05: a session that ran out overnight left yesterday's inbox on screen. The refused
// handshake reads as a server that is down, and nothing else was ever asked.
describe('a connection that does not come back', () => {
  const noticeText = /和服务器的连接断开了/

  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    FakeSocket.instances = []
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.useFakeTimers({ shouldAdvanceTime: true })
  })
  afterEach(() => { cleanup(); vi.useRealTimers() })

  // answer is what the server says to a request; null is a server that cannot be reached.
  function stub(answer: { status: number | null }) {
    const reads = { accounts: 0, messages: 0 }
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url === '/api/v1/accounts') reads.accounts++
      if (url.startsWith('/api/v1/messages')) reads.messages++
      if (answer.status === null) throw new TypeError('Failed to fetch')
      if (answer.status !== 200) return json({ error: { code: 'refused', message: 'refused' } }, answer.status)
      if (url === '/api/v1/accounts') return json({ items: [account] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [message(1, 'Yesterday')] })
      return json({ items: [] })
    }))
    return reads
  }
  async function open() {
    render(<App />)
    await waitFor(() => expect(FakeSocket.instances).toHaveLength(1))
    await act(async () => { FakeSocket.instances[0].onopen?.() })
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(await screen.findByText('Yesterday')).toBeInTheDocument()
  }
  // drop closes the newest socket and lets the next attempt start.
  async function drop(waitMs: number) {
    await act(async () => { FakeSocket.instances.at(-1)!.onclose?.() })
    await act(async () => { await vi.advanceTimersByTimeAsync(waitMs) })
  }

  it('goes to the login screen when the session is what ended', async () => {
    const answer = { status: 200 as number | null }
    stub(answer)
    await open()
    answer.status = 401
    await drop(300)
    // The drop alone may be a redeploy: nobody is signed out for it.
    expect(screen.getByText('Yesterday')).toBeInTheDocument()
    await drop(600)
    expect(await screen.findByLabelText('API Key')).toBeInTheDocument()
    expect(screen.queryByText('Yesterday')).not.toBeInTheDocument()
  })

  it('says so after a few seconds and takes it back once connected', async () => {
    stub({ status: 200 })
    await open()
    await drop(300)
    expect(screen.queryByText(noticeText)).not.toBeInTheDocument()
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000) })
    expect(screen.getByText(noticeText)).toBeInTheDocument()
    await act(async () => { FakeSocket.instances.at(-1)!.onopen?.() })
    expect(screen.queryByText(noticeText)).not.toBeInTheDocument()
  })

  it('asks until the server answers, and then not again for the same outage', async () => {
    const answer = { status: 200 as number | null }
    const reads = stub(answer)
    await open()
    const before = reads.accounts
    answer.status = null
    await drop(300)
    await drop(600)
    await drop(1_100)
    expect(reads.accounts).toBe(before + 2)
    answer.status = 502
    await drop(2_100)
    expect(reads.accounts).toBe(before + 3)
    // Reached, and the session stands: only the socket is refused. Asking on would keep the session alive for ever.
    answer.status = 200
    await drop(4_100)
    await drop(8_100)
    await drop(10_100)
    expect(reads.accounts).toBe(before + 4)
    expect(screen.getByText('Yesterday')).toBeInTheDocument()
  })

  it('asks again and reads the list when the page is looked at after a quiet while', async () => {
    const reads = stub({ status: 200 })
    await open()
    const before = { ...reads }
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')); await vi.advanceTimersByTimeAsync(200) })
    expect(reads).toEqual(before)
    await act(async () => { await vi.advanceTimersByTimeAsync(61_000) })
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')); await vi.advanceTimersByTimeAsync(200) })
    expect(reads).toEqual({ accounts: before.accounts + 1, messages: before.messages + 1 })
  })

  it('reconnects at once when the network is back', async () => {
    stub({ status: 200 })
    await open()
    for (const wait of [300, 600, 1_100, 2_100, 4_100, 8_100]) await drop(wait)
    await act(async () => { FakeSocket.instances.at(-1)!.onclose?.() })
    const sockets = FakeSocket.instances.length
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(FakeSocket.instances).toHaveLength(sockets + 1)
  })
})

// The connection dot is the first span in the account row: the NavItem icon.
function dotClass() {
  const spans = Array.from(screen.getByRole('complementary').querySelectorAll('span'))
    .filter(span => span.className.includes('w-2.5') && span.className.includes('rounded-full'))
  return spans[0]?.className ?? ''
}
