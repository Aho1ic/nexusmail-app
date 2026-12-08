import { expect, test, type Page } from '@playwright/test'

// The OAuth handshake is the only flow in the app that leaves the page and comes
// back, and unit tests can only stub `window.open`. What they cannot show is the
// half that matters here: a real second window loads the same bundle on the
// callback's redirect target, hands the outcome to the window that opened it, and
// closes itself — with the mailbox behind it still mounted.
//
// The consent screen itself is stood in for by the SPA's own callback URL: driving
// a real Google or Microsoft login is not automatable, and the part under test
// starts where the provider's redirect lands.

const account = { id: 1, email: 'me@gmail.com', display_name: 'Gmail', provider: 'gmail', status: 'connecting' }

async function stubAPI(page: Page, outcome: string, accounts: () => unknown[], clients: unknown[] = []) {
  const posted: Record<string, unknown>[] = []
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const json = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (url.pathname === '/api/v1/oauth/clients') return json({ items: clients })
    if (url.pathname === '/api/v1/accounts' && request.method() === 'POST') {
      posted.push(request.postDataJSON())
      // The provider's consent screen is skipped: the popup is pointed at the
      // callback the real redirect would have landed on.
      return json({ authorization_url: `${url.origin}/?oauth=${outcome}` }, 202)
    }
    if (url.pathname === '/api/v1/accounts') return json({ items: accounts() })
    return json({ items: [] })
  })
  return posted
}

async function openDialog(page: Page) {
  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await expect(page.getByRole('heading', { name: 'All Inboxes' })).toBeVisible()
  const openFolders = page.getByRole('button', { name: '打开文件夹' })
  if (await openFolders.isVisible()) await openFolders.click()
  await page.getByRole('button', { name: '连接邮箱' }).click()
  await expect(page.getByText('选择邮箱服务商')).toBeVisible()
}

test('completes an OAuth connection in a popup and keeps the mailbox mounted', async ({ page }) => {
  let accounts: unknown[] = []
  const posted = await stubAPI(page, 'success', () => accounts)
  await openDialog(page)

  await page.getByRole('button', { name: /^Gmail\b/ }).click()
  // No credential field on this path — the whole point of the OAuth branch.
  await expect(page.getByLabel('授权码')).toHaveCount(0)
  await page.getByLabel('显示名称').fill('个人 Gmail')

  accounts = [account]
  const popup = page.waitForEvent('popup')
  await page.getByRole('button', { name: '使用网页授权' }).click()

  // The popup relays the outcome and closes itself; nothing is left for the user
  // to dismiss.
  await (await popup).waitForEvent('close', { timeout: 15_000 })

  expect(posted).toEqual([{ provider: 'gmail', display_name: '个人 Gmail', auth: { type: 'oauth2' } }])
  // The dialog closed on success and the account list refreshed. Both are only
  // observable because the mailbox behind the popup was never navigated away —
  // which is exactly what the old full-page redirect destroyed. The refreshed
  // sidebar row carries the fixture account's title line only.
  await expect(page.getByText('选择邮箱服务商')).toHaveCount(0)
  await expect(page.getByText('Gmail', { exact: true })).toBeVisible()
})

test('reports the reason when authorization fails and allows a retry', async ({ page }) => {
  const posted = await stubAPI(page, 'error&reason=access_denied', () => [])
  await openDialog(page)

  // Hotmail is a chip of its own but authorizes as Outlook, which is the only
  // provider value the server accepts for it.
  await page.getByRole('button', { name: /^Hotmail\b/ }).click()

  const popup = page.waitForEvent('popup')
  await page.getByRole('button', { name: '使用网页授权' }).click()
  await (await popup).waitForEvent('close', { timeout: 15_000 })

  expect(posted).toEqual([{ provider: 'outlook', display_name: '', auth: { type: 'oauth2' } }])
  await expect(page.getByRole('alert')).toContainText('access_denied')
  // The dialog stays usable rather than parking on a spinner.
  await expect(page.getByRole('button', { name: '使用网页授权' })).toBeEnabled()
  await expect(page.getByLabel('授权码', { exact: true })).toHaveCount(0)
  await expect(page.getByLabel('App 专用密码')).toHaveCount(0)
})

