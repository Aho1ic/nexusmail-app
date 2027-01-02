import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import GatewayWorkspace from './components/gateway/GatewayWorkspace'

// GatewayWorkspace drives every gateway tab from one set of loaders, so these cases
// mount the real workspace against a stubbed API and assert what reaches the screen
// and the network.

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

function mailbox(id: number, address: string, extra: Record<string, unknown> = {}) {
  return {
    id, domain_id: 1, local_part: address.split('@')[0], address, source: 'manual', label: '',
    expires_at: Date.now() + 1_800_000, extend_count: 0, created_at: 0, updated_at: 0, ...extra,
  }
}

function temp(id: number, subject: string, mailboxID = 1) {
  return {
    id, mailbox_id: mailboxID, envelope_from: 'x@y.z', sender: 'X <x@y.z>', from: '[]', recipients: 'box@t.example', subject,
    snippet: 's', attachments_json: '[]', has_attachments: false, size_bytes: 1, ingress: 'deliver', is_read: true,
    loop_detected: false, received_at: 0, created_at: 0,
  }
}

type Handler = (url: string, method: string, body: unknown) => Response | Promise<Response | undefined> | undefined

let calls: { method: string; url: string; body: unknown }[]
let handler: Handler
let mailboxes: Record<string, unknown>[]

beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
  calls = []
  handler = () => undefined
  mailboxes = [mailbox(1, 'box@t.example')]
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    const method = (init?.method ?? 'GET').toUpperCase()
    const body = init?.body ? JSON.parse(String(init.body)) : undefined
    calls.push({ method, url, body })
    const answer = await handler(url, method, body)
    if (answer) return answer
    if (url === '/api/v1/gateway/mailboxes') {
      return json({ server_time: Date.now(), items: mailboxes.map(item => ({ mailbox: item, message_count: 1, unread_count: 0 })) })
    }
    if (url === '/api/v1/gateway/domains') return json([])
    if (url === '/api/v1/gateway/policies') return json([])
    if (url === '/api/v1/gateway/shares') return json([])
    if (url === '/api/v1/accounts') return json({ items: [] })
    if (url.startsWith('/api/v1/gateway/messages?')) return json({ items: [temp(1, 'Initial')] })
    if (url.startsWith('/api/v1/gateway/logs?')) return json({ items: [] })
    return json({})
  }))
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const count = (path: string) => calls.filter(call => call.method === 'GET' && call.url === path).length
const searches = () => calls.filter(call => call.url.startsWith('/api/v1/gateway/messages?')).map(call => new URLSearchParams(call.url.split('?')[1]).get('query'))

describe('older temporary mail', () => {
  it('loads the next page and keeps it when the first page is refreshed', async () => {
    let first = [temp(4, 'Fourth'), temp(3, 'Third')]
    handler = url => {
      if (!url.startsWith('/api/v1/gateway/messages?')) return undefined
      const cursor = new URLSearchParams(url.split('?')[1]).get('cursor')
      return cursor === 'older' ? json({ items: [temp(2, 'Second'), temp(1, 'First')] }) : json({ items: first, next_cursor: 'older' })
    }
    render(<GatewayWorkspace />)
    const list = await screen.findByRole('region', { name: '临时邮件列表' })
    fireEvent.click(await within(list).findByRole('button', { name: '加载更多' }))
    await within(list).findByRole('button', { name: 'First' })
    expect(within(list).queryByRole('button', { name: '加载更多' })).not.toBeInTheDocument()

    first = [temp(5, 'Fifth'), temp(4, 'Fourth')]
    fireEvent.click(within(list).getByRole('button', { name: '刷新邮件' }))
    await within(list).findByRole('button', { name: 'Fifth' })
    expect(within(list).getAllByRole('heading', { level: 3 }).map(row => row.textContent)).toEqual(['Fifth', 'Fourth', 'Third', 'Second', 'First'])
  })
})

