import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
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

// The fields of a save as the server gives them back.
function stored(body: unknown) {
  const input = JSON.parse(String(body))
  return { to: JSON.stringify(input.to), cc: JSON.stringify(input.cc), bcc: JSON.stringify(input.bcc), subject: input.subject, body_text: input.body_text }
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
  // The next draft is stored, and the answer that says so is lost on the way.
  let loseCreate: boolean
  // What the server has of each draft: another window can have changed it.
  let drafts: Map<number, ReturnType<typeof draft>>
  let files: { id: number; filename: string }[]
  let sentRevisions: (string | null)[]
  // The answer to the next save, when a test has something to say about it.
  let answerUpdate: (() => Promise<Response>) | null
  // The session has ended on the server.
  let signedOut: boolean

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
    loseCreate = false
    drafts = new Map()
    files = []
    sentRevisions = []
    answerUpdate = null
    signedOut = false
    accounts = [account]
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = (init?.method ?? 'GET').toUpperCase()
      if (url === '/api/v1/auth/session' && method === 'POST') { signedOut = false; return json({ csrf_token: 'new-csrf', expires_at: 0 }, 201) }
      if (signedOut) return json({ error: { code: 'authentication_required', message: 'authentication required' } }, 401)
      if (url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url === '/api/v1/drafts' && method === 'POST' && failCreate) return json({ error: { code: 'internal', message: 'down' } }, 500)
      if (url === '/api/v1/drafts' && method === 'GET') return json({ items: [...drafts.values()] })
      if (url === '/api/v1/drafts' && method === 'POST') {
        created++
        createdBodies.push(JSON.parse(String(init?.body)))
        const id = 100 + created
        if (releaseCreate) {
          await new Promise<void>(resolve => { releaseCreate = resolve })
        }
        drafts.set(id, { ...draft(id, 1), updated_at: Date.now(), ...stored(init?.body) })
        if (loseCreate) { loseCreate = false; throw new TypeError('Failed to fetch') }
        return json(drafts.get(id), 201)
      }
      const patch = url.match(/^\/api\/v1\/drafts\/(\d+)$/)
      if (patch && method === 'PATCH' && Number(patch[1]) === gone) return json({ error: { code: 'not_found', message: 'not found' } }, 404)
      if (patch && method === 'PATCH') {
        const revision = Number(new Headers(init?.headers).get('If-Match')?.replace(/"/g, '') ?? '0')
        updates.push(`${patch[1]}@${revision}`)
        if (answerUpdate) { const answer = answerUpdate; answerUpdate = null; return answer() }
        drafts.set(Number(patch[1]), { ...draft(Number(patch[1]), revision + 1), ...stored(init?.body) })
        return json(drafts.get(Number(patch[1])))
      }
      if (patch && method === 'GET') return json({ draft: drafts.get(Number(patch[1])), attachments: files })
      const send = url.match(/^\/api\/v1\/drafts\/(\d+)\/send$/)
      if (send) { sentRevisions.push(new Headers(init?.headers).get('If-Match')); sent.push(Number(send[1])); return json({ id: Number(send[1]), status: 'queued' }, 202) }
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

  const closeButton = () => within(screen.getByRole('dialog', { name: '新邮件' })).getByRole('button', { name: '关闭' })
  const bodyField = () => screen.getByPlaceholderText('写点什么…')

  // 2026-12-28 C1-01: the server refuses a draft with such a recipient whole, and the text went with it.
  it('stores the text beside a recipient that is not written out, and does not send without them', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: '张三, "Doe, John" <john@example.com>' } })
    fireEvent.change(bodyField(), { target: { value: '写了很久的正文' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    expect(createdBodies[0]).toMatchObject({ to: ['"Doe, John" <john@example.com>'], body_text: '写了很久的正文' })
    expect(await screen.findByText('已保存，但不含没写完的收件人：张三')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText('收件人没有写完整：张三')).toBeInTheDocument()
    expect(sent).toEqual([])
    fireEvent.keyDown(window, { key: 'Escape' })
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
  })

  it('stays open and asks when what was typed cannot be stored', async () => {
    await openComposer()
    failCreate = true
    fireEvent.change(bodyField(), { target: { value: '写了很久的正文' } })
    await vi.advanceTimersByTimeAsync(2100)
    expect(await screen.findByText('没有保存：down')).toBeInTheDocument()
    fireEvent.click(closeButton())
    const question = await screen.findByRole('alertdialog', { name: '内容没有保存' })
    expect(bodyField()).toHaveValue('写了很久的正文')
    fireEvent.click(within(question).getByRole('button', { name: '继续编辑' }))
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    // The server is back: the next attempt closes, with the text stored.
    failCreate = false
    fireEvent.click(closeButton())
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
    expect(createdBodies).toMatchObject([{ body_text: '写了很久的正文' }])
  })

  it('tries again by itself, and gives the text up only when told to', async () => {
    await openComposer()
    failCreate = true
    fireEvent.change(bodyField(), { target: { value: 'first' } })
    await vi.advanceTimersByTimeAsync(2100)
    await screen.findByText('没有保存：down')
    failCreate = false
    // Ten seconds, and the pause every save waits for.
    await act(async () => { await vi.advanceTimersByTimeAsync(10100) })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    failCreate = true
    gone = 101
    fireEvent.change(bodyField(), { target: { value: 'second' } })
    fireEvent.click(closeButton())
    fireEvent.click(within(await screen.findByRole('alertdialog')).getByRole('button', { name: '放弃并关闭' }))
    expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument()
    failCreate = false
    await vi.advanceTimersByTimeAsync(15000)
    expect(created).toBe(1)
  })

  it('finds the draft whose first answer was lost, instead of storing it twice', async () => {
    const to = await openComposer()
    // Somebody's own draft with the same words, from last week.
    drafts.set(50, { ...draft(50, 1), to: '["a@example.com"]', body_text: '', updated_at: Date.now() - 7 * 86400000 })
    loseCreate = true
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await screen.findByText('没有保存：Failed to fetch')
    fireEvent.change(bodyField(), { target: { value: 'and more' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(drafts.get(101)?.body_text).toBe('and more'))
    expect(created).toBe(1)
    expect(updates).toEqual(['101@1'])
    expect(drafts.get(50)?.body_text).toBe('')
  })

  // 2026-12-28 C1-02: closed while it was being sent, a mail that failed looked sent.
  it('stays open while a send is under way', async () => {
    releaseCreate = () => undefined
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(created).toBe(1))
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(await screen.findByText('正在发送，完成后会自动关闭')).toBeInTheDocument()
    ;(releaseCreate as unknown as () => void)()
    await waitFor(() => expect(sent).toEqual([101]))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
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

  it('asks once when a file is spoken of and none is there, and sends on a word', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    fireEvent.change(screen.getByPlaceholderText('写点什么…'), { target: { value: '确认单见附件。' } })
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    const question = screen.getByRole('alertdialog', { name: '没有添加附件' })
    expect(question).toHaveTextContent('信里写了“见附件”，但没有添加附件')
    await vi.advanceTimersByTimeAsync(3000)
    expect(sent).toEqual([])
    // Without the words there is nothing left to ask.
    fireEvent.change(screen.getByPlaceholderText('写点什么…'), { target: { value: '确认单稍后再发。' } })
    expect(screen.queryByRole('alertdialog', { name: '没有添加附件' })).not.toBeInTheDocument()
    fireEvent.change(screen.getByPlaceholderText('写点什么…'), { target: { value: '确认单见附件。' } })
    fireEvent.click(screen.getByRole('button', { name: '直接发送' }))
    await waitFor(() => expect(sent).toEqual([101]))
  })

  // Second review of 2026-12-28, N-01: the save was under way, so the window took the text for stored and went; then the
  // server refused it.
  it('waits for a save that is under way before it closes, and stays when that fails', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    let answer: ((response: Response) => void) | undefined
    answerUpdate = () => new Promise<Response>(resolve => { answer = resolve })
    fireEvent.change(bodyField(), { target: { value: '写了很久的正文' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(updates).toHaveLength(1))
    fireEvent.click(closeButton())
    await vi.advanceTimersByTimeAsync(50)
    expect(screen.getByRole('dialog', { name: '新邮件' })).toBeInTheDocument()
    // While it is on its way out nothing can be sent: what came of it could not be said.
    expect(screen.getByRole('button', { name: /发送/ })).toBeDisabled()

    answerUpdate = async () => json({ error: { code: 'internal', message: 'down' } }, 500)
    answer!(json({ error: { code: 'internal', message: 'down' } }, 500))
    expect(await screen.findByRole('alertdialog', { name: '内容没有保存' })).toBeInTheDocument()
    expect(bodyField()).toHaveValue('写了很久的正文')

    // Sending takes the question away: "give up and close" beside a mail that is going out would be a lie.
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    await waitFor(() => expect(sent).toEqual([101]))
    expect(drafts.get(101)?.body_text).toBe('写了很久的正文')
  })

  it('closes with the save that was under way, without another', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    let answer: ((response: Response) => void) | undefined
    answerUpdate = () => new Promise<Response>(resolve => { answer = resolve })
    fireEvent.change(bodyField(), { target: { value: 'typed' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(updates).toHaveLength(1))
    fireEvent.click(closeButton())
    answer!(json(draft(101, 2)))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
    await vi.advanceTimersByTimeAsync(3000)
    expect(updates).toHaveLength(1)
  })

  // N-20: a file added in another window went to whoever this one names, and nobody was told.
  it('does not send a file this window does not show', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    files = [{ id: 31, filename: '合同.pdf' }]
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText('这封草稿还带有附件：合同.pdf。请核对后再点发送')).toBeInTheDocument()
    expect(within(screen.getByRole('list', { name: '随信附件' })).getByText(/合同\.pdf/)).toBeInTheDocument()
    expect(sent).toEqual([])

    // Taken away again there.
    files = []
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText('附件已在别处移除：合同.pdf。请核对后再点发送')).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: '随信附件' })).not.toBeInTheDocument()
    expect(sent).toEqual([])

    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([101]))
    // The draft as it was looked at: the server refuses any other.
    expect(sentRevisions).toEqual([String(drafts.get(101)?.revision)])
  })

  it('does not send text this window does not show', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    // The other window saves right after this one has.
    answerUpdate = async () => {
      drafts.set(101, { ...draft(101, 3), to: '["b@example.com"]' })
      return json({ ...draft(101, 2), to: '["a@example.com"]' })
    }
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByText('这封草稿在别处改过，那一版已另存为「[冲突副本]」。仍要发送，请再点一次')).toBeInTheDocument()
    expect(createdBodies[1]).toMatchObject({ to: ['b@example.com'] })
    expect(sent).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([101]))
    expect(drafts.get(101)?.to).toBe('["a@example.com"]')
  })

  const conflict = async () => json({ error: { code: 'conflict', message: 'revision conflict' } }, 409)

  // The window read the new revision and stored its own text over what had been written on the phone, without a word.
  it('keeps what another device wrote in the same draft, and says so', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))

    drafts.set(101, { ...draft(101, 4), to: '["b@example.com"]', subject: '手机上写的', body_text: '另一台设备写的' })
    answerUpdate = conflict
    fireEvent.change(bodyField(), { target: { value: '网页上写的' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    expect(await screen.findByText('这封草稿在别处改过，那一版已另存为「[冲突副本] 手机上写的」。仍要发送，请再点一次')).toBeInTheDocument()
    expect(createdBodies[1]).toMatchObject({ account_id: 1, to: ['b@example.com'], subject: '[冲突副本] 手机上写的', body_text: '另一台设备写的' })
    expect(drafts.get(101)).toMatchObject({ to: '["a@example.com"]', body_text: '网页上写的' })
    expect(bodyField()).toHaveValue('网页上写的')

    // By now the phone shows this window's text, and a word is added to that. What it wrote first is in the copy only.
    drafts.set(101, { ...draft(101, 9), subject: '手机上写的', body_text: '网页上写的，加一句' })
    answerUpdate = conflict
    fireEvent.change(bodyField(), { target: { value: '网页上接着写' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(created).toBe(3))
    expect(drafts.get(102)?.body_text).toBe('另一台设备写的')
    expect(drafts.get(103)).toMatchObject({ subject: '[冲突副本] 手机上写的', body_text: '网页上写的，加一句' })
    expect(drafts.get(101)?.body_text).toBe('网页上接着写')

    // The person has seen it by the second click.
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    expect(sent).toEqual([])
    fireEvent.click(await screen.findByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([101]))
  })

  // Two windows typing in turn, each from its own text: one copy that grows, not one for every save.
  it('goes on in the same copy while the other window only adds to its text', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    const elsewhere = async (revision: number, text: string, typed: string) => {
      drafts.set(101, { ...draft(101, revision), to: '["b@example.com"]', body_text: text })
      answerUpdate = conflict
      fireEvent.change(bodyField(), { target: { value: typed } })
      await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
      await waitFor(() => expect(drafts.get(101)?.body_text).toBe(typed))
    }
    await elsewhere(4, '你好\n\n-- \n签名', 'one')
    await elsewhere(8, '你好，我是小王\n\n-- \n签名', 'one two')
    expect(created).toBe(2)
    expect(drafts.get(102)?.body_text).toBe('你好，我是小王\n\n-- \n签名')
    // Something of it was taken out: that text is kept too.
    await elsewhere(12, '你好，小王\n\n-- \n签名', 'one two three')
    expect(created).toBe(3)
    expect(drafts.get(102)?.body_text).toBe('你好，我是小王\n\n-- \n签名')
    expect(drafts.get(103)?.body_text).toBe('你好，小王\n\n-- \n签名')
  })

  it('goes on quietly when only the revision has moved', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    drafts.set(101, { ...drafts.get(101)!, revision: 6 })
    answerUpdate = conflict
    fireEvent.change(bodyField(), { target: { value: 'typed' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(drafts.get(101)?.body_text).toBe('typed'))
    expect(created).toBe(1)
    expect(screen.queryByText(/在别处改过/)).not.toBeInTheDocument()
  })

  // The save arrived and its answer did not: the text on the server is this window's own.
  it('does not take its own save for another device', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: '"Doe, John" <john@example.com>' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    answerUpdate = async () => {
      // Go writes the angle brackets of a list as escapes.
      drafts.set(101, { ...draft(101, 2), to: '["\\"Doe, John\\" \\u003cjohn@example.com\\u003e"]', body_text: 'first' })
      throw new TypeError('Failed to fetch')
    }
    fireEvent.change(bodyField(), { target: { value: 'first' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await screen.findByText('没有保存：Failed to fetch')
    answerUpdate = conflict
    fireEvent.change(bodyField(), { target: { value: 'first and second' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(drafts.get(101)?.body_text).toBe('first and second'))
    expect(created).toBe(1)
  })

  // On a train: the answer to one save is lost, the next save does not get there at all.
  it('knows its own save again after another one failed', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    const type = async (text: string, answer: () => Promise<Response>) => {
      answerUpdate = answer
      fireEvent.change(bodyField(), { target: { value: text } })
      await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    }
    const lost = async () => { throw new TypeError('Failed to fetch') }
    await type('one', () => { drafts.set(101, { ...draft(101, 2), to: '["a@example.com"]', body_text: 'one' }); return lost() })
    await type('one two', lost)
    await screen.findByText('没有保存：Failed to fetch')
    await type('one two three', conflict)
    await waitFor(() => expect(drafts.get(101)?.body_text).toBe('one two three'))
    expect(created).toBe(1)
    expect(screen.queryByText(/在别处改过/)).not.toBeInTheDocument()

    // An answer ends that: whoever writes the same words now is somebody else.
    drafts.set(101, { ...draft(101, 9), to: '["a@example.com"]', body_text: 'one' })
    await type('one two three four', conflict)
    await waitFor(() => expect(created).toBe(2))
    expect(drafts.get(102)?.body_text).toBe('one')
  })

  // The other version has files this client cannot keep, so it must not be written over at all.
  it('stores its own text apart when the other version cannot be edited here', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    drafts.set(101, { ...draft(101, 4), body_text: '带附件的那一版', remote_incomplete: true } as never)
    answerUpdate = conflict
    fireEvent.change(bodyField(), { target: { value: '网页上写的' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(created).toBe(2))
    expect(createdBodies[1]).toMatchObject({ to: ['a@example.com'], body_text: '网页上写的' })
    expect(drafts.get(101)?.body_text).toBe('带附件的那一版')
    expect(screen.getByText(/这封草稿在别处改过，带有这里存不了的内容，内容已另存为新草稿/)).toBeInTheDocument()
  })

  async function signIn() {
    fireEvent.change(await screen.findByLabelText('API Key'), { target: { value: 'k'.repeat(32) } })
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
  }

  // N-21: the sign-in page took the place of the window, and the save it left behind was refused as well.
  it('keeps what was typed when the session ends, and opens it again after signing in', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    signedOut = true
    fireEvent.change(bodyField(), { target: { value: '断线时写的正文' } })
    fireEvent.change(to, { target: { value: 'a@example.com, 张三' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await signIn()
    expect(await screen.findByRole('dialog', { name: '新邮件' })).toBeInTheDocument()
    expect(bodyField()).toHaveValue('断线时写的正文')
    expect(screen.getByLabelText('收件人')).toHaveValue('a@example.com, 张三')
    // It goes on in the draft it was, by itself.
    await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
    await waitFor(() => expect(drafts.get(101)?.body_text).toBe('断线时写的正文'))
    expect(created).toBe(1)
    fireEvent.click(closeButton())
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '新邮件' })).not.toBeInTheDocument())
    // Once: the next window is a new mail.
    fireEvent.click(screen.getByRole('button', { name: '写邮件' }))
    expect(await screen.findByLabelText('收件人')).toHaveValue('')
  })

  it('opens a mail again whose send the end of the session cut off', async () => {
    const to = await openComposer()
    fireEvent.change(to, { target: { value: 'a@example.com' } })
    answerUpdate = null
    await vi.advanceTimersByTimeAsync(2100)
    await waitFor(() => expect(created).toBe(1))
    // Stored, and then refused.
    answerUpdate = async () => { signedOut = true; return json({ ...draft(101, 2), to: '["a@example.com"]' }) }
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await signIn()
    expect(await screen.findByLabelText('收件人')).toHaveValue('a@example.com')
    expect(sent).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: /发送/ }))
    await waitFor(() => expect(sent).toEqual([101]))
  })
})
