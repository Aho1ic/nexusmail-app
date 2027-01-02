import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import { act } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'

// Responses that land after the person moved on: a late PATCH, a late folder list,
// and the sidebar's new-mail button while a message is open.

class FakeSocket {
  onopen: (() => void) | null = null
  onmessage: ((event: { data: string }) => void) | null = null
  onclose: (() => void) | null = null
  constructor(public url: string) {}
  close() {}
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

const accounts = [
  { id: 1, email: 'one@example.com', display_name: 'One', provider: 'qq', status: 'connected' },
  { id: 2, email: 'two@example.com', display_name: 'Two', provider: 'qq', status: 'connected' },
]

function message(id: number, subject: string, overrides: object = {}) {
  return {
    id, account_id: 1, direction: 'incoming', subject, sender: `Sender ${id} <s${id}@example.com>`,
    recipients: 'one@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: `snippet ${id}`,
    body_state: 'ready', body_text: `body ${id}`, received_at: Date.now() - id,
    is_read: true, is_starred: false, has_attachments: false, ...overrides,
  }
}

type Deferred = { resolve: (response: Response) => void }

describe('responses that arrive after the person moved on', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    vi.stubGlobal('WebSocket', FakeSocket as unknown as typeof WebSocket)
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  })

  it('a late PATCH for the previous message leaves the open message and its buttons alone', async () => {
    const patches: string[] = []
    const batches: unknown[] = []
    let heldPatch: Deferred | null = null
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts?') || url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (url === '/api/v1/messages/batch') { batches.push(JSON.parse(String(init?.body))); return json({ done: [8], failed: [] }) }
      const detail = url.match(/\/api\/v1\/messages\/(\d+)(?:\?earlier=fold)?$/)
      if (detail && init?.method === 'PATCH') {
        patches.push(detail[1])
        if (detail[1] === '7' && patches.length === 1) {
          return new Promise<Response>(resolve => { heldPatch = { resolve } })
        }
        return json(message(Number(detail[1]), detail[1] === '7' ? 'Message A' : 'Message B', { is_starred: true }))
      }
      if (detail) return json({ message: message(Number(detail[1]), detail[1] === '7' ? 'Message A' : 'Message B'), attachments: [] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [message(7, 'Message A'), message(8, 'Message B')] })
      return json({})
    }))
    render(<App />)
    const rowA = await screen.findByText('Message A')
    await act(async () => { rowA.click() })
    await screen.findByRole('heading', { name: 'Message A' })
    await act(async () => { screen.getByTitle('星标').click() })
    await waitFor(() => expect(patches).toEqual(['7']))

    await act(async () => { screen.getAllByText('Message B')[0].click() })
    await screen.findByRole('heading', { name: 'Message B' })
    await act(async () => { heldPatch?.resolve(json(message(7, 'Message A', { is_starred: true }))) })

    expect(screen.getByRole('heading', { name: 'Message B' })).toBeInTheDocument()
    await act(async () => { screen.getByTitle('归档 (e)').click() })
    await act(async () => { window.dispatchEvent(new Event('pagehide')) })
    await waitFor(() => expect(batches).toEqual([{ ids: [8], archive: true }]))
  })

  it('new mail from the sidebar starts empty while a message is open', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts?') || url === '/api/v1/accounts') return json({ items: accounts })
      if (url.includes('/mailboxes')) return json({ items: [] })
      if (/\/api\/v1\/messages\/7(?:\?earlier=fold)?$/.test(url)) return json({ message: message(7, 'Message A'), attachments: [] })
      if (url.startsWith('/api/v1/messages')) return json({ items: [message(7, 'Message A')] })
      return json({})
    }))
    render(<App />)
    const rowA = await screen.findByText('Message A')
    await act(async () => { rowA.click() })
    await screen.findByRole('heading', { name: 'Message A' })
    await act(async () => { screen.getByRole('button', { name: /写邮件/ }).click() })
    const dialog = await screen.findByRole('dialog', { name: '新邮件' })
    const inputs = within(dialog).getAllByRole('textbox') as HTMLInputElement[]
    for (const input of inputs) expect(input.value).toBe('')
  })

  it('a late folder list for the previous account is not shown under the new one', async () => {
    let heldFolders: Deferred | null = null
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/accounts?') || url === '/api/v1/accounts') return json({ items: accounts })
      if (url.endsWith('/accounts/1/mailboxes')) return new Promise<Response>(resolve => { heldFolders = { resolve } })
      if (url.endsWith('/accounts/2/mailboxes')) {
        return json({ items: [{ id: 21, account_id: 2, remote_name: 'INBOX', display_name: 'Two Inbox', role: 'inbox', sync_mode: 'full' }] })
      }
      if (url.startsWith('/api/v1/messages')) return json({ items: [] })
      return json({})
    }))
    render(<App />)
    const one = await screen.findByText('One')
    await act(async () => { one.click() })
    await waitFor(() => expect(heldFolders).not.toBeNull())
    await act(async () => { screen.getByText('Two').click() })
    await screen.findByText('Two Inbox')
    await act(async () => {
      heldFolders?.resolve(json({ items: [{ id: 11, account_id: 1, remote_name: 'X', display_name: 'One Folder', role: 'custom', sync_mode: 'full' }] }))
    })
    expect(screen.queryByText('One Folder')).not.toBeInTheDocument()
    expect(screen.getByText('Two Inbox')).toBeInTheDocument()
  })
})
