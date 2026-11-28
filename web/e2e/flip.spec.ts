import { expect, test, type Page } from '@playwright/test'

// The flip chrome wraps the whole authenticated shell, so every case here needs a
// logged-in front face and a gateway back face that can mount without a real
// backend: the stub covers both faces' first-paint fetches.

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }

// A pinned mailbox in the shape a server that omits empty fields sends: no
// expires_at key at all. The explicit-null shape is covered by gateway.spec.ts.
const mailbox = {
  id: 1, domain_id: 1, local_part: 'inbox', address: 'inbox@mail.example',
  source: 'manual', label: '', extend_count: 0, created_at: 0, updated_at: 0,
}

const domain = {
  id: 1, domain: 'mail.example', base_domain: 'mail.example', kind: 'exact', ingress: 'direct',
  status: 'active', supports_single: true, supports_wildcard: false, catch_all: true,
  mx_hosts_json: '[]', consecutive_failures: 0, created_at: 0, updated_at: 0,
}

async function stub(page: Page) {
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  await page.route('**/api/v1/**', async route => {
    const url = new URL(route.request().url())
    const json = (body: unknown, status = 200) =>
      route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/gateway/mailboxes') return json({ server_time: Date.now(), items: [{ mailbox, message_count: 0, unread_count: 0 }] })
    if (url.pathname === '/api/v1/gateway/messages') return json({ items: [] })
    if (url.pathname === '/api/v1/gateway/domains') return json([domain])
    if (url.pathname === '/api/v1/gateway/policies') return json([])
    return json({ items: [], unread_total: 0 })
  })
}

async function login(page: Page) {
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-flip-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await expect(page.getByRole('heading', { name: 'All Inboxes' })).toBeVisible()
}

const card = (page: Page) => page.locator('.flip-card')

test('flips with the header button, the F key and the gateway return button', async ({ page }) => {
  await stub(page)
  await login(page)

  // The gateway face stays unmounted until the first flip; after that it is kept
  // alive. Role queries skip the aria-hidden subtree, so mount evidence goes
  // through the DOM path instead.
  await expect(page.locator('.flip-face--back h1')).toHaveCount(0)

  // 1. header gateway button click
  await page.getByRole('button', { name: '翻转到临时邮箱网关' }).click()
  await expect(card(page)).toHaveAttribute('data-state', 'gateway')
  await expect(page.getByRole('heading', { name: 'TempMail Gateway' })).toBeVisible()

  // 2. global F key back to mail
  await page.keyboard.press('F')
  await expect(card(page)).toHaveAttribute('data-state', 'mail')

  // 3. click gateway button again
  await page.getByRole('button', { name: '翻转到临时邮箱网关' }).click()
  await expect(card(page)).toHaveAttribute('data-state', 'gateway')

  // 4. gateway-side return button
  await page.getByRole('button', { name: '返回主邮箱' }).click()
  await expect(card(page)).toHaveAttribute('data-state', 'mail')
  await expect(page.locator('.flip-face--back h1')).toHaveCount(1)
})

test('the inactive face is inert: hidden from clicks and unfocusable', async ({ page }) => {
  await stub(page)
  await login(page)

  // Before any flip: back face present but marked aria-hidden, workspace unmounted.
  await expect(page.locator('.flip-face--back')).toHaveAttribute('aria-hidden', 'true')
  await expect(page.locator('.flip-face--back h1')).toHaveCount(0)

  await page.keyboard.press('F')
  await expect(card(page)).toHaveAttribute('data-state', 'gateway')

  // Now the front face must not accept focus, even programmatically.
  await expect(page.locator('.flip-face--front')).toHaveJSProperty('inert', true)
  await expect(page.locator('.flip-face--front')).toHaveAttribute('aria-hidden', 'true')
  const frontFocused = await page.evaluate(() => {
    const el = document.querySelector<HTMLElement>('.flip-face--front button')
    if (!el) return false
    el.focus()
    return document.activeElement === el
  })
  expect(frontFocused).toBe(false)

  // And a real click on it must not register: the face is visibility-hidden, so
  // Playwright's actionability check never lets it receive the event.
  await expect(page.locator('.flip-face--front')).toHaveCSS('visibility', 'hidden')
})

test('flipping causes zero layout shift and never scrolls horizontally', async ({ page }) => {
  await page.addInitScript(() => {
    const target = window as unknown as { __cls: number }
    target.__cls = 0
    new PerformanceObserver(list => {
      for (const entry of list.getEntries() as (PerformanceEntry & { hadRecentInteraction?: boolean; value?: number })[]) {
        if (!entry.hadRecentInteraction) target.__cls += entry.value ?? 0
      }
    }).observe({ type: 'layout-shift', buffered: true })
  })
  await page.setViewportSize({ width: 1280, height: 720 })
  await stub(page)
  await login(page)

  // Warm-up flip: mounts the gateway face and lets its first-paint data settle.
  await page.keyboard.press('F')
  await expect(card(page)).toHaveAttribute('data-state', 'gateway')
  await expect(page.locator('.flip-face--back h1')).toHaveText('TempMail Gateway')
  // Wait for the gateway's first-paint data to land too, so those mount shifts
  // are behind the reset line rather than charged to the flip.
  await expect(page.locator('.flip-face--back').getByText('inbox@mail.example')).toBeVisible()
  await page.waitForTimeout(300)
  // The claim under test is that the *flip transition* shifts nothing, so zero
  // the score only once both faces and their data are mounted.
  await page.evaluate(() => { (window as unknown as { __cls: number }).__cls = 0 })

  // Keyboard-only flips so no shift gets excused by "recent interaction".
  await page.keyboard.press('F')
  await expect(card(page)).toHaveAttribute('data-state', 'mail')
  await page.keyboard.press('F')
  await expect(card(page)).toHaveAttribute('data-state', 'gateway')

  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
  expect(overflow).toBeLessThanOrEqual(0)

  // Buffered observer entries flush on the next task.
  await page.waitForTimeout(300)
  const cls = await page.evaluate(() => (window as unknown as { __cls: number }).__cls)
  // Absolute zero is unattainable against Chromium subpixel rounding; a real
  // pane-level reflow scores 0.05-0.3, so this still fails loudly on regression.
  expect(cls).toBeLessThan(0.001)
})

test('reduced motion still completes the flip via the fallback timer', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await stub(page)
  await login(page)

  await page.getByRole('button', { name: '翻转到临时邮箱网关' }).click()
  // Animation is suppressed, so the 760ms state fallback is what settles the face.
  await expect(card(page)).toHaveAttribute('data-state', 'gateway', { timeout: 3000 })
  await expect(page.getByRole('heading', { name: 'TempMail Gateway' })).toBeVisible()
})
