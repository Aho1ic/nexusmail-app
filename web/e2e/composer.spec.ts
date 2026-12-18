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