describe('pinned mailboxes from the server', () => {
  for (const [shape, extra] of [['expires_at omitted', { expires_at: undefined }], ['expires_at: null', { expires_at: null }]] as const) {
    it(`unpins a pinned mailbox delivered with ${shape}`, async () => {
      const pinned = mailbox(1, 'keep@t.example', extra)
      if (shape === 'expires_at omitted') delete (pinned as Record<string, unknown>).expires_at
      mailboxes = [pinned]
      handler = (url, method) => (url === '/api/v1/gateway/mailboxes/1' && method === 'PATCH' ? json(pinned) : undefined)
      render(<GatewayWorkspace />)

      fireEvent.click(await screen.findByRole('button', { name: '取消长期保留' }))

      await waitFor(() => expect(calls.filter(call => call.method === 'PATCH')).toHaveLength(1))
      expect(calls.find(call => call.method === 'PATCH')?.body).toEqual({ pinned: false })
    })
  }
})

describe('message search', () => {
  it('waits for the user to stop typing before searching', async () => {
    render(<GatewayWorkspace />)
    expect(await screen.findByText('Initial')).toBeInTheDocument()
    const box = screen.getByPlaceholderText('搜索邮件主题、发件人或正文...')

    fireEvent.change(box, { target: { value: 'a' } })
    fireEvent.change(box, { target: { value: 'ab' } })
    fireEvent.change(box, { target: { value: 'abc' } })

    await waitFor(() => expect(searches()).toContain('abc'))
    expect(searches().filter(query => query !== null)).toEqual(['abc'])
  })

  it('keeps the newest result when an older search answers last', async () => {
    let releaseA: () => void = () => {}
    handler = async url => {
      if (!url.startsWith('/api/v1/gateway/messages?')) return undefined
      const query = new URLSearchParams(url.split('?')[1]).get('query')
      if (query === 'a') {
        await new Promise<void>(resolve => { releaseA = resolve })
        return json({ items: [temp(2, 'Result for a')] })
      }
      if (query === 'ab') return json({ items: [temp(3, 'Result for ab')] })
      return undefined
    }
    render(<GatewayWorkspace />)
    expect(await screen.findByText('Initial')).toBeInTheDocument()
    const box = screen.getByPlaceholderText('搜索邮件主题、发件人或正文...')

    fireEvent.change(box, { target: { value: 'a' } })
    await waitFor(() => expect(searches()).toContain('a'))
    fireEvent.change(box, { target: { value: 'ab' } })
    expect(await screen.findByText('Result for ab')).toBeInTheDocument()

    releaseA()
    // Give the stale response every chance to land.
    await new Promise(resolve => setTimeout(resolve, 50))
    expect(screen.getByText('Result for ab')).toBeInTheDocument()
    expect(screen.queryByText('Result for a')).not.toBeInTheDocument()
  })
})

describe('switching mailboxes', () => {
  it('loads only the new mailbox mail, not the whole workspace again', async () => {
    mailboxes = [mailbox(1, 'box@t.example'), mailbox(2, 'second@t.example')]
    render(<GatewayWorkspace />)
    expect(await screen.findByText('Initial')).toBeInTheDocument()
    await waitFor(() => expect(count('/api/v1/accounts')).toBe(1))
    const before = ['/api/v1/gateway/mailboxes', '/api/v1/gateway/domains', '/api/v1/gateway/policies', '/api/v1/accounts'].map(count)

    // The other mailboxes are real buttons, so the switch is reachable from the keyboard.
    fireEvent.click(screen.getByRole('button', { name: /second@t\.example/ }))

    await waitFor(() => expect(calls.some(call => call.url.includes('mailbox_id=2'))).toBe(true))
    expect(['/api/v1/gateway/mailboxes', '/api/v1/gateway/domains', '/api/v1/gateway/policies', '/api/v1/accounts'].map(count)).toEqual(before)
  })
})

