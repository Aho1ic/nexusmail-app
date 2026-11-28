import { expect, test, type Page, type WebSocketRoute } from '@playwright/test'

// Gateway main journey: mailbox lifecycle, OTP copy, inbound realtime event,
// domain wizard, policy CRUD with dry-run, and one-time share creation. The stub
// is stateful because every action reloads the lists it mutates.
//
// Full Chromium: the OTP copy asserts the real system clipboard, which the
// headless shell cannot grant.
test.use({ channel: 'chromium' })

const origin = 'http://127.0.0.1:4173'

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }

function tempMessage(over: Partial<Record<string, unknown>> = {}) {
  return {
    id: 11, mailbox_id: 1, rfc_message_id: '', envelope_from: 'robot@svc.example', sender: 'Service Robot',
    from: '[]', recipients: 'inbox@mail.example', subject: '登录验证码', snippet: '您的验证码 482913',
    body_text: '您的验证码是 482913', body_html: '', otp_code: '482913', attachments_json: '[]',
    has_attachments: false, size_bytes: 120, ingress: 'webhook', is_read: false, loop_detected: false,
    received_at: Date.now(), created_at: Date.now(), ...over,
  }
}

interface GatewayState {
  mailbox: {
    id: number; domain_id: number; local_part: string; address: string; source: string; label: string;
    expires_at?: number | null; extend_count: number; created_at: number; updated_at: number;
  }
  messages: unknown[]
  domains: unknown[]
  policies: Record<string, unknown>[]
  shares: Record<string, unknown>[]
  shareSeq: number
  patches: unknown[]
}

function defaultState(): GatewayState {
  return {
    mailbox: {
      id: 1, domain_id: 1, local_part: 'inbox', address: 'inbox@mail.example',
      source: 'manual', label: '', expires_at: Date.now() + 240_000, extend_count: 0, created_at: 0, updated_at: 0,
    },
    messages: [tempMessage()],
    domains: [{
      id: 1, domain: 'mail.example', base_domain: 'mail.example', kind: 'exact', ingress: 'direct',
      status: 'active', supports_single: true, supports_wildcard: false, catch_all: true,
      mx_hosts_json: '[]', consecutive_failures: 0, created_at: 0, updated_at: 0,
    }],
    policies: [],
    shares: [],
    shareSeq: 0,
    patches: [],
  }
}

async function openGateway(page: Page) {
  await page.getByRole('button', { name: '翻转到临时邮箱网关' }).click()
  await expect(page.locator('.flip-card')).toHaveAttribute('data-state', 'gateway')
  await expect(page.getByRole('heading', { name: 'TempMail Gateway' })).toBeVisible()
}

