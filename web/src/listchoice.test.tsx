import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'
import { undoTime } from './hooks/useDepartures'

// Ticking several messages, what is done with them, and taking it back.

class FakeSocket extends EventTarget {
  static OPEN = 1; static CLOSED = 3
  readyState = FakeSocket.OPEN
  constructor(public url: string) { super() }
  close() { this.readyState = FakeSocket.CLOSED }
  send() {}
}
const json = (payload: unknown, status = 200) => new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
const accounts = [
  { id: 1, email: 'work@qq.com', display_name: '工作', provider: 'qq', status: 'connected' },
  { id: 2, email: 'home@example.com', display_name: '个人', provider: 'gmail', status: 'connected' },
]
const message = (id: number, extra: Record<string, unknown> = {}) => ({
  id, account_id: 1, direction: 'incoming', subject: `第${id}封`, sender: `Sender ${id} <s${id}@example.com>`, recipients: 'work@qq.com',
  from: `["Sender ${id} <s${id}@example.com>"]`, to: '[]', cc: '[]', bcc: '[]', snippet: 'preview', body_state: 'ready', body_text: 'body',
  received_at: 1767000000000 - id, is_read: true, is_starred: false, has_attachments: false, ...extra,
})

let mail: ReturnType<typeof message>[]
let batches: { ids: number[]; [key: string]: unknown }[]
let batch: (ids: number[]) => Response | Promise<Response> | undefined
let feeds: URLSearchParams[]
let more: string | undefined

beforeEach(() => {
  mail = [message(1, { is_read: false }), message(2), message(3, { account_id: 2 }), message(4)]
  batches = []
  feeds = []
  more = undefined
  batch = () => undefined
  localStorage.clear()
  sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    if (url === '/api/v1/accounts') return json({ items: accounts })
    if (url.endsWith('/mailboxes')) return json({ items: [{ id: 11, account_id: 1, remote_name: 'INBOX', display_name: '收件箱', role: 'inbox' }, { id: 12, account_id: 1, remote_name: 'Contracts', display_name: '合同', role: '' }] })
    if (url === '/api/v1/messages/batch') {
      const body = JSON.parse(String(init!.body)) as { ids: number[]; is_read?: boolean }
      batches.push(body)
      const reply = await batch(body.ids)
      if (reply) return reply
      if (body.is_read === undefined) mail = mail.filter(item => !body.ids.includes(item.id))
      else mail = mail.map(item => body.ids.includes(item.id) ? { ...item, is_read: body.is_read! } : item)
      return json({ done: body.ids, failed: [] })
    }
    if (url.startsWith('/api/v1/messages?')) {
      feeds.push(new URLSearchParams(url.split('?')[1]))
      return json({ items: mail, next_cursor: more, unread_total: mail.filter(item => !item.is_read).length })
    }
    const detail = /^\/api\/v1\/messages\/(\d+)\?/.exec(url)
    if (detail) return json({ message: mail.find(item => item.id === Number(detail[1])), attachments: [] })
    return json({})
  }))
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); sessionStorage.clear() })

const row = (id: number) => screen.queryByRole('button', { name: new RegExp(`第${id}封`) })
const tick = (id: number) => screen.getByRole('checkbox', { name: new RegExp(`第${id}封`) })
const ticked = () => screen.getAllByRole('checkbox').filter(box => box.getAttribute('aria-checked') === 'true').map(box => /第(\d)封/.exec(box.getAttribute('aria-label')!)![1]).join('')
const toolbar = () => screen.getByRole('toolbar', { name: '处理选中的邮件' })
const act1 = (name: string) => fireEvent.click(within(toolbar()).getByRole('button', { name }))
async function open() {
  render(<App />)
  await screen.findByRole('checkbox', { name: /第1封/ })
}
async function pageGoes() { await act(async () => { window.dispatchEvent(new Event('pagehide')); await Promise.resolve() }) }

