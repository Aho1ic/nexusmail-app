import { expect, test } from '@playwright/test'

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }
const mail = {
  id: 7, account_id: 1, direction: 'incoming', subject: '您的账户需要重新验证', sender: '工商服务 <notice@service-mail.example>',
  recipients: 'mail@example.com', from: '["工商服务 <notice@service-mail.example>"]', to: '[]', cc: '[]', bcc: '[]', snippet: '请尽快登录',
  body_state: 'ready', received_at: Date.now(), is_read: true, is_starred: false, has_attachments: false,
  body_html: '<p>尊敬的客户，请尽快登录 <a href="https://icbc-verify.top/login">https://www.icbc.com.cn/verify</a> 完成验证。</p>',
}
const phishing = [{ kind: 'link-text-mismatch', level: 'danger', brand: '工商银行', shown: 'https://www.icbc.com.cn/verify', actual: 'icbc-verify.top', href: 'https://icbc-verify.top/login' }]

for (const width of [1280, 390]) {
  test(`names both addresses of a forged link above the mail, ${width} wide`, async ({ page }) => {
    await page.setViewportSize({ width, height: 860 })
    await page.routeWebSocket('**/api/v1/ws', () => undefined)
    await page.route('**/api/v1/**', async route => {
      const { pathname } = new URL(route.request().url())
      const json = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
      if (pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
      if (pathname === '/api/v1/accounts') return json({ items: [account] })
      if (pathname === '/api/v1/messages/7') return json({ message: mail, attachments: [], phishing })
      if (pathname === '/api/v1/messages') return json({ items: [mail] })
      return json({ items: [] })
    })
    await page.goto('/')
    await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
    await page.getByRole('button', { name: '进入 NexusMail' }).click()
    await page.getByText('您的账户需要重新验证').first().click()

    const warning = page.getByRole('alert')
    await expect(warning).toHaveText('链接写着 icbc.com.cn，其实去 icbc-verify.top')
    const [bar, body] = [await warning.boundingBox(), await page.getByTitle('邮件正文').boundingBox()]
    expect(bar!.y + bar!.height).toBeLessThan(body!.y)
    // An address has no place to break, and still stays inside the page.
    expect(bar!.x + bar!.width).toBeLessThanOrEqual(width)
  })
}
