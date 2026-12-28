import { expect, test } from '@playwright/test'

// 2026-12-18 R05/R06: the composer lists every file the mail will carry. A draft opened again from 草稿与发件箱
// shows the files stored with it, each removable; a file whose upload failed stays marked until it is retried or
// removed, and the send waits for that. Served from fixtures; no mailbox is reached.

const account = { id: 1, email: 'mail@example.com', display_name: '工作邮箱', provider: 'qq', status: 'connected' }
const draft = {
  id: 501, account_id: 1, revision: 3, to: '["new@example.com"]', cc: '[]', bcc: '[]', subject: '季度报告', body_text: '见附件',
  status: 'draft', remote_sync_state: 'synced', updated_at: Date.now(),
}
const stored = [
  { id: 31, draft_id: 501, filename: '报告.pdf', content_type: 'application/pdf', size_bytes: 1_258_291, position: 0, created_at: 0 },
  { id: 32, draft_id: 501, filename: '数据.xlsx', content_type: 'application/vnd.ms-excel', size_bytes: 348_160, position: 1, created_at: 0 },
]

test('a reopened draft lists its files, removes one and holds the send for a failed upload', async ({ page }, info) => {
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  const deleted: string[] = []
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const json = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/drafts' && request.method() === 'GET') return json({ items: [draft] })
    if (url.pathname === '/api/v1/drafts/501' && request.method() === 'GET') return json({ draft, attachments: stored })
    if (url.pathname === '/api/v1/drafts/501' && request.method() === 'PATCH') return json({ ...draft, revision: 4 })
    if (url.pathname.startsWith('/api/v1/drafts/501/attachments/') && request.method() === 'DELETE') {
      deleted.push(url.pathname)
      return route.fulfill({ status: 204 })
    }
    if (url.pathname === '/api/v1/drafts/501/attachments') return json({ error: { code: 'internal', message: '上传中断', request_id: 'e2e' } }, 500)
    return json({ items: [] })
  })

  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await page.getByRole('button', { name: /草稿与发件箱/ }).click()
  await page.getByRole('button', { name: '编辑' }).click()

  const composer = page.getByRole('dialog', { name: '新邮件' })
  await expect(composer.getByText('随信附件 2 个')).toBeVisible()
  await expect(composer.getByText('报告.pdf · 1.2 MB')).toBeVisible()

  await composer.getByLabel('添加附件').setInputFiles({ name: '合同.docx', mimeType: 'application/octet-stream', buffer: Buffer.from('docx') })
  await expect(composer.getByText('合同.docx 没有上传成功')).toBeVisible()
  await expect(composer.getByText('先重试或移除合同.docx')).toBeVisible()
  await expect(composer.getByRole('button', { name: '发送' })).toBeDisabled()
  await page.screenshot({ path: info.outputPath('composer-files.png') })

  await composer.getByRole('button', { name: '移除 合同.docx' }).click()
  await expect(composer.getByRole('button', { name: '发送' })).toBeEnabled()
  await composer.getByRole('button', { name: '移除 报告.pdf' }).click()
  await expect(composer.getByText('随信附件 1 个')).toBeVisible()
  expect(deleted).toEqual(['/api/v1/drafts/501/attachments/31'])
})