for (const provider of [
  { label: 'QQ', credential: '授权码', help: 'https://help.mail.qq.com/detail/0/1087' },
  { label: '163', credential: '授权码', help: 'https://help.mail.163.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089' },
  { label: '126', credential: '授权码', help: 'https://help.mail.126.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089' },
  { label: 'iCloud', credential: 'App 专用密码', help: 'https://support.apple.com/en-us/102654' },
]) {
  test(`explains the ${provider.label} fallback with usable official help on a compact screen`, async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 640 })
    const posted = await stubAPI(page, 'success', () => [])
    await openDialog(page)
    await page.getByRole('button', { name: new RegExp(`^${provider.label}\\b`) }).click()

    const dialog = page.getByRole('dialog', { name: '连接邮箱' })
    await expect(dialog).toBeInViewport({ ratio: 1 })
    await expect(dialog.getByText(/2026-10-15.*NexusMail.*尚未验证/)).toBeVisible()
    await expect(dialog.getByText(/而非网页登录密码/)).toBeVisible()
    await expect(dialog.getByLabel(provider.credential, { exact: true })).toHaveAttribute('type', 'password')
    const help = dialog.getByRole('link', { name: '查看服务商官方帮助' })
    await help.scrollIntoViewIfNeeded()
    await expect(help).toBeInViewport()
    await expect(help).toHaveAttribute('href', provider.help)
    await expect(help).toHaveAttribute('rel', 'noreferrer')
    if (provider.label === 'QQ') {
      // QQ also links straight to the settings that generate the code.
      const settings = dialog.getByRole('link', { name: '打开 QQ 邮箱「账号与安全」' })
      await expect(settings).toHaveAttribute('href', 'https://wx.mail.qq.com/account/index#/?tab=safety')
      await expect(settings).toHaveAttribute('rel', 'noreferrer')
    }
    await expect(dialog.getByRole('button', { name: '使用网页授权' })).toHaveCount(0)
    await dialog.getByRole('button', { name: '继续' }).scrollIntoViewIfNeeded()
    await expect(dialog.getByRole('button', { name: '继续' })).toBeInViewport()
    expect(posted).toEqual([])
  })
}

for (const provider of [
  { label: 'Gmail', backend: 'gmail' },
  { label: 'Outlook', backend: 'outlook' },
  { label: 'Hotmail', backend: 'outlook' },
]) {
  test(`offers client setup rather than a mailbox password for unconfigured ${provider.label}`, async ({ page }) => {
    const posted = await stubAPI(page, 'success', () => [], [{
      provider: provider.backend, configured: false, source: 'none', client_id: '',
      redirect_uri: `http://localhost:13737/api/v1/oauth/${provider.backend}/callback`,
      env_client_id_key: 'NEXUSMAIL_OAUTH_CLIENT_ID', env_client_secret_key: 'NEXUSMAIL_OAUTH_CLIENT_SECRET',
    }])
    await openDialog(page)
    await page.getByRole('button', { name: new RegExp(`^${provider.label}\\s*需先配置 OAuth Client`) }).click()

    await expect(page.getByText(`还不能授权：缺少 ${provider.label} 的 OAuth Client`)).toBeVisible()
    await expect(page.getByLabel(`${provider.label} Client ID`)).toBeVisible()
    await expect(page.getByLabel('授权码', { exact: true })).toHaveCount(0)
    await expect(page.getByLabel('App 专用密码')).toHaveCount(0)
    await expect(page.getByLabel('邮箱地址')).toHaveCount(0)
    await expect(page.getByRole('button', { name: '使用网页授权' })).toHaveCount(0)
    await expect(page.getByRole('button', { name: '手动输入 OAuth 授权码' })).toHaveCount(0)
    expect(posted).toEqual([])
  })
}

test('keeps the one-time manual OAuth callback flow distinct from mailbox passwords', async ({ page }) => {
  let accounts: unknown[] = []
  const posted = await stubAPI(page, 'success', () => accounts)
  const completed: unknown[] = []
  await page.route('**/api/v1/oauth/gmail/authorize', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      authorization_url: 'https://consent.example.test/authorize?state=manual-state',
      state: 'manual-state',
      redirect_uri: 'https://gateway.example.test/api/v1/oauth/gmail/callback',
    }),
  }))
  await page.route('**/api/v1/oauth/gmail/code', route => {
    completed.push(route.request().postDataJSON())
    expect(route.request().headers()['x-csrf-token']).toBe('e2e-csrf')
    accounts = [account]
    return route.fulfill({ status: 201, contentType: 'application/json', body: JSON.stringify(account) })
  })
  await openDialog(page)
  await page.getByRole('button', { name: /^Gmail\b/ }).click()
  await page.getByRole('button', { name: '手动输入 OAuth 授权码' }).click()
  await expect(page.getByText(/一次性 OAuth 授权码，不是邮箱授权码或 App 专用密码/)).toBeVisible()
  await expect(page.getByText(/state\/PKCE.*手动粘贴不能绕过回跳地址校验/)).toBeVisible()
  await page.getByRole('button', { name: '获取授权链接' }).click()
  await expect(page.getByRole('link')).toHaveAttribute('href', 'https://consent.example.test/authorize?state=manual-state')

  const callback = 'https://gateway.example.test/api/v1/oauth/gmail/callback?code=one-time-code&state=manual-state'
  await page.getByLabel('OAuth 授权码或回跳地址').fill(callback)
  await page.getByLabel('OAuth 授权码或回跳地址').press('Enter')
  await expect(page.getByRole('dialog', { name: '连接邮箱' })).toHaveCount(0)
  expect(completed).toEqual([{ state: 'manual-state', code: callback }])
  expect(posted).toEqual([])
  await expect(page.getByText('Gmail', { exact: true })).toBeVisible()
})
