import { expect, test, type Page } from '@playwright/test'

// Public share pages must work with no session at all: no login redirect, no
// websocket, no protected API traffic — only /api/v1/public/** requests.

const sharedMessage = {
  id: 21, mailbox_id: 1, envelope_from: 'robot@svc.example', sender: 'Service Robot', from: '[]',
  recipients: 'inbox@mail.example', subject: '登录验证码', snippet: '您的验证码 482913',
  body_text: '您的验证码是 482913', body_html: '<p>您的验证码是 <b>482913</b></p>',
  otp_code: '482913', attachments_json: '[]', has_attachments: false, size_bytes: 200,
  ingress: 'webhook', is_read: false, loop_detected: false, received_at: 1759000000000, created_at: 1759000000000,
}

const secondMessage = { ...sharedMessage, id: 22, subject: '第二封分享邮件', body_html: '<p>second body</p>' }

// The public view of a mailbox carries no private label: the page must not need one.
const sharedMailbox = {
  id: 1, domain_id: 1, local_part: 'inbox', address: 'inbox@mail.example', source: 'manual',
  expires_at: 1759100000000, extend_count: 0, created_at: 1759000000000, updated_at: 1759000000000,
}

function watchTraffic(page: Page) {
  const apiPaths: string[] = []
  const sockets: string[] = []
  page.on('request', request => {
    const path = new URL(request.url()).pathname
    if (path.startsWith('/api/')) apiPaths.push(path)
  })
  page.on('websocket', socket => {
    // Vite's dev-server HMR socket speaks on the same origin; only an app
    // endpoint would prove a session, so that is what we count.
    if (new URL(socket.url()).pathname.includes('/api/')) sockets.push(socket.url())
  })
  return { apiPaths, sockets }
}

test('a message share opens without login, websocket or protected calls', async ({ page }) => {
  const traffic = watchTraffic(page)
  await page.route('**/api/v1/public/shares/e2e-token-1', route =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ kind: 'temp_message', message: sharedMessage }) }),
  )

  await page.goto('/s/e2e-token-1')

  await expect(page.getByRole('heading', { name: '登录验证码' })).toBeVisible()
  await expect(page.getByText('发给')).toContainText('发给')
  // The body renders inside the sandboxed iframe, not the host document.
  await expect(page.frameLocator('iframe[title="邮件正文"]').getByText('482913')).toBeVisible()

  // The login screen never appears and nothing outside the public namespace is touched.
  await expect(page.getByLabel('API Key')).toHaveCount(0)
  expect(traffic.sockets).toHaveLength(0)
  expect(traffic.apiPaths.filter(p => !p.startsWith('/api/v1/public/'))).toEqual([])
  expect(traffic.apiPaths).toContain('/api/v1/public/shares/e2e-token-1')
})

test('a mailbox share lists its messages and switches readers', async ({ page }) => {
  watchTraffic(page)
  await page.route('**/api/v1/public/shares/e2e-token-2', route =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ kind: 'temp_mailbox', mailbox: sharedMailbox }) }),
  )
  await page.route('**/api/v1/public/shares/e2e-token-2/messages**', route =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ items: [sharedMessage, secondMessage] }) }),
  )

  await page.goto('/s/e2e-token-2')

  await expect(page.getByText('inbox@mail.example').first()).toBeVisible()
  await expect(page.getByRole('heading', { name: '登录验证码' })).toBeVisible()

  await page.getByText('第二封分享邮件').first().click()
  await expect(page.getByRole('heading', { name: '第二封分享邮件' })).toBeVisible()
  await expect(page.frameLocator('iframe[title="邮件正文"]').getByText('second body')).toBeVisible()
})

test('a narrow screen shows the list or the reader, never both squeezed', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await page.route('**/api/v1/public/shares/e2e-token-3', route =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ kind: 'temp_mailbox', mailbox: sharedMailbox }) }),
  )
  await page.route('**/api/v1/public/shares/e2e-token-3/messages**', route =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ items: [sharedMessage, secondMessage] }) }),
  )

  await page.goto('/s/e2e-token-3')

  const list = page.getByRole('complementary', { name: '分享的邮件列表' })
  await expect(list).toBeVisible()
  await expect(page.getByRole('main')).toBeHidden()

  await list.getByRole('button', { name: /第二封分享邮件/ }).click()
  const reader = page.getByRole('main')
  await expect(reader).toBeInViewport({ ratio: 1 })
  await expect(reader.getByRole('heading', { name: '第二封分享邮件' })).toBeVisible()
  const frame = await page.locator('iframe[title="邮件正文"]').boundingBox()
  expect(frame!.width).toBeGreaterThan(300)

  await reader.getByRole('button', { name: '返回列表' }).click()
  await expect(list).toBeVisible()
})

test('an unknown or revoked token shows the unavailable card', async ({ page }) => {
  const traffic = watchTraffic(page)
  await page.route('**/api/v1/public/shares/dead-token', route =>
    route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({ error: { code: 'share_not_found', message: 'share unavailable' } }),
    }),
  )

  await page.goto('/s/dead-token')

  await expect(page.getByRole('heading', { name: '分享链接不可用' })).toBeVisible()
  expect(traffic.sockets).toHaveLength(0)
})