async function gatewayStub(page: Page, socketSink: { current?: WebSocketRoute }): Promise<GatewayState> {
  const state = defaultState()
  // routeWebSocket must be awaited: unlike page.route, the interception has to
  // be established before the app opens the socket, or the connection slips past.
  await page.routeWebSocket('**/api/v1/ws', route => { socketSink.current = route })
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const method = request.method()
    const json = (body: unknown, status = 200) =>
      route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    const bodyOf = () => (request.postData() ? JSON.parse(request.postData() as string) : {}) as Record<string, unknown>

    if (path === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (path === '/api/v1/accounts') return json({ items: [account] })

    if (path === '/api/v1/gateway/mailboxes' && method === 'GET') {
      return json({ server_time: Date.now(), items: [{ mailbox: state.mailbox, message_count: state.messages.length, unread_count: 0 }] })
    }
    if (path === '/api/v1/gateway/mailboxes' && method === 'POST') {
      state.mailbox = {
        ...state.mailbox, id: 2, local_part: 'e2e-new', address: 'e2e-new@mail.example',
        expires_at: Date.now() + 30 * 60_000, extend_count: 0,
      }
      return json(state.mailbox, 201)
    }
    const extend = /^\/api\/v1\/gateway\/mailboxes\/(\d+)\/extend$/.exec(path)
    if (extend) {
      state.mailbox = { ...state.mailbox, extend_count: state.mailbox.extend_count + 1, expires_at: Math.max(Date.now(), state.mailbox.expires_at ?? Date.now()) + 30 * 60_000 }
      return json(state.mailbox)
    }
    if (/^\/api\/v1\/gateway\/mailboxes\/\d+$/.test(path) && method === 'PATCH') {
      const body = bodyOf()
      state.patches.push(body)
      if (body.pinned === true) state.mailbox = { ...state.mailbox, expires_at: null }
      if (body.pinned === false) state.mailbox = { ...state.mailbox, expires_at: Date.now() + 30 * 60_000 }
      return json(state.mailbox)
    }

    if (path === '/api/v1/gateway/messages') return json({ items: state.messages })

    if (path === '/api/v1/gateway/domains' && method === 'GET') return json(state.domains)
    if (path === '/api/v1/gateway/domains' && method === 'POST') {
      const created = {
        id: 2, domain: 'new.example.com', base_domain: 'example.com', kind: 'exact', ingress: 'direct',
        status: 'pending', supports_single: true, supports_wildcard: false, catch_all: false,
        mx_hosts_json: '[]', consecutive_failures: 0, created_at: Date.now(), updated_at: Date.now(),
      }
      state.domains.push(created)
      return json(created, 201)
    }
    const dns = /^\/api\/v1\/gateway\/domains\/(\d+)\/dns$/.exec(path)
    if (dns) {
      return json({
        dns_records: [
          { type: 'MX', name: 'new.example.com', content: 'ingress.example.com', priority: 10, ttl: 300 },
          { type: 'TXT', name: 'new.example.com', content: 'v=spf1 include:_netblocks -all', ttl: 300 },
        ],
        cf_worker_snippet: 'export default { async email(message, env, ctx) { /* e2e */ } }',
      })
    }

    if (path === '/api/v1/gateway/policies' && method === 'GET') return json(state.policies)
    if (path === '/api/v1/gateway/policies' && method === 'POST') {
      const body = bodyOf()
      const created: Record<string, unknown> = {
        id: state.policies.length + 1, position: state.policies.length + 1, revision: 1,
        secret_configured: Boolean(body.secrets), created_at: Date.now(), updated_at: Date.now(),
        enabled: true, condition_mode: 'all', stop_on_match: false,
        conditions_json: [], actions_json: [], ...body,
      }
      delete created.secrets
      state.policies.push(created)
      return json(created, 201)
    }
    const policy = /^\/api\/v1\/gateway\/policies\/(\d+)$/.exec(path)
    if (policy && method === 'PATCH') {
      const target = state.policies.find(p => p.id === Number(policy[1]))
      if (!target) return json({ error: { code: 'not_found' } }, 404)
      if (request.headers()['if-match'] !== String(target.revision)) return json({ error: { code: 'revision_conflict' } }, 412)
      const body = bodyOf()
      delete body.secrets
      Object.assign(target, body, { revision: Number(target.revision) + 1, updated_at: Date.now() })
      return json(target)
    }
    if (policy && method === 'DELETE') {
      state.policies = state.policies.filter(p => p.id !== Number(policy[1]))
      return route.fulfill({ status: 204 })
    }
    const testRun = /^\/api\/v1\/gateway\/policies\/(\d+)\/test$/.exec(path)
    if (testRun && method === 'POST') {
      return json({ matched: true, results: [{ field: 'subject', operator: 'contains', value: '验证码', matched: true }] })
    }

    if (path === '/api/v1/gateway/shares' && method === 'POST') {
      const token = `plain-e2e-share-${++state.shareSeq}`
      const share = { id: state.shareSeq, kind: bodyOf().kind, token_prefix: token.slice(0, 8), temp_mailbox_id: bodyOf().target_id, created_at: Date.now(), updated_at: Date.now() }
      state.shares.push(share)
      return json({ share, share_url: `${origin}/s/${token}` }, 201)
    }
    if (path === '/api/v1/gateway/shares' && method === 'GET') return json(state.shares)
    const share = /^\/api\/v1\/gateway\/shares\/(\d+)$/.exec(path)
    if (share && method === 'DELETE') {
      state.shares = state.shares.filter(item => item.id !== Number(share[1]))
      return route.fulfill({ status: 204 })
    }

    if (path === '/api/v1/gateway/logs') {
      return json({ items: [{
        id: 1, module: 'inbound', level: 'info', action: 'webhook_accept', status: 'ok',
        target: 'inbox@mail.example', message: 'signature verified', created_at: Date.now(),
      }] })
    }

    return json({ items: [], unread_total: 0 })
  })
  return state
}