// 2026-12-28 C1-01: closing used to lose what could not be stored. The window stays, says why, and asks.
test('a composer whose text cannot be stored asks before it closes', async ({ page }, info) => {
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  let down = true
  const stored: { to: string[]; body_text: string }[] = []
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const json = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    if (url.pathname === '/api/v1/auth/session') return json({ csrf_token: 'e2e-csrf', expires_at: Date.now() + 60_000 }, 201)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/drafts' && request.method() === 'POST') {
      if (down) return json({ error: { code: 'internal', message: '服务器暂时不可用', request_id: 'e2e' } }, 503)
      stored.push(request.postDataJSON())
      return json({ ...draft, id: 502, revision: 1 }, 201)
    }
    return json({ items: [] })
  })

  await page.goto('/')
  await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
  await page.getByRole('button', { name: '进入 NexusMail' }).click()
  await page.getByRole('button', { name: '写邮件' }).first().click()
  const composer = page.getByRole('dialog', { name: '新邮件' })
  await composer.getByLabel('收件人').fill('张三')
  await composer.getByPlaceholder('写点什么…').fill('写了很久的正文')
  await page.keyboard.press('Escape')
  const question = composer.getByRole('alertdialog', { name: '内容没有保存' })
  await expect(question).toBeVisible()
  await page.screenshot({ path: info.outputPath('composer-unsaved.png') })
  await question.getByRole('button', { name: '继续编辑' }).click()
  await expect(composer.getByPlaceholder('写点什么…')).toHaveValue('写了很久的正文')

  down = false
  await page.keyboard.press('Escape')
  await expect(composer).toBeHidden()
  expect(stored).toMatchObject([{ to: [], body_text: '写了很久的正文' }])
})

// Second review of 2026-12-28, N-20/N-21: a file added in another window stops the send until it was seen, and a mail the
// session ended under is there again after signing in.
test('a send stops for a file added elsewhere, and a mail outlives the session', async ({ page }, info) => {
  await page.routeWebSocket('**/api/v1/ws', () => undefined)
  let signedOut = false
  let revision = 1
  let files: typeof stored = []
  let text = ''
  const sent: (string | null)[] = []
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const json = (body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    const now = () => ({ ...draft, id: 503, revision, subject: '', body_text: text })
    if (url.pathname === '/api/v1/auth/session') { signedOut = false; return json({ csrf_token: `e2e-csrf-${Date.now()}`, expires_at: Date.now() + 60_000 }, 201) }
    if (signedOut) return json({ error: { code: 'authentication_required', message: 'authentication required', request_id: 'e2e' } }, 401)
    if (url.pathname === '/api/v1/accounts') return json({ items: [account] })
    if (url.pathname === '/api/v1/drafts' && request.method() === 'POST') { text = request.postDataJSON().body_text; return json(now(), 201) }
    if (url.pathname === '/api/v1/drafts/503' && request.method() === 'PATCH') { revision++; text = request.postDataJSON().body_text; return json(now()) }
    if (url.pathname === '/api/v1/drafts/503') return json({ draft: now(), attachments: files })
    if (url.pathname === '/api/v1/drafts/503/send') { sent.push(request.headers()['if-match'] ?? null); return json({ id: 503, status: 'queued' }, 202) }
    return json({ items: [] })
  })
  const signIn = async () => {
    await page.getByLabel('API Key').fill('e2e-api-key-123456789012345678901')
    await page.getByRole('button', { name: '进入 NexusMail' }).click()
  }

  await page.goto('/')
  await signIn()
  await page.getByRole('button', { name: '写邮件' }).click()
  const composer = page.getByRole('dialog', { name: '新邮件' })
  await composer.getByLabel('收件人').fill('new@example.com')
  await composer.getByPlaceholder('写点什么…').fill('第一段')
  await expect(composer.getByText('已同步到远端')).toBeVisible()
  signedOut = true
  await composer.getByPlaceholder('写点什么…').fill('第一段\n会话过期时写的第二段')
  await expect(page.getByLabel('API Key')).toBeVisible()
  await signIn()
  await expect(composer.getByPlaceholder('写点什么…')).toHaveValue('第一段\n会话过期时写的第二段')
  await page.screenshot({ path: info.outputPath('composer-after-sign-in.png') })

  files = [stored[0]]
  await composer.getByRole('button', { name: '发送' }).click()
  await expect(composer.getByText('这封草稿还带有附件：报告.pdf。请核对后再点发送')).toBeVisible()
  await expect(composer.getByText('报告.pdf · 1.2 MB')).toBeVisible()
  await page.screenshot({ path: info.outputPath('composer-file-from-elsewhere.png') })
  expect(sent).toEqual([])
  await composer.getByRole('button', { name: '发送' }).click()
  await expect(composer).toBeHidden()
  expect(sent).toEqual([String(revision)])
  expect(text).toBe('第一段\n会话过期时写的第二段')
})