describe('ticking messages', () => {
  it('puts the actions where the filters are, and a press on a row ticks it', async () => {
    await open()
    fireEvent.click(tick(2))
    expect(screen.getByRole('heading', { level: 1, name: '已选 1 封' })).toBeInTheDocument()
    expect(screen.queryByRole('radiogroup', { name: '筛选' })).not.toBeInTheDocument()
    fireEvent.click(row(4)!)
    expect(ticked()).toBe('24')
    // Nothing was opened for it.
    expect(vi.mocked(fetch).mock.calls.some(([url]) => String(url).startsWith('/api/v1/messages/4'))).toBe(false)
    fireEvent.click(row(4)!)
    fireEvent.click(tick(2))
    expect(screen.getByRole('radiogroup', { name: '筛选' })).toBeInTheDocument()
  })

  it('ticks a stretch with Shift, one more with the command key, and ends with Escape', async () => {
    await open()
    fireEvent.click(row(4)!, { metaKey: true })
    fireEvent.click(row(2)!, { shiftKey: true })
    expect(ticked()).toBe('234')
    fireEvent.click(tick(3))
    expect(ticked()).toBe('24')
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(ticked()).toBe('')
  })

  it('ticks all that is listed, says so when there is more, and leaves the key to a text field', async () => {
    more = 'next'
    await open()
    fireEvent.keyDown(screen.getByRole('textbox', { name: '搜索' }), { key: 'a', metaKey: true })
    expect(ticked()).toBe('')
    fireEvent.keyDown(window, { key: 'a', ctrlKey: true })
    expect(ticked()).toBe('1234')
    expect(screen.getByText('All Inboxes · 只选了已列出的')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '全选' })).toBeDisabled()
    expect(screen.getByText('工作 3 封 · 个人 1 封')).toBeInTheDocument()
  })

  it('forgets the ticks with the view they were made in', async () => {
    await open()
    fireEvent.click(tick(2))
    fireEvent.change(screen.getByRole('textbox', { name: '搜索' }), { target: { value: '合同' } })
    await waitFor(() => expect(feeds.at(-1)!.get('query')).toBe('合同'))
    await waitFor(() => expect(ticked()).toBe(''))
  })

  it('asks each account once, and marks nothing before the provider agreed', async () => {
    mail = [message(1, { is_read: false }), message(2, { is_read: false }), message(3, { account_id: 2, is_read: false }), message(4)]
    batch = ids => ids.includes(3) ? json({ error: { code: 'provider_unavailable', message: 'offline' } }, 503) : undefined
    await open()
    fireEvent.keyDown(window, { key: 'a', metaKey: true })
    act1('已读')
    await screen.findByText(/1 封没能标记/)
    expect(batches).toEqual([{ ids: [1, 2], is_read: true }, { ids: [3], is_read: true }])
    expect(within(row(1)!).queryByText('未读')).not.toBeInTheDocument()
    expect(within(row(3)!).getByText('未读')).toBeInTheDocument()
  })

  it('moves to a folder of the one account, and says why not with two', async () => {
    await open()
    fireEvent.click(tick(1))
    fireEvent.click(tick(3))
    act1('移动')
    expect(screen.getByText(/选中的信在 2 个邮箱里/)).toBeInTheDocument()
    act1('移动')
    fireEvent.click(tick(3))
    act1('移动')
    fireEvent.click(await screen.findByRole('menuitem', { name: '合同' }))
    expect(screen.getByRole('status')).toHaveTextContent('已移到「合同」')
    await pageGoes()
    expect(batches).toEqual([{ ids: [1], mailbox_id: 12 }])
  })

  it('does not ask to delete a local copy of sent mail', async () => {
    mail = [message(1), message(2, { direction: 'outgoing' })]
    await open()
    fireEvent.click(tick(1))
    fireEvent.click(tick(2))
    act1('删除')
    expect(row(1)).not.toBeInTheDocument()
    expect(row(2)).toBeInTheDocument()
    await pageGoes()
    expect(batches).toEqual([{ ids: [1], trash: true }])
  })
})

describe('taking it back', () => {
  it('tells nobody for six seconds, and puts everything back on a press', async () => {
    await open()
    fireEvent.click(tick(1))
    fireEvent.click(tick(2))
    vi.useFakeTimers()
    act1('归档')
    expect(screen.getByRole('status')).toHaveTextContent('已归档 2 封')
    expect(row(1)).not.toBeInTheDocument()
    // The one unread message is leaving, so nothing is left to mark as read.
    expect(screen.getByRole('button', { name: '全部已读' })).toBeDisabled()
    await act(async () => { vi.advanceTimersByTime(undoTime - 1) })
    expect(batches).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: '撤销' }))
    expect(row(1)).toBeInTheDocument()
    expect(row(2)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '全部已读' })).toBeEnabled()
    await act(async () => { vi.advanceTimersByTime(undoTime * 2) })
    expect(batches).toEqual([])
  })

  it('takes it back with the key too, but not out of a text field', async () => {
    await open()
    fireEvent.click(tick(2))
    act1('删除')
    fireEvent.keyDown(screen.getByRole('textbox', { name: '搜索' }), { key: 'z', metaKey: true })
    expect(row(2)).not.toBeInTheDocument()
    fireEvent.keyDown(window, { key: 'z', metaKey: true })
    expect(row(2)).toBeInTheDocument()
  })

  it('sends it when the time is over and never shows the mail in between', async () => {
    await open()
    let answer: (response: Response) => void = () => {}
    batch = () => new Promise<Response>(resolve => { answer = resolve })
    vi.useFakeTimers()
    fireEvent.click(tick(2))
    act1('归档')
    await act(async () => { vi.advanceTimersByTime(undoTime) })
    expect(batches).toEqual([{ ids: [2], archive: true }])
    expect(screen.queryByRole('button', { name: '撤销' })).not.toBeInTheDocument()
    expect(row(2)).not.toBeInTheDocument()
    mail = mail.filter(item => item.id !== 2)
    await act(async () => { answer(json({ done: [2], failed: [] })); await Promise.resolve() })
    expect(row(2)).not.toBeInTheDocument()
    expect(row(4)).toBeInTheDocument()
  })

  it('sends the one before when the next leaves, and puts back what was refused', async () => {
    await open()
    batch = ids => ids[0] === 1 ? json({ done: [], failed: [{ id: 1, code: 'conflict' }] }) : undefined
    fireEvent.click(tick(1))
    act1('归档')
    fireEvent.click(tick(2))
    act1('删除')
    expect(screen.getByRole('button', { name: '撤销' }).parentElement).toHaveTextContent('已移到废纸篓')
    expect(await screen.findByText('1 封没能归档，已放回列表：邮箱没有接受')).toBeInTheDocument()
    expect(row(1)).toBeInTheDocument()
    expect(row(2)).not.toBeInTheDocument()
    expect(batches).toEqual([{ ids: [1], archive: true }])
  })

  it('leaves with the page in one request that outlives it', async () => {
    await open()
    fireEvent.click(tick(1))
    fireEvent.click(tick(2))
    act1('归档')
    await pageGoes()
    const call = vi.mocked(fetch).mock.calls.find(([url]) => url === '/api/v1/messages/batch')!
    expect(call[1]).toMatchObject({ keepalive: true, method: 'POST' })
    expect(batches).toEqual([{ ids: [1, 2], archive: true }])
  })
})
