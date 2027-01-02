import { createServer, request as forward } from 'node:http'
import type { AddressInfo } from 'node:net'
import { expect, test, type Page } from '@playwright/test'

// What needs a real browser of the things the page took over from the apps: the frame a message is shown in, a link that
// leaves it, a request that outlives the page, and a finger.

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }
const message = (id: number, extra: Record<string, unknown> = {}) => ({
  id, account_id: 1, direction: 'incoming', subject: `第${id}封`, sender: `发件人${id} <s${id}@example.com>`, recipients: 'mail@example.com', from: `["发件人${id} <s${id}@example.com>"]`,
  to: '["mail@example.com"]', cc: '[]', bcc: '[]', snippet: '摘要', body_state: 'ready', received_at: Date.now() - id * 1000, is_read: true, is_starred: false, has_attachments: false, ...extra,
})
const body = '<p>正文 <a href="https://files.example.cn/a?b=1&amp;c=2">图纸</a></p><details data-nexusmail-earlier="2"><summary></summary><blockquote>旧信</blockquote></details>'
  + '<img data-nexusmail-remote-src="https://cdn.example.com/a.png" width="40" height="40"><img data-nexusmail-tracker="">'

async function start(page: Page) {
  const batches: { ids: number[] }[] = []
  let mail = [1, 2, 3, 4].map(id => message(id))
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  await page.context().route('https://cdn.example.com/**', route => route.fulfill({ status: 200, contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="40" height="40"/>' }))
  await page.context().route('**/api/v1/**', async route => {
    const url = new URL(route.request().url())
    const json = (value: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(value) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 600_000 }, 201)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/messages/batch') {
      const sent = route.request().postDataJSON() as { ids: number[] }
      batches.push(sent)
      mail = mail.filter(item => !sent.ids.includes(item.id))
      return json({ done: sent.ids, failed: [] })
    }
    const one = /^\/api\/v1\/messages\/(\d+)$/.exec(url.pathname)
    if (one) return json({ message: { ...message(Number(one[1])), body_html: body, body_text: '正文' }, attachments: [] })
    if (url.pathname === '/api/v1/messages') return json({ items: mail, unread_total: 0 })
    return json({ items: [] })
  })
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await expect(page.getByRole('button', { name: /第1封/ })).toBeVisible()
  return batches
}
const row = (page: Page, id: number) => page.getByRole('listitem').filter({ hasText: `第${id}封` })

test('ticks rows without moving the list, and takes a deletion back', async ({ page }) => {
  const batches = await start(page)
  const before = await row(page, 2).boundingBox()
  await row(page, 2).hover()
  // Measured under the pointer, which lifts a row by a pixel.
  await page.waitForTimeout(250)
  const time = await row(page, 2).locator('time').boundingBox()
  await row(page, 2).getByRole('checkbox').click()
  expect(await row(page, 2).boundingBox()).toEqual(before)
  const after = (await row(page, 2).locator('time').boundingBox())!
  expect(after.x).toBe(time!.x)
  // A ticked row is not lifted.
  expect(Math.abs(after.y - time!.y)).toBeLessThanOrEqual(1)
  await page.getByRole('button', { name: /第4封/ }).click({ modifiers: ['Shift'] })
  await expect(page.getByRole('heading', { level: 1, name: '已选 3 封' })).toBeVisible()
  await page.getByRole('toolbar').getByRole('button', { name: '删除' }).click()
  await expect(row(page, 3)).toHaveCount(0)
  await page.keyboard.press('ControlOrMeta+z')
  await expect(row(page, 3)).toBeVisible()
  expect(batches).toEqual([])
})

// A request a page makes while it goes is out of Playwright's sight, so a real server answers here and says what reached it.
test('sends what was held back when the page is closed', async ({ page, baseURL }) => {
  const arrived: unknown[] = []
  const server = createServer((request, response) => {
    const path = new URL(request.url!, 'http://server').pathname
    if (!path.startsWith('/api/')) {
      request.pipe(forward(new URL(request.url!, baseURL), { method: request.method, headers: request.headers }, answer => { response.writeHead(answer.statusCode!, answer.headers); answer.pipe(response) }))
      return
    }
    let sent = ''
    request.on('data', part => { sent += part }).on('end', () => {
      if (path === '/api/v1/messages/batch') arrived.push({ csrf: request.headers['x-csrf-token'], ...JSON.parse(sent) })
      response.setHeader('content-type', 'application/json')
      response.end(JSON.stringify(path === '/api/v1/accounts' ? { items: [account] } : path === '/api/v1/messages' ? { items: [message(1), message(2)], unread_total: 0 } : { items: [], done: [], failed: [] }))
    })
  })
  await new Promise<void>(resolve => { server.listen(0, '127.0.0.1', resolve) })
  try {
    await page.addInitScript(() => { if (self === top) { localStorage.setItem('nexusmail.csrf', 'e2e-csrf'); localStorage.setItem('nexusmail.session-expires', String(Date.now() + 600_000)) } })
    await page.goto(`http://127.0.0.1:${(server.address() as AddressInfo).port}/`)
    await row(page, 1).hover()
    await row(page, 1).getByRole('button', { name: '归档' }).click()
    await expect(page.getByRole('button', { name: '撤销' })).toBeVisible()
    expect(arrived).toEqual([])
    await page.close()
    await expect.poll(() => arrived).toEqual([{ csrf: 'e2e-csrf', ids: [1], archive: true }])
  } finally { server.closeAllConnections(); server.close() }
})

test('opens a link of a message at the page that shows its address', async ({ page }) => {
  await start(page)
  await page.getByRole('button', { name: /第1封/ }).click()
  const frame = page.frameLocator('iframe[title="邮件正文"]')
  await expect(frame.getByText('旧信')).toBeHidden()
  await frame.locator('summary').click()
  await expect(frame.getByText('旧信')).toBeVisible()
  const [tab] = await Promise.all([page.waitForEvent('popup'), frame.getByText('图纸').click()])
  await expect(tab.getByTestId('address')).toHaveText('https://files.example.cn/a?b=1&c=2')
  const open = tab.getByRole('link', { name: '打开 example.cn' })
  await expect(open).toHaveAttribute('href', 'https://files.example.cn/a?b=1&c=2')
  // It keeps nothing that leads back to the mailbox.
  expect(await tab.evaluate(() => window.opener)).toBeNull()
})

test('makes the text larger in place', async ({ page }) => {
  await start(page)
  await page.getByRole('button', { name: /第1封/ }).click()
  const word = page.frameLocator('iframe[title="邮件正文"]').getByText('图纸')
  const before = (await word.boundingBox())!
  await page.getByRole('button', { name: '更多操作' }).click()
  for (let step = 0; step < 4; step++) await page.getByRole('menuitem', { name: '大一号' }).click()
  await expect.poll(async () => ((await word.boundingBox())!.height / before.height).toFixed(2)).toBe('1.25')
  await page.getByRole('button', { name: '显示图片' }).click({ force: true })
  await expect(page.frameLocator('iframe[title="邮件正文"]').locator('img[src^="https://cdn.example.com"]')).toBeVisible()
})

test.describe('with a finger', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true })
  test('holding a row ticks it, and a tap then ticks another', async ({ page }) => {
    await start(page)
    const box = (await row(page, 2).boundingBox())!
    const touch = await page.context().newCDPSession(page)
    await touch.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x: box.x + 60, y: box.y + 30 }] })
    await expect(page.getByRole('heading', { level: 1, name: '已选 1 封' })).toBeVisible()
    await touch.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] })
    await page.getByRole('button', { name: /第3封/ }).tap()
    await expect(page.getByRole('heading', { level: 1, name: '已选 2 封' })).toBeVisible()
    const width = await page.evaluate(() => document.documentElement.scrollWidth)
    expect(width).toBe(390)
  })
})