describe('load failures', () => {
  it('shows a failed mailbox load with a retry instead of "no mailboxes"', async () => {
    let fail = true
    handler = url => (url === '/api/v1/gateway/mailboxes' && fail ? json({ error: { code: 'unavailable', message: '网关暂不可用' } }, 503) : undefined)
    render(<GatewayWorkspace />)

    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('网关暂不可用')
    expect(screen.queryByText('暂无活动邮箱，点击上方新建')).not.toBeInTheDocument()

    fail = false
    fireEvent.click(within(alert).getByRole('button', { name: '重试' }))
    expect(await screen.findByText('box@t.example')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('shows a failed message load in the list instead of an empty inbox', async () => {
    handler = url => (url.startsWith('/api/v1/gateway/messages?') ? json({ error: { code: 'internal', message: '读取失败' } }, 500) : undefined)
    render(<GatewayWorkspace />)

    expect(await screen.findByText(/读取失败/)).toBeInTheDocument()
    expect(screen.queryByText('暂无收到的临时邮件')).not.toBeInTheDocument()
  })

  for (const [tab, path, empty] of [
    ['域名池', '/api/v1/gateway/domains', '暂未添加域名，点击右上角添加域名以开启 Gateway'],
    ['自动化策略', '/api/v1/gateway/policies', '暂无自动化策略，点击右上角新建策略'],
    ['系统日志', '/api/v1/gateway/logs?', '暂无匹配的系统日志'],
  ] as const) {
    it(`shows a failed load on the ${tab} tab with a retry`, async () => {
      let fail = true
      handler = url => (url.startsWith(path) && fail ? json({ error: { code: 'internal', message: `${tab}读取失败` } }, 500) : undefined)
      render(<GatewayWorkspace />)
      await screen.findByText('Initial')

      fireEvent.click(screen.getByRole('button', { name: tab }))

      const alert = await screen.findByRole('alert')
      expect(alert).toHaveTextContent(`${tab}读取失败`)
      expect(screen.queryByText(empty)).not.toBeInTheDocument()
      fail = false
      fireEvent.click(within(alert).getByRole('button', { name: '重试' }))
      await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
    })
  }
})

describe('public share management', () => {
  const now = Date.now()
  const shares = [
    { id: 5, kind: 'temp_mailbox', token_prefix: 'abc123', temp_mailbox_id: 1, expires_at: now + 3_600_000, created_at: now - 60_000, updated_at: now - 60_000 },
    { id: 6, kind: 'temp_message', token_prefix: 'zzz999', temp_message_id: 42, created_at: now - 120_000, updated_at: now - 120_000 },
  ]

  beforeEach(() => {
    handler = (url, method) => {
      if (url === '/api/v1/gateway/shares' && method === 'GET') return json(shares)
      if (url === '/api/v1/gateway/shares/5' && method === 'DELETE') return new Response(null, { status: 204 })
      if (url === '/api/v1/gateway/shares/5' && method === 'PATCH') return json({ status: 'ok' })
      if (url === '/api/v1/gateway/shares/5/rotate' && method === 'POST') return json({ share_url: 'https://mail.example/s/rotated-token' })
      return undefined
    }
  })

  async function openShares() {
    render(<GatewayWorkspace />)
    await screen.findByText('Initial')
    fireEvent.click(screen.getByRole('button', { name: '公开分享' }))
    return await screen.findByRole('region', { name: '公开分享列表' })
  }

  const row = (prefix: string) => screen.getByRole('listitem', { name: new RegExp(prefix) })

  it('lists the shares with their target and expiry', async () => {
    await openShares()

    expect(within(await screen.findByRole('listitem', { name: /abc123/ })).getByText(/box@t\.example/)).toBeInTheDocument()
    expect(within(row('zzz999')).getByText('不限期', { selector: 'p' })).toBeInTheDocument()
    expect(within(row('abc123')).getByText(/^有效至/)).toBeInTheDocument()
  })

  it('revokes a share only after confirmation', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
    await openShares()
    await screen.findByRole('listitem', { name: /abc123/ })

    fireEvent.click(within(row('abc123')).getByRole('button', { name: '撤销' }))
    expect(confirm).toHaveBeenCalledTimes(1)
    expect(calls.some(call => call.method === 'DELETE')).toBe(false)

    confirm.mockReturnValue(true)
    const loads = count('/api/v1/gateway/shares')
    fireEvent.click(within(row('abc123')).getByRole('button', { name: '撤销' }))
    await waitFor(() => expect(calls.some(call => call.method === 'DELETE' && call.url === '/api/v1/gateway/shares/5')).toBe(true))
    await waitFor(() => expect(count('/api/v1/gateway/shares')).toBe(loads + 1))
  })

  it('changes the expiry, and confirms before removing it', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true)
    await openShares()
    await screen.findByRole('listitem', { name: /abc123/ })

    fireEvent.change(within(row('abc123')).getByLabelText('新的有效期'), { target: { value: '168' } })
    fireEvent.click(within(row('abc123')).getByRole('button', { name: '更新有效期' }))
    await waitFor(() => expect(calls.find(call => call.method === 'PATCH')?.body).toEqual({ ttl_hours: 168 }))
    expect(confirm).not.toHaveBeenCalled()

    fireEvent.change(within(row('abc123')).getByLabelText('新的有效期'), { target: { value: '0' } })
    fireEvent.click(within(row('abc123')).getByRole('button', { name: '更新有效期' }))
    expect(confirm).toHaveBeenCalledWith(expect.stringContaining('不会自动失效'))
    await waitFor(() => expect(calls.filter(call => call.method === 'PATCH').map(call => call.body)).toEqual([{ ttl_hours: 168 }, { ttl_hours: 0 }]))
  })

  it('rotates the link after confirmation and shows the new one once', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true)
    await openShares()
    await screen.findByRole('listitem', { name: /abc123/ })

    fireEvent.click(within(row('abc123')).getByRole('button', { name: '轮换链接' }))

    expect(await screen.findByDisplayValue('https://mail.example/s/rotated-token')).toBeInTheDocument()
    expect(calls.some(call => call.method === 'POST' && call.url === '/api/v1/gateway/shares/5/rotate')).toBe(true)
  })
})

