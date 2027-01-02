import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SettingsDialog } from './components/SettingsDialog'
import { pushReasonLabel } from './components/IntegrationSettings'
import { defaultPreferences } from './lib/preferences'
import type { Account, APIToken, PushTarget } from './types'

// Settings › 推送到手机 and API 令牌. What is pinned: the address and the token never come back to the
// page; content stays off until a chip turns it on, and the code chip warns where the code goes; a paused target says
// why in words and can be turned on again; a token is shown once and never in the list; an older gateway without these
// routes gets one quiet line instead of a failure.

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}
function failure(status: number, code: string, details?: unknown) {
  return json({ error: { code, message: code, request_id: 'r', details } }, status)
}

type Call = { url: string; method: string; body: Record<string, unknown> }

function stubAPI(reply: (call: Call) => Response | null) {
  const calls: Call[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const call: Call = { url: String(input), method: (init?.method ?? 'GET').toUpperCase(), body: init?.body ? JSON.parse(String(init.body)) : {} }
    calls.push(call)
    return reply(call) ?? (call.url === '/api/v1/oauth/clients' ? json({ items: [] }) : json({}))
  }))
  return calls
}

const target: PushTarget = {
  id: 'a'.repeat(32), name: 'iPhone', format: 'bark', url_hint: 'api.day.app/••••x9Q', has_token: false, account_ids: [],
  include_sender: false, include_subject: false, include_code: false, include_link: false,
  enabled: true, failures: 0, last_error: '', last_delivered_at: 0, created_at: 1, updated_at: 1,
}
const token: APIToken = {
  id: 'b'.repeat(32), name: 'otp script', scopes: ['temp.read'], created_at: 1, expires_at: Date.UTC(2027, 2, 1), last_used_at: 0, expired: false,
}
const scopes = ['mail.read', 'mail.attachments', 'mail.organize', 'mail.drafts', 'temp.read']
const accounts = [
  { id: 1, email: 'work@example.com', display_name: 'Work', provider: 'qq', status: 'connected' },
  { id: 2, email: 'home@example.com', display_name: '', provider: 'qq', status: 'connected' },
] as Account[]

function pushList(items: PushTarget[], extra: Record<string, unknown> = {}) {
  return json({ items, limit: 5, allow_private: false, link_available: true, ...extra })
}

function open() {
  render(<SettingsDialog preferences={defaultPreferences} accounts={accounts} onChange={() => undefined}
    onClose={() => undefined} onAddAccount={() => undefined} onRenewAccount={() => undefined} onRestored={() => undefined} onDeleted={() => undefined} onLogout={() => undefined} />)
}

