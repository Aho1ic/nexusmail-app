import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { PublicShareApp } from './PublicShareApp'

// The public share page is reached without a session: it may only talk to
// /api/v1/public/** and must never open the app's socket.

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

function message(id: number, subject: string) {
  return {
    id, mailbox_id: 1, envelope_from: 'robot@svc.example', sender: 'Service Robot', from: '[]',
    recipients: 'inbox@mail.example', subject, snippet: 's', body_text: `body of ${subject}`, attachments_json: '[]',
    has_attachments: false, size_bytes: 1, ingress: 'webhook', is_read: false, loop_detected: false, received_at: 0, created_at: 0,
  }
}

let urls: string[]
let mailbox: Record<string, unknown>
const sockets = vi.fn()

beforeEach(() => {
  urls = []
  sockets.mockClear()
  // The public reader never receives the owner's private label (contract): only what
  // an anonymous visitor may see.
  mailbox = { id: 1, address: 'inbox@mail.example', expires_at: null }
  window.history.pushState({}, '', '/s/token-1')
  vi.stubGlobal('WebSocket', sockets)
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input)
    urls.push(url)
    if (url === '/api/v1/public/shares/token-1') return json({ kind: 'temp_mailbox', mailbox })
    if (url === '/api/v1/public/shares/token-1/messages') return json({ items: [message(21, '登录验证码'), message(22, '第二封分享邮件')] })
    return json({ error: { code: 'not_found' } }, 404)
  }))
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  window.history.pushState({}, '', '/')
})

describe('public mailbox share', () => {
  it('lists messages as buttons and opens one without touching protected endpoints', async () => {
    render(<PublicShareApp />)
    const list = await screen.findByRole('complementary', { name: '分享的邮件列表' })

    const second = within(list).getByRole('button', { name: /第二封分享邮件/ })
    fireEvent.click(second)

    expect(await screen.findByRole('heading', { level: 1, name: '第二封分享邮件' })).toBeInTheDocument()
    expect(second).toHaveAttribute('aria-current', 'true')
    expect(urls.every(url => url.startsWith('/api/v1/public/'))).toBe(true)
    expect(sockets).not.toHaveBeenCalled()
  })

  // At 375px the fixed 320px list left the reader about 40px. Narrow screens now show
  // the list or the reader, never both squeezed side by side.
  it('switches between list and reader on a narrow screen', async () => {
    render(<PublicShareApp />)
    const list = await screen.findByRole('complementary', { name: '分享的邮件列表' })
    const reader = screen.getByRole('main')

    expect(list).not.toHaveClass('hidden')
    expect(reader).toHaveClass('hidden', 'md:flex')

    fireEvent.click(within(list).getByRole('button', { name: /第二封分享邮件/ }))
    await waitFor(() => expect(list).toHaveClass('hidden', 'md:flex'))
    expect(reader).not.toHaveClass('hidden')

    fireEvent.click(within(reader).getByRole('button', { name: '返回列表' }))
    expect(list).not.toHaveClass('hidden')
    expect(reader).toHaveClass('hidden')
  })

  it('shows the address and never a label, even from a server that still sends one', async () => {
    mailbox = { ...mailbox, label: 'owner private note' }
    render(<PublicShareApp />)

    expect((await screen.findAllByText('inbox@mail.example')).length).toBeGreaterThan(0)
    expect(screen.queryByText(/owner private note/)).not.toBeInTheDocument()
  })

  it('loads older messages with the cursor', async () => {
    const base = vi.mocked(fetch).getMockImplementation()!
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      if (String(input).endsWith('/messages')) return json({ items: [message(22, '较新的邮件')], next_cursor: 'older' })
      if (String(input).endsWith('/messages?cursor=older')) return json({ items: [message(21, '较早的邮件')] })
      return base(input, init)
    })
    render(<PublicShareApp />)
    fireEvent.click(await screen.findByRole('button', { name: '加载更多' }))
    expect(await screen.findByRole('button', { name: /较早的邮件/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /较新的邮件/ })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '加载更多' })).not.toBeInTheDocument()
  })

  it('opens without Web Storage and sends no credentials', async () => {
    const blocked = { get() { throw new DOMException('blocked', 'SecurityError') }, configurable: true }
    const originals = (['localStorage', 'sessionStorage'] as const).map(name => [name, Object.getOwnPropertyDescriptor(window, name)] as const)
    originals.forEach(([name]) => Object.defineProperty(window, name, blocked))
    try {
      render(<PublicShareApp />)
      expect(await screen.findByRole('button', { name: /第二封分享邮件/ })).toBeInTheDocument()
      expect(vi.mocked(fetch).mock.calls.every(([, init]) => init?.credentials === 'omit')).toBe(true)
    } finally {
      originals.forEach(([name, descriptor]) => { if (descriptor) Object.defineProperty(window, name, descriptor) })
    }
  })

  it('tells an expired link from a failed request, which can be retried', async () => {
    const base = vi.mocked(fetch).getMockImplementation()!
    vi.mocked(fetch).mockRejectedValueOnce(new TypeError('offline'))
    render(<PublicShareApp />)
    fireEvent.click(await screen.findByRole('button', { name: '重试' }))
    expect(await screen.findByRole('button', { name: /第二封分享邮件/ })).toBeInTheDocument()
    cleanup()

    vi.mocked(fetch).mockImplementation(async (input, init) => String(input).endsWith('token-1') ? json({ error: { code: 'not_found' } }, 404) : base(input, init))
    render(<PublicShareApp />)
    expect(await screen.findByText('链接不存在或已过期')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument()
  })
})
