import { expect, test } from '@playwright/test'

// What needs a real browser of the pages that open inside the settings: the one field over six boxes, the place the settings
// are left at, and a narrow window.

test('signs in with a code, and comes back to where the settings were left', async ({ page }) => {
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  await page.context().route('**/api/v1/**', async route => {
    const path = new URL(route.request().url()).pathname
    const json = (value: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(value) })
    if (path === '/api/v1/auth/session') return route.request().postDataJSON().code === '482913' ? json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 600_000 }, 201) : json({ error: { code: 'sign_in_code_required', message: '' } }, 401)
    if (path === '/api/v1/auth/sign-in-code') return json({ enabled: true, recovery_codes_left: 8 })
    if (path === '/api/v1/backup') return json({ accounts: 1, oauth_clients: 0, domains: 0, policies: 0, push_targets: 0 })
    return json({ items: [] })
  })
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.keyboard.press('Enter')
  // The field has the focus by itself, and a key typed by mistake goes the usual way.
  await expect(page.getByLabel('验证码')).toBeFocused()
  await page.keyboard.type('4829')
  await page.keyboard.press('Backspace')
  await page.keyboard.type('913')
  await page.keyboard.press('Enter')
  await page.getByRole('button', { name: '设置' }).first().click()
  const dialog = page.getByRole('dialog')
  const row = dialog.getByText('从备份恢复')
  await row.scrollIntoViewIfNeeded()
  const place = await row.boundingBox(), size = await dialog.boundingBox()
  await dialog.getByRole('button', { name: '导出' }).click()
  await expect(row).toBeHidden()
  expect(await dialog.boundingBox()).toEqual(size)
  await page.keyboard.press('Escape')
  await expect(dialog.getByRole('heading', { name: '设置' })).toBeVisible()
  expect(await row.boundingBox()).toEqual(place)
  await expect(dialog.getByRole('button', { name: '导出' })).toBeFocused()

  await page.setViewportSize({ width: 360, height: 640 })
  for (const open of [() => dialog.getByRole('button', { name: '导出' }).click(), () => dialog.getByRole('switch', { name: '登录时再要一个验证码' }).click()]) {
    await open()
    expect(await dialog.evaluate(panel => [...panel.querySelectorAll('*')].filter(node => node.checkVisibility() && node.scrollWidth > node.clientWidth + 1 && getComputedStyle(node).overflowX !== 'visible' && getComputedStyle(node).textOverflow !== 'ellipsis').length)).toBe(0)
    await page.keyboard.press('Escape')
  }
})