async function login(page: Page) {
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-gateway-key-123456789012345678')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await expect(page.getByRole('heading', { name: 'All Inboxes' })).toBeVisible()
}

test('expiry banner warns under 5 minutes and extension clears it', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await expect(page.getByText('邮箱将在 5 分钟内过期')).toBeVisible()
  await page.getByRole('button', { name: '立即续期 +30m' }).click()
  await expect(page.getByRole('status')).toContainText('邮箱已成功续期 30 分钟')
  await expect(page.getByText('邮箱将在 5 分钟内过期')).toBeHidden()
})

test('copies the OTP code from the temp inbox to the clipboard', async ({ context, page }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin })
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await expect(page.getByText('登录验证码')).toBeVisible()
  await page.getByRole('button', { name: '复制验证码 482913' }).click()
  await expect(page.getByRole('status')).toContainText('已复制验证码 482913')
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe('482913')
})

test('an inbound event over the socket lands in the message list', async ({ page }) => {
  const socket: { current?: WebSocketRoute } = {}
  const state = await gatewayStub(page, socket)
  await login(page)
  await openGateway(page)

  state.messages.push(tempMessage({ id: 12, subject: 'GitHub 安全验证码', otp_code: undefined }))
  await expect.poll(() => Boolean(socket.current), { timeout: 5000 }).toBeTruthy()
  socket.current!.send(JSON.stringify({
    type: 'TEMP_MAIL_RECEIVED', sequence: 9, occurred_at: Date.now(),
    data: { message_id: 12, mailbox_id: 1, subject: 'GitHub 安全验证码' },
  }))

  await expect(page.getByText('GitHub 安全验证码').first()).toBeVisible()
  await expect(page.getByRole('status')).toContainText('收到新邮件: GitHub 安全验证码')
})

test('opens received mail with legacy null attachment metadata without blanking the gateway', async ({ page }) => {
  const errors: string[] = []
  page.on('pageerror', error => errors.push(error.message))
  const socket: { current?: WebSocketRoute } = {}
  const state = await gatewayStub(page, socket)
  state.messages = []
  await login(page)
  await openGateway(page)
  await expect(page.getByText('暂无收到的临时邮件')).toBeVisible()

  state.messages.push(tempMessage({
    id: 12, subject: 'Legacy inbound mail', body_text: 'The received message is readable.',
    attachments_json: 'null', otp_code: undefined,
  }))
  await expect.poll(() => Boolean(socket.current)).toBeTruthy()
  socket.current!.send(JSON.stringify({
    type: 'TEMP_MAIL_RECEIVED', sequence: 10, occurred_at: Date.now(),
    data: { message_id: 12, mailbox_id: 1, subject: 'Legacy inbound mail' },
  }))

  await page.getByRole('heading', { name: 'Legacy inbound mail', level: 3 }).click()
  const reader = page.locator('.flip-face--back main')
  await expect(reader.getByRole('heading', { name: 'Legacy inbound mail' })).toBeVisible()
  await expect(page.frameLocator('iframe[title="邮件正文预览"]').getByText('The received message is readable.')).toBeVisible()
  await expect(page.getByRole('heading', { name: 'TempMail Gateway' })).toBeVisible()
  expect(errors).toEqual([])
})