describe('push targets in settings', () => {
  afterEach(cleanup)
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('turns content on one chip at a time, and warns where a code goes', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/push-targets') return pushList([target])
      if (call.method === 'PATCH') return json({ ...target, ...call.body })
      return null
    })
    open()
    const card = await screen.findByTestId(`push-target-${target.id}`)
    expect(within(card).getByText('api.day.app/••••x9Q')).toBeInTheDocument()
    expect(within(card).getByText('还没有推送过')).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: '验证码' })).toHaveAttribute('aria-pressed', 'false')
    expect(within(card).queryByText(/验证码会经过/)).not.toBeInTheDocument()

    fireEvent.click(within(card).getByRole('button', { name: '验证码' }))
    await waitFor(() => expect(within(card).getByRole('button', { name: '验证码' })).toHaveAttribute('aria-pressed', 'true'))
    expect(calls.find(call => call.method === 'PATCH')).toMatchObject({ url: `/api/v1/push-targets/${target.id}`, body: { include_code: true } })
    expect(within(card).getByText(/验证码会经过这个推送服务的服务器/)).toBeInTheDocument()

    // One account picked narrows the target to it.
    fireEvent.click(within(card).getByRole('button', { name: 'home@example.com' }))
    await waitFor(() => expect(calls.filter(call => call.method === 'PATCH')).toHaveLength(2))
    expect(calls.filter(call => call.method === 'PATCH')[1].body).toEqual({ account_ids: [2] })
  })

  it('says in words why a target was paused, and turns it back on', async () => {
    const paused = { ...target, enabled: false, failures: 5, last_error: 'http_401' }
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/push-targets') return pushList([paused])
      if (call.method === 'PATCH') return json({ ...target })
      return null
    })
    open()
    const card = await screen.findByTestId(`push-target-${target.id}`)
    expect(within(card).getByText('连续 5 次没送达，已暂停：对方返回 HTTP 401，请检查令牌或 key')).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: /发送测试/ })).toBeDisabled()
    fireEvent.click(within(card).getByRole('button', { name: '重新打开' }))
    await waitFor(() => expect(within(card).getByText('还没有推送过')).toBeInTheDocument())
    expect(calls.find(call => call.method === 'PATCH')?.body).toEqual({ enabled: true })
  })

  it('reports a failed test with its reason', async () => {
    stubAPI(call => {
      if (call.url === '/api/v1/push-targets') return pushList([target])
      if (call.url.endsWith('/test')) return failure(502, 'push_delivery_failed', { reason: 'timeout' })
      return null
    })
    open()
    const card = await screen.findByTestId(`push-target-${target.id}`)
    fireEvent.click(within(card).getByRole('button', { name: /发送测试/ }))
    expect(await within(card).findByText('测试没送达：连接超时')).toBeInTheDocument()
  })

  it('adds a Bark target without a token and explains a refused http address', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/push-targets' && call.method === 'GET') return pushList([])
      if (call.url === '/api/v1/push-targets' && call.method === 'POST') {
        return String(call.body.url).startsWith('http://') ? failure(400, 'push_url_insecure') : json({ ...target, name: 'Bark' }, 201)
      }
      return null
    })
    open()
    fireEvent.click(await screen.findByRole('button', { name: /添加推送/ }))
    expect(screen.queryByLabelText(/令牌/)).not.toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('地址'), { target: { value: 'http://api.day.app/key' } })
    expect(screen.getByText('公网地址必须用 https。')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByText(/NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS 并重启/)).toBeInTheDocument()

    fireEvent.change(screen.getByLabelText('地址'), { target: { value: 'https://api.day.app/key' } })
    fireEvent.click(screen.getByRole('button', { name: '保存' }))
    await screen.findByTestId(`push-target-${target.id}`)
    expect(calls.filter(call => call.method === 'POST').at(-1)?.body).toEqual({ format: 'bark', name: '', url: 'https://api.day.app/key' })

    // Gotify cannot be saved without its application token.
    fireEvent.click(screen.getByRole('button', { name: /添加推送/ }))
    fireEvent.click(screen.getByRole('radio', { name: 'Gotify' }))
    fireEvent.change(screen.getByLabelText('地址'), { target: { value: 'https://gotify.example.com' } })
    expect(screen.getByRole('button', { name: '保存' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText('应用令牌'), { target: { value: 'app-token' } })
    expect(screen.getByRole('button', { name: '保存' })).toBeEnabled()
  })

  it('words every reason code the server sends', () => {
    expect(pushReasonLabel('blocked_address')).toBe('地址指向内网，被拦下了')
    expect(pushReasonLabel('http_404')).toBe('对方返回 HTTP 404，请检查地址')
    expect(pushReasonLabel('http_500')).toBe('对方返回 HTTP 500')
    for (const reason of ['timeout', 'plain_http_public', 'redirect', 'connect_failed', 'stored_secret_unreadable']) {
      expect(pushReasonLabel(reason)).not.toBe(reason)
    }
  })
})