// Mail that was not forwarded left the question whether the policy matched it at all, and the log could be filtered by
// module only and did not say which message an entry was about.
describe('what a policy did', () => {
  const policy = {
    id: 3, name: '转发账单', enabled: true, position: 1, condition_mode: 'all', conditions_json: [], actions_json: [],
    stop_on_match: false, revision: 1, secret_configured: false, created_at: 0, updated_at: 0,
  }
  const entry = { id: 9, module: 'policy', level: 'warn', action: 'webhook', status: 'failed', target: '转发账单', message: 'HTTP 500', ref_type: 'message', ref_id: 21, created_at: 0 }

  async function openPolicyLog() {
    render(<GatewayWorkspace />)
    await screen.findByText('Initial')
    fireEvent.click(screen.getByRole('button', { name: '自动化策略' }))
    fireEvent.click(await screen.findByRole('button', { name: '查看策略 转发账单 的命中记录' }))
    return await screen.findByRole('button', { name: '查看邮件' })
  }

  it('opens the log on the policy and the mail an entry is about', async () => {
    mailboxes = [mailbox(1, 'box@t.example'), mailbox(2, 'bills@t.example')]
    handler = url => {
      if (url === '/api/v1/gateway/policies') return json([policy])
      if (url.startsWith('/api/v1/gateway/logs?')) return json({ items: [entry] })
      if (url === '/api/v1/gateway/messages/21') return json({ ...temp(21, 'Your bill', 2), body_text: 'due soon' })
      return undefined
    }
    const open = await openPolicyLog()
    const asked = calls.filter(call => call.url.startsWith('/api/v1/gateway/logs?')).map(call => new URLSearchParams(call.url.split('?')[1]))
    expect(asked.map(params => [params.get('module'), params.get('query')])).toEqual([['policy', '转发账单']])

    fireEvent.click(open)
    const reader = await screen.findByRole('main', { name: '临时邮件详情' })
    // In the mailbox it arrived in, which is not the one that was on screen.
    await waitFor(() => expect(within(reader).getByText('Your bill')).toBeInTheDocument())
    await waitFor(() => expect(calls.some(call => call.url.startsWith('/api/v1/gateway/messages?') && call.url.includes('mailbox_id=2'))).toBe(true))
    expect(within(reader).getByText('Your bill')).toBeInTheDocument()
  })

  it('says when the mail is gone and stays on the log', async () => {
    handler = url => {
      if (url === '/api/v1/gateway/policies') return json([policy])
      if (url.startsWith('/api/v1/gateway/logs?')) return json({ items: [entry] })
      if (url === '/api/v1/gateway/messages/21') return json({ error: { code: 'not_found', message: 'message_not_found' } }, 404)
      return undefined
    }
    fireEvent.click(await openPolicyLog())
    expect(await screen.findByRole('status')).toHaveTextContent('这封邮件已经不在了')
    expect(screen.getByRole('button', { name: '查看邮件' })).toBeInTheDocument()
  })
})