for (const width of [1280, 1920]) {
  test(`switches between HTML mail with attachments and plain text mail at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const state = await gatewayStub(page, {})
    state.messages = [
      tempMessage({
        subject: 'HTML mail', body_html: '<h2>Rendered HTML body</h2>', body_text: 'Text alternative.',
        has_attachments: true, otp_code: undefined,
        attachments_json: JSON.stringify([{ index: 0, filename: 'note.txt', content_type: 'text/plain', size_bytes: 5 }]),
      }),
      tempMessage({
        id: 12, subject: 'Plain text mail', body_text: 'Plain text <not-markup> & content.',
        attachments_json: 'null', otp_code: undefined,
      }),
    ]
    await login(page)
    await openGateway(page)

    await page.getByRole('heading', { name: 'HTML mail', level: 3 }).click()
    const frame = page.frameLocator('iframe[title="邮件正文预览"]')
    await expect(frame.getByRole('heading', { name: 'Rendered HTML body' })).toBeVisible()
    await expect(page.getByRole('button', { name: /note\.txt/ })).toBeVisible()

    if (width < 1536) await page.getByRole('button', { name: '返回邮件列表' }).click()
    await page.getByRole('heading', { name: 'Plain text mail', level: 3 }).click()
    await expect(frame.getByText('Plain text <not-markup> & content.')).toBeVisible()
    await expect(page.getByRole('button', { name: /note\.txt/ })).toHaveCount(0)
    await expect(page.locator('iframe[title="邮件正文预览"]')).toHaveAttribute('sandbox', 'allow-popups allow-popups-to-escape-sandbox')
  })
}

test('shows an empty-body hint instead of a blank frame', async ({ page }) => {
  const state = await gatewayStub(page, {})
  state.messages = [tempMessage({ body_text: '\u200b', body_html: '<p>&#8203;</p>', otp_code: undefined })]
  await login(page)
  await openGateway(page)

  await page.getByRole('heading', { name: '登录验证码', level: 3 }).click()
  await expect(page.getByRole('main', { name: '临时邮件详情' }).getByRole('status')).toContainText('这封邮件没有正文')
  await expect(page.getByRole('button', { name: '下载原始 .eml 文件' })).toBeVisible()
  await expect(page.locator('iframe[title="邮件正文预览"]')).toHaveCount(0)
})

for (const width of [390, 767, 768, 900, 1024, 1280, 1366, 1440, 1535, 1536, 1920]) {
  test(`mail reading stays inside the viewport at ${width}px`, async ({ page }, testInfo) => {
    await gatewayStub(page, {})
    await login(page)
    await openGateway(page)
    await page.setViewportSize({ width, height: 844 })

    const compact = width < 1536
    const reader = page.locator('.flip-face--back main')
    if (compact) {
      await expect(reader).toBeHidden()
    } else {
      await expect(reader.getByText('选择左侧邮件以查看详情')).toBeVisible()
    }
    const cards = page.getByRole('region', { name: '临时邮箱卡片' })
    const list = page.getByRole('region', { name: '临时邮件列表' })
    await expect(cards).toBeInViewport({ ratio: 1 })
    const listBox = await list.boundingBox()
    expect(listBox).not.toBeNull()
    const row = page.getByRole('heading', { name: '登录验证码', level: 3 })
    await expect(row).toBeInViewport({ ratio: 1 })
    await row.click()
    await expect(reader).toBeVisible()
    await expect(reader).toBeInViewport({ ratio: 1 })
    await expect(page.frameLocator('iframe[title="邮件正文预览"]').getByText('您的验证码是 482913')).toBeVisible()
    const frameBox = await page.locator('iframe[title="邮件正文预览"]').boundingBox()
    expect(frameBox).not.toBeNull()
    expect(frameBox!.height).toBeGreaterThan(180)
    expect(frameBox!.x).toBeGreaterThanOrEqual(0)
    expect(frameBox!.x + frameBox!.width).toBeLessThanOrEqual(width)

    if (width >= 768) {
      await expect(cards).toBeInViewport({ ratio: 1 })
      if (compact) {
        const readerBox = await reader.boundingBox()
        expect(readerBox!.width).toBeCloseTo(listBox!.width, 0)
        expect(readerBox!.x).toBeCloseTo(listBox!.x, 0)
      }
    } else {
      await expect(cards).toBeHidden()
    }
    if (width >= 1024 && compact) expect(frameBox!.width).toBeGreaterThan(600)
    if (width === 390 || width === 1280 || width === 1920) {
      await page.screenshot({ path: testInfo.outputPath('gateway-reading.png') })
    }
    const back = page.getByRole('button', { name: '返回邮件列表' })
    if (compact) {
      await expect(list).toBeHidden()
      await expect(row).toBeHidden()
      await back.click()
      await expect(cards).toBeInViewport({ ratio: 1 })
      await expect(row).toBeInViewport({ ratio: 1 })
      await expect(reader).toBeHidden()
      await row.click()
      await expect(reader).toBeInViewport({ ratio: 1 })
    } else {
      await expect(back).toBeHidden()
      await expect(row).toBeInViewport({ ratio: 1 })
    }
  })
}

test('adapts an open message to viewport changes without resetting it or the search', async ({ page }) => {
  await page.setViewportSize({ width: 1920, height: 844 })
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  const list = page.getByRole('region', { name: '临时邮件列表' })
  const reader = page.getByRole('main', { name: '临时邮件详情' })
  const search = page.getByPlaceholder('搜索邮件主题、发件人或正文...')
  await Promise.all([
    page.waitForResponse(response => new URL(response.url()).searchParams.get('query') === '验证码'),
    search.fill('验证码'),
  ])
  await page.getByRole('heading', { name: '登录验证码', level: 3 }).click()
  const frame = page.locator('iframe[title="邮件正文预览"]')
  const originalFrame = await frame.elementHandle()
  expect(originalFrame).not.toBeNull()

  for (const width of [1440, 1536, 1280, 390, 1920]) {
    await page.setViewportSize({ width, height: 844 })
    await expect(reader).toBeInViewport({ ratio: 1 })
    await expect(reader.getByRole('heading', { name: '登录验证码' })).toBeVisible()
    await expect(page.frameLocator('iframe[title="邮件正文预览"]').getByText('您的验证码是 482913')).toBeVisible()
    expect(await frame.evaluate((node, original) => node === original, originalFrame)).toBe(true)
    const back = page.getByRole('button', { name: '返回邮件列表' })
    if (width < 1536) {
      await expect(list).toBeHidden()
      await expect(back).toBeVisible()
    } else {
      await expect(list).toBeInViewport({ ratio: 1 })
      await expect(back).toBeHidden()
    }
  }
  await originalFrame!.dispose()

  await page.setViewportSize({ width: 1280, height: 844 })
  await page.getByRole('button', { name: '返回邮件列表' }).click()
  await expect(reader).toBeHidden()
  await expect(search).toHaveValue('验证码')
  await expect(list).toBeInViewport({ ratio: 1 })
  await page.setViewportSize({ width: 1920, height: 844 })
  await expect(list).toBeInViewport({ ratio: 1 })
  await expect(reader.getByText('选择左侧邮件以查看详情')).toBeVisible()
})

test('creates a mailbox from the dialog and shows it on the card', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('heading', { name: '登录验证码', level: 3 }).click()
  await expect(page.locator('iframe[title="邮件正文预览"]')).toBeVisible()
  await page.getByRole('button', { name: '新建' }).click()
  await expect(page.getByRole('heading', { name: '新建临时邮箱' })).toBeVisible()
  await page.getByPlaceholder('例如：my-temp-mail').fill('e2e-new')
  await page.getByRole('button', { name: '确认创建' }).click()

  await expect(page.locator('.flip-face--back').getByText('e2e-new@mail.example').first()).toBeVisible()
  await expect(page.getByRole('status')).toContainText('邮箱 e2e-new@mail.example 已创建')
  await expect(page.locator('iframe[title="邮件正文预览"]')).toHaveCount(0)
})

test('adds a domain and walks through the DNS guide', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('button', { name: '域名池' }).click()
  await expect(page.getByText('mail.example')).toBeVisible()

  await page.getByRole('button', { name: '添加域名' }).click()
  await page.getByPlaceholder('例如：temp.example.com 或 *.example.com').fill('new.example.com')
  await page.getByRole('button', { name: '下一步：查看 DNS 配置' }).click()

  await expect(page.getByText('ingress.example.com')).toBeVisible()
  await expect(page.getByText('Worker 模板代码')).toBeVisible()
  await page.getByRole('button', { name: '完成并关闭' }).click()

  await expect(page.getByText('new.example.com')).toBeVisible()
})

test('policy CRUD with optimistic editing and a dry-run test', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('button', { name: '自动化策略' }).click()
  await expect(page.getByText('暂无自动化策略，点击右上角新建策略')).toBeVisible()

  // Create: one webhook action matched by subject contains 验证码.
  await page.getByRole('button', { name: '新建策略' }).click()
  await page.getByPlaceholder('例如：收到验证码即推送').fill('验证码推送')
  await page.getByRole('button', { name: '+ 添加条件' }).click()
  await page.getByLabel('条件 1 匹配值').fill('验证码')
  await page.getByRole('button', { name: '+ Webhook' }).click()
  await page.getByLabel('动作 1 URL').fill('https://hook.example/inbound')
  await page.getByLabel('动作 1 HMAC 密钥').fill('top-secret')
  await page.getByRole('button', { name: '创建策略' }).click()
  await expect(page.getByRole('heading', { name: '验证码推送' })).toBeVisible()
  await expect(page.getByText('已配置密钥')).toBeVisible()

  // Edit through the If-Match optimistic path; the secret field is never
  // backfilled and an untouched one keeps the stored seal.
  await page.getByRole('button', { name: '编辑策略 验证码推送' }).click()
  expect(await page.getByLabel('动作 1 HMAC 密钥').inputValue()).toBe('')
  await page.getByPlaceholder('例如：收到验证码即推送').fill('验证码转发')
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page.getByRole('heading', { name: '验证码转发' })).toBeVisible()

  // Dry-run against the newest message.
  await page.getByRole('button', { name: '测试', exact: true }).click()
  await expect(page.getByText('策略命中 (MATCHED)')).toBeVisible()

  // Deleting asks first; Playwright dismisses dialogs unless told otherwise.
  page.once('dialog', dialog => void dialog.accept())
  await page.getByRole('button', { name: '删除策略 验证码转发' }).click()
  await expect(page.getByText('暂无自动化策略，点击右上角新建策略')).toBeVisible()
})

test('share dialog reveals the full token URL exactly once', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('button', { name: '分享此邮箱' }).click()
  await page.getByRole('button', { name: '生成链接' }).click()
  const urlInput = page.locator('input[readonly]')
  await expect(urlInput).toHaveValue(/\/s\/plain-e2e-share-1$/)
  await page.getByRole('button', { name: '完成', exact: true }).click()
  await expect(page.locator('input[readonly]')).toHaveCount(0)
})

test('log tab renders gateway audit rows', async ({ page }) => {
  await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('button', { name: '系统日志' }).click()
  await expect(page.getByText('webhook_accept')).toBeVisible()
  await expect(page.getByText('signature verified')).toBeVisible()
})

// A pinned mailbox has no expiry, sent as an explicit null or — from a server that
// omits empty fields — as no key at all. Both must render pinned and unpin; the
// omitted form used to render unpinned, and its toggle pinned it again.
for (const shape of ['null', 'omitted'] as const) {
  test(`a pinned mailbox (expires_at ${shape}) shows as pinned and can be unpinned`, async ({ page }) => {
    const state = await gatewayStub(page, {})
    if (shape === 'null') state.mailbox.expires_at = null
    else delete state.mailbox.expires_at
    await login(page)
    await openGateway(page)

    await expect(page.getByText('长期有效')).toBeVisible()
    await page.getByRole('button', { name: '取消长期保留' }).click()

    await expect.poll(() => state.patches).toEqual([{ pinned: false }])
    await expect(page.getByRole('button', { name: '设为长期保留' })).toBeVisible()
  })
}

test('a created share can be found and revoked from the share list', async ({ page }) => {
  const state = await gatewayStub(page, {})
  await login(page)
  await openGateway(page)

  await page.getByRole('button', { name: '分享此邮箱' }).click()
  await page.getByRole('button', { name: '生成链接' }).click()
  await expect(page.locator('input[readonly]')).toHaveValue(/\/s\/plain-e2e-share-1$/)
  await page.getByRole('button', { name: '完成', exact: true }).click()

  await page.getByRole('button', { name: '公开分享' }).click()
  const row = page.getByRole('listitem', { name: /plain-e2/ })
  await expect(row).toContainText('inbox@mail.example')

  page.once('dialog', dialog => void dialog.accept())
  await row.getByRole('button', { name: '撤销' }).click()
  await expect(page.getByText('暂无公开分享', { exact: false })).toBeVisible()
  expect(state.shares).toEqual([])
})