describe('API tokens in settings', () => {
  afterEach(cleanup)
  beforeEach(() => {
    localStorage.clear()
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('shows a new token once and never in the list', async () => {
    const secret = 'nmat_' + 'Z'.repeat(43)
    const writeText = vi.fn(async () => undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/api-tokens' && call.method === 'GET') return json({ items: [token], scopes, expiry_days: [7, 30, 90, 365] })
      if (call.url === '/api/v1/api-tokens' && call.method === 'POST') {
        return json({ token: secret, item: { ...token, id: 'c'.repeat(32), name: String(call.body.name), scopes: call.body.scopes } }, 201)
      }
      return null
    })
    open()
    expect(await screen.findByText('otp script')).toBeInTheDocument()
    expect(screen.getByTestId(`api-token-${token.id}`)).toHaveTextContent('读临时邮箱')
    expect(screen.getByTestId(`api-token-${token.id}`)).toHaveTextContent('从未使用')
    expect(screen.getByRole('radio', { name: '90 天' })).toHaveAttribute('aria-checked', 'true')

    fireEvent.change(screen.getByLabelText('名字'), { target: { value: 'reader' } })
    fireEvent.click(screen.getByRole('checkbox', { name: /整理/ }))
    fireEvent.click(screen.getByRole('radio', { name: '30 天' }))
    fireEvent.click(screen.getByRole('button', { name: '创建令牌' }))
    expect(await screen.findByTestId('new-api-token')).toHaveTextContent(secret)
    expect(calls.find(call => call.method === 'POST')?.body).toEqual({ name: 'reader', scopes: ['mail.read', 'mail.organize'], expires_in_days: 30 })
    fireEvent.click(screen.getByRole('button', { name: /复制/ }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(secret))

    fireEvent.click(screen.getByRole('button', { name: '我已保存' }))
    expect(screen.queryByText(secret)).not.toBeInTheDocument()
    expect(screen.getByTestId(`api-token-${'c'.repeat(32)}`)).toHaveTextContent('reader')
  })

  it('makes a token for one temporary mailbox, and says so in the list', async () => {
    const mailbox = (id: number, address: string) => ({ mailbox: { id, address }, message_count: 0, unread_count: 0 })
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/api-tokens' && call.method === 'GET') return json({ items: [{ ...token, temp_mailbox_ids: [99] }], scopes, expiry_days: [90] })
      if (call.url === '/api/v1/gateway/mailboxes') return json({ server_time: 0, items: [mailbox(7, 'shop@temp.test'), mailbox(8, 'work@temp.test')] })
      if (call.url === '/api/v1/api-tokens' && call.method === 'POST') {
        return json({ token: 'nmat_' + 'Y'.repeat(43), item: { ...token, id: 'd'.repeat(32), name: 'codes', temp_mailbox_ids: call.body.temp_mailbox_ids } }, 201)
      }
      return null
    })
    open()
    // Its mailbox is gone: the token reads nothing, and is not shown as one for all.
    expect(await screen.findByTestId(`api-token-${token.id}`)).toHaveTextContent('只限 已过期的临时邮箱')
    expect(screen.queryByRole('group', { name: '哪些临时邮箱' })).not.toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('名字'), { target: { value: 'codes' } })
    fireEvent.click(screen.getByRole('checkbox', { name: /^读邮件/ }))
    fireEvent.click(screen.getByRole('checkbox', { name: /读临时邮箱/ }))
    expect(screen.getByRole('button', { name: '所有临时邮箱' })).toHaveAttribute('aria-pressed', 'true')
    fireEvent.click(screen.getByRole('button', { name: 'shop@temp.test' }))
    expect(screen.getByRole('button', { name: '所有临时邮箱' })).toHaveAttribute('aria-pressed', 'false')
    fireEvent.click(screen.getByRole('button', { name: '创建令牌' }))
    await waitFor(() => expect(screen.getByTestId(`api-token-${'d'.repeat(32)}`)).toHaveTextContent('只限 shop@temp.test'))
    expect(calls.find(call => call.method === 'POST')?.body).toEqual({ name: 'codes', scopes: ['temp.read'], expires_in_days: 90, temp_mailbox_ids: [7] })
  })

  it('confirms before revoking', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/api-tokens') return json({ items: [token], scopes, expiry_days: [7, 30, 90, 365] })
      if (call.method === 'DELETE') return new Response(null, { status: 204 })
      return null
    })
    open()
    fireEvent.click(await screen.findByRole('button', { name: '吊销令牌 otp script' }))
    expect(screen.getByText('吊销后，用它的脚本会马上失效。')).toBeInTheDocument()
    expect(calls.some(call => call.method === 'DELETE')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: '确认吊销' }))
    await waitFor(() => expect(screen.queryByText('otp script')).not.toBeInTheDocument())
    expect(calls.find(call => call.method === 'DELETE')?.url).toBe(`/api/v1/api-tokens/${token.id}`)
  })

  it('says so quietly on a gateway without these routes', async () => {
    stubAPI(call => call.url === '/api/v1/push-targets' || call.url === '/api/v1/api-tokens' ? failure(404, 'not_found') : null)
    open()
    expect(await screen.findByText('这个网关版本还不支持推送到手机。')).toBeInTheDocument()
    expect(screen.getByText(/这个网关版本还不支持 API 令牌/)).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })
})
