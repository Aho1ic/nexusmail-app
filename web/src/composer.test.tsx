import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'

class FakeSocket {
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onclose: (() => void) | null = null
  constructor(public url: string) { /* no-op */ }
  close() { /* no-op */ }
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

const account = { id: 1, email: 'mail@example.com', display_name: 'Mail', provider: 'qq', status: 'connected' }
const second = { id: 2, email: 'other@example.com', display_name: 'Other', provider: 'qq', status: 'connected' }

function draft(id: number, revision: number) {
  return {
    id, account_id: 1, to: '[]', cc: '[]', bcc: '[]', subject: '', body_text: '',
    status: 'draft', remote_sync_state: 'dirty', revision, attempt_count: 0,
    created_at: 0, updated_at: 0,
  }
}

describe('the composer persists exactly one draft', () => {
  afterEach(cleanup)

  let created: number
  let createdBodies: Record<string, unknown>[]
  let updates: string[]
  let sent: number[]
  // Resolves the pending createDraft response, so a test can hold the create in
  // flight while it types again — which is what produced two drafts.
  let releaseCreate: (() => void) | null
  let accounts: typeof account[]
  // The draft another device has sent or deleted.
  let gone: number
  let failCreate: boolean

  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    sessionStorage.clear()
    localStorage.clear()
    created = 0
    createdBodies = []
    updates = []
    sent = []
    releaseCreate = null
    gone = 0
    failCreate = false
    accounts = [account]
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = (init?.method ?? 'GET').toUpperCase()
      if (url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url === '/api/v1/drafts' && method === 'POST' && failCreate) return json({ error: { code: 'internal', message: 'down' } }, 500)
      if (url === '/api/v1/drafts' && method === 'POST') {
        created++
        createdBodies.push(JSON.parse(String(init?.body)))
        const id = 100 + created
        if (releaseCreate) {
          await new Promise<void>(resolve => { releaseCreate = resolve })
        }
        return json(draft(id, 1), 201)
      }
      const patch = url.match(/^\/api\/v1\/drafts\/(\d+)$/)
      if (patch && method === 'PATCH' && Number(patch[1]) === gone) return json({ error: { code: 'not_found', message: 'not found' } }, 404)
      if (patch && method === 'PATCH') {
        const revision = Number(new Headers(init?.headers).get('If-Match')?.replace(/"/g, '') ?? '0')
        updates.push(`${patch[1]}@${revision}`)
        return json(draft(Number(patch[1]), revision + 1))
      }
      const send = url.match(/^\/api\/v1\/drafts\/(\d+)\/send$/)
      if (send) { sent.push(Number(send[1])); return json({ id: Number(send[1]), status: 'queued' }, 202) }
      if (url.startsWith('/api/v1/messages')) return json({ items: [], unread_total: 0 })
      return json({})
    }))
  })

  afterEach(() => vi.useRealTimers())

  async function openComposer() {
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: '写邮件' }))
    return await screen.findByLabelText('收件人')
  }

  it('creates one draft and then updates it across consecutive edits', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })

    // First autosave: a create.
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    // Second autosave after another edit must be an update of the same draft.
    fireEvent.change(to, { target: { value: 'b@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(updates).toEqual(['101@1']))
    expect(created).toBe(1)
  })

  it('does not create a second draft when an edit lands while the create is in flight', async () => {
    // This is the regression: the autosave closure captured draft === null, so a
    // second edit that fired before the first create resolved POSTed again and
    // orphaned the first draft on the server and on the provider.
    releaseCreate = () => undefined
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    // The create is now parked. Type again and let the next autosave fire.
    fireEvent.change(to, { target: { value: 'ab@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)

    // Release the create; the queued save must resolve into an update.
    const release = releaseCreate as unknown as () => void
    release()
    await waitFor(() => expect(updates).toEqual(['101@1']))
    expect(created).toBe(1)
  })

  // 2026-12-18 R04: the server keeps the account a draft was created on, and the
  // send goes out from it, so the picker cannot move while the create is in flight
  // and afterwards shows the stored account.
  it('locks the account picker from the first save on', async () => {
    accounts = [account, second]
    releaseCreate = () => undefined
    const to = await openComposer()
    const picker = within(screen.getByRole('dialog', { name: '新邮件' })).getByRole('combobox') as HTMLSelectElement
    expect(picker.value).toBe('1')
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    await waitFor(() => expect(picker.disabled).toBe(true))
    expect(createdBodies[0].account_id).toBe(1)

    const release = releaseCreate as unknown as () => void
    release()
    await waitFor(() => expect(picker.disabled).toBe(true))
    expect(picker.value).toBe('1')
  })

  it('sends the draft it just saved rather than creating another one', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    fireEvent.change(to, { target: { value: 'c@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))

    await waitFor(() => expect(sent).toEqual([101]))
    expect(created).toBe(1)
    expect(updates).toEqual(['101@1'])
  })

  // The autosave runs two seconds after the last edit, and closing the composer
  // unmounted it with that timer pending: whatever was typed in the last two seconds —
  // or the whole message, for a quick compose — was discarded without a trace.
  it('saves what was typed inside the autosave window when the composer is closed', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    fireEvent.change(screen.getByPlaceholderText('写点什么…'), { target: { value: 'Long body the user just typed' } })
    await vi.advanceTimersByTimeAsync(1000)

    fireEvent.click(within(screen.getByRole('dialog', { name: '新邮件' })).getByRole('button', { name: '关闭' }))

    await waitFor(() => expect(created).toBe(1))
    expect(createdBodies[0]).toMatchObject({ to: ['a@example.com'], body_text: 'Long body the user just typed' })
    // The flush replaces the pending autosave rather than adding to it.
    await vi.advanceTimersByTimeAsync(3000)
    expect(created).toBe(1)
    expect(updates).toEqual([])
  })

  it('updates the saved draft with the last edit when closed with Escape', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    fireEvent.change(to, { target: { value: 'b@example.com' } })
    fireEvent.keyDown(window, { key: 'Escape' })

    await waitFor(() => expect(updates).toEqual(['101@1']))
    expect(created).toBe(1)
  })

  // Sending the same mail twice is worse than one more click: the send stops, with the text kept.
  it('keeps the text and stops the send when the draft was sent or deleted elsewhere', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    gone = 101
    fireEvent.change(to, { target: { value: 'b@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText(/已在别处发出或删除，内容已另存为新草稿/)).toBeInTheDocument()
    expect(createdBodies[1].to).toEqual(['b@example.com'])
    expect(sent).toEqual([])

    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([102]))
    expect(created).toBe(2)
  })

  it('stops the send even when an autosave found the draft gone, and says so until then', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    gone = 101
    fireEvent.change(to, { target: { value: 'b@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(2))
    fireEvent.change(to, { target: { value: 'c@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(updates).toEqual(['102@1']))
    expect(screen.getByText(/已在别处发出或删除/)).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await vi.advanceTimersByTimeAsync(100)
    expect(sent).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([102]))
  })

  it('stops a send that waited behind the autosave finding the draft gone', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    gone = 101
    releaseCreate = () => undefined
    fireEvent.change(to, { target: { value: 'b@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(2))
    // The new draft is on its way when the person clicks.
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await vi.advanceTimersByTimeAsync(50)
    const release = releaseCreate as () => void
    releaseCreate = null
    release()
    expect(await screen.findByText(/已在别处发出或删除/)).toBeInTheDocument()
    await vi.advanceTimersByTimeAsync(100)
    expect(sent).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([102]))
  })

  it('does not take the new draft for made when it could not be stored', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    gone = 101
    failCreate = true
    fireEvent.change(to, { target: { value: 'b@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText('down')).toBeInTheDocument()
    failCreate = false
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText(/已在别处发出或删除，内容已另存为新草稿/)).toBeInTheDocument()
    expect(sent).toEqual([])
  })

  it('does not save on close when nothing changed since the last save', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    fireEvent.click(within(screen.getByRole('dialog', { name: '新邮件' })).getByRole('button', { name: '关闭' }))
    await vi.advanceTimersByTimeAsync(3000)

    expect(created).toBe(1)
    expect(updates).toEqual([])
  })

  it('does not park an empty draft when an untouched composer is closed', async () => {
    await openComposer()
    fireEvent.click(within(screen.getByRole('dialog', { name: '新邮件' })).getByRole('button', { name: '关闭' }))
    await vi.advanceTimersByTimeAsync(3000)

    expect(created).toBe(0)
  })

  it('does not revive a sent draft when the composer goes away after sending', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))

    await waitFor(() => expect(sent).toEqual([101]))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
    await vi.advanceTimersByTimeAsync(3000)
    expect(created).toBe(1)
    expect(updates).toEqual([])
  })

  it('sends without a prior autosave by creating the draft once', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))

    await waitFor(() => expect(sent).toEqual([101]))
    // The pending autosave must not fire a second create after the send.
    await vi.advanceTimersByTimeAsync(3000)
    expect(created).toBe(1)
  })
})
