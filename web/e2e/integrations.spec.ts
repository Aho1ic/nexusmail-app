import { expect, test, type Page } from '@playwright/test'

// Settings › 推送到手机 and API 令牌 in a real browser: add a Bark target, send a test, turn the code chip on, then
// create a token, copy it from the one-time reveal and see that the list never shows it again. The server is stubbed
// with the shapes the Go handlers answer (internal/transport/http/handlers_integrations.go).

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }
const secret = 'nmat_' + 'Q'.repeat(43)

async function login(page: Page) {
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await expect(page.getByRole('heading', { name: 'All Inboxes' })).toBeVisible()
}

async function stub(page: Page) {
  const targets: Array<Record<string, unknown>> = []
  const tokens: Array<Record<string, unknown>> = []
  const seen: Array<{ method: string; path: string; body: unknown }> = []
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const body = request.postData() ? JSON.parse(request.postData()!) : undefined
    seen.push({ method: request.method(), path: url.pathname, body })
    const json = (payload: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(payload) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/messages') return json({ items: [] })
    if (url.pathname === '/api/v1/push-targets' && request.method() === 'GET') {
      return json({ items: targets, limit: 5, allow_private: false, link_available: false })
    }
    if (url.pathname === '/api/v1/push-targets' && request.method() === 'POST') {
      const created = {
        id: 'f'.repeat(32), name: body.name || 'Bark', format: body.format, url_hint: 'api.day.app/••••Key', has_token: false, account_ids: [],
        include_sender: false, include_subject: false, include_code: false, include_link: false,
        enabled: true, failures: 0, last_error: '', last_delivered_at: 0, created_at: Date.now(), updated_at: Date.now(),
      }
      targets.push(created)
      return json(created, 201)
    }
    if (url.pathname.endsWith('/test')) {
      targets[0].last_delivered_at = Date.now()
      return json({ delivered: true })
    }
    if (url.pathname.startsWith('/api/v1/push-targets/') && request.method() === 'PATCH') {
      Object.assign(targets[0], body)
      return json(targets[0])
    }
    if (url.pathname === '/api/v1/api-tokens' && request.method() === 'GET') {
      return json({ items: tokens, scopes: ['mail.read', 'mail.attachments', 'mail.organize', 'mail.drafts', 'temp.read'], expiry_days: [7, 30, 90, 365] })
    }
    if (url.pathname === '/api/v1/api-tokens' && request.method() === 'POST') {
      const item = { id: 'e'.repeat(32), name: body.name, scopes: body.scopes, created_at: Date.now(), expires_at: Date.now() + body.expires_in_days * 86_400_000, last_used_at: 0, expired: false }
      tokens.unshift(item)
      return route.fulfill({ status: 201, contentType: 'application/json', headers: { 'Cache-Control': 'no-store' }, body: JSON.stringify({ token: secret, item }) })
    }
    return json({ items: [] })
  })
  return seen
}

test('adds a push target and a token from settings', async ({ context, page }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: 'http://127.0.0.1:4173' })
  const seen = await stub(page)
  await login(page)
  await page.getByRole('button', { name: '设置' }).click()
  const settings = page.getByRole('dialog', { name: '设置' })

  await settings.getByRole('button', { name: '添加推送' }).click()
  await settings.getByLabel('地址', { exact: true }).fill('https://api.day.app/SomeKey')
  await settings.getByLabel('名字（可不填）').fill('我的 iPhone')
  await settings.getByRole('button', { name: '保存' }).click()
  const card = settings.getByTestId('push-target-' + 'f'.repeat(32))
  await expect(card).toContainText('我的 iPhone')
  await expect(card).toContainText('api.day.app/••••Key')
  await expect(card.getByRole('button', { name: '验证码' })).toHaveAttribute('aria-pressed', 'false')

  await card.getByRole('button', { name: '发送测试' }).click()
  await expect(card.getByText('测试通知已送达。')).toBeVisible()
  await card.getByRole('button', { name: '验证码' }).click()
  await expect(card.getByRole('button', { name: '验证码' })).toHaveAttribute('aria-pressed', 'true')
  await expect(card.getByText(/验证码会经过这个推送服务的服务器/)).toBeVisible()
  expect(seen.find(call => call.method === 'POST' && call.path === '/api/v1/push-targets')?.body).toEqual({ format: 'bark', name: '我的 iPhone', url: 'https://api.day.app/SomeKey' })

  await settings.getByLabel('名字', { exact: true }).fill('取验证码脚本')
  await settings.getByRole('checkbox', { name: /读邮件/ }).uncheck()
  await settings.getByRole('checkbox', { name: /读临时邮箱/ }).check()
  await settings.getByRole('radio', { name: '7 天' }).click()
  await settings.getByRole('button', { name: '创建令牌' }).click()
  await expect(settings.getByTestId('new-api-token')).toHaveText(secret)
  await settings.getByRole('button', { name: /复制/ }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(secret)
  await settings.getByRole('button', { name: '我已保存' }).click()
  await expect(settings.getByText(secret)).toHaveCount(0)
  await expect(settings.getByTestId('api-token-' + 'e'.repeat(32))).toContainText('读临时邮箱')
  expect(seen.find(call => call.method === 'POST' && call.path === '/api/v1/api-tokens')?.body).toEqual({ name: '取验证码脚本', scopes: ['temp.read'], expires_in_days: 7 })
})
