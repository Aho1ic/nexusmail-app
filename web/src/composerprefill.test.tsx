import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Composer } from './components/Composer'
import type { Account, Draft, Message } from './types'

// composer.test.tsx pins the one-draft invariant across the autosave chain. This
// covers the rest of the component: what a reply and a reopened draft prefill, the
// attachment path, and every failure that must leave the window usable — a composer
// that swallows an error loses whatever the user typed.

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

const accounts: Account[] = [
  { id: 1, email: 'me@qq.com', display_name: '主号', provider: 'qq', status: 'connected' },
  { id: 2, email: 'alt@163.com', display_name: '', provider: '163', status: 'connected' },
]

function draft(overrides: Partial<Draft> = {}): Draft {
  return {
    id: 501, account_id: 1, revision: 3, to: '[]', cc: '[]', bcc: '[]', subject: '', body_text: '',
    status: 'draft', remote_sync_state: 'dirty', updated_at: 0, ...overrides,
  }
}

function message(overrides: Partial<Message> = {}): Message {
  return {
    id: 9, account_id: 1, direction: 'incoming', subject: '发布计划', sender: 'Ada Lovelace <ada@example.com>',
    recipients: '[]', from: '', to: '', cc: '', bcc: '', snippet: '周五之前给我答复', body_state: 'ready',
    received_at: 0, is_read: true, is_starred: false, has_attachments: false, ...overrides,
  }
}

type Call = { url: string; method: string; body: string | null }

// What the handler says of drafts and their files is remembered: a send reads the draft once more, and a handler that has
// nothing to say about that gets the answer a server would give.
function stubAPI(handler: (call: Call) => Response | Promise<Response>) {
  const calls: Call[] = []
  const drafts = new Map<string, { draft: Draft; attachments: unknown[] }>()
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const body = init?.body
    const call: Call = {
      url: String(input),
      method: (init?.method ?? 'GET').toUpperCase(),
      body: body instanceof FormData ? `form:${(body.get('file') as File | null)?.name ?? ''}` : body ? String(body) : null,
    }
    calls.push(call)
    const response = await handler(call)
    const [, id, files] = call.url.match(/^\/api\/v1\/drafts(?:\/(\d+))?(\/attachments)?$/) ?? []
    if (!call.url.startsWith('/api/v1/drafts')) return response
    const said = await response.clone().json().catch(() => null)
    if (call.method === 'GET' && id && !said?.draft && drafts.has(id)) return json(drafts.get(id))
    if (response.ok && files && call.method === 'POST' && said?.id) drafts.get(id)?.attachments.push(said)
    else if (response.ok && !files && ['POST', 'PATCH'].includes(call.method) && said?.revision) {
      drafts.set(String(said.id), { draft: said, attachments: drafts.get(String(said.id))?.attachments ?? [] })
    }
    return response
  })
  vi.stubGlobal('fetch', fetchMock)
  return calls
}

function open(props: Partial<Parameters<typeof Composer>[0]> = {}) {
  const onClose = vi.fn()
  const onSent = vi.fn()
  render(<Composer accounts={accounts} replyTo={null} initialDraft={null} onClose={onClose} onSent={onSent} {...props} />)
  return { onClose, onSent }
}

const field = (label: string) => screen.getByLabelText(label) as HTMLInputElement
const sendButton = () => screen.getByRole('button', { name: /发送/ })

describe('composer prefill', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('starts empty on a fresh compose, with the first account selected', () => {
    open()
    expect(field('收件人').value).toBe('')
    expect(field('主题').value).toBe('')
    expect(screen.getByRole('combobox')).toHaveValue('1')
    // Nothing saved yet, and the button must not offer to send an empty address.
    expect(screen.getByText('尚未保存')).toBeInTheDocument()
    expect(sendButton()).toBeDisabled()
  })

  it('addresses a reply to the sender and prefixes the subject once', () => {
    open({ replyTo: message() })
    // The display name is stripped; only the address is usable as a recipient.
    expect(field('收件人').value).toBe('ada@example.com')
    expect(field('主题').value).toBe('Re: 发布计划')
    // Without a loaded body the quote falls back to the snippet, which is all a
    // feed row carries. Every quoted line is marked, header included.
    const body = (screen.getByPlaceholderText('写点什么…') as HTMLTextAreaElement).value
    expect(body.startsWith('\n\n> 在 ')).toBe(true)
    expect(body).toContain('Ada Lovelace 写道：\n> 周五之前给我答复')
    expect(sendButton()).toBeEnabled()
  })

  // 2026-12-01 R12: lists and support desks set Reply-To; a reply goes there, and to
  // the structured From before any address dug out of the sender text.
  it('addresses a reply to Reply-To, then to From', () => {
    open({ replyTo: message({ reply_to: JSON.stringify(['Support <help@desk.example>']), from: JSON.stringify(['Ada <ada@example.com>']) }) })
    expect(field('收件人').value).toBe('help@desk.example')
    cleanup()
    open({ replyTo: message({ reply_to: '[]', from: JSON.stringify(['"Lovelace, Ada" <ada@example.com>']), sender: 'Ada' }) })
    expect(field('收件人').value).toBe('ada@example.com')
    cleanup()
    open({ replyTo: message({ reply_to: JSON.stringify(['a@list.example', 'b@list.example']) }) })
    expect(field('收件人').value).toBe('a@list.example, b@list.example')
  })

  it('does not stack Re: when replying to a reply', () => {
    cleanup()
    open({ replyTo: message({ subject: 'Re: 发布计划' }) })
    expect(field('主题').value).toBe('Re: 发布计划')
    cleanup()
    open({ replyTo: message({ subject: 're:  发布计划' }) })
    expect(field('主题').value).toBe('Re: 发布计划')
  })

  it('leaves the recipient empty when the sender header carries no address', () => {
    open({ replyTo: message({ sender: 'no-reply' }) })
    expect(field('收件人').value).toBe('')
    // Nothing to reply to: sending would fail server-side, so the button is closed.
    expect(sendButton()).toBeDisabled()
  })

  // The account a reply is answered from must be the one the original arrived on.
  // Only initialDraft was read here, so every reply composed from a second mailbox
  // was owned by accounts[0]: the recipient got an answer from an address they never
  // wrote to, and the copy landed in the wrong account's Sent folder.
  it('answers from the account the original arrived on', async () => {
    const calls = stubAPI(call => call.method === 'POST' && call.url === '/api/v1/drafts'
      ? json(draft({ id: 901, account_id: 2, revision: 1 }), 201)
      : json({ id: 901, status: 'queued' }, 202))
    open({ replyTo: message({ account_id: 2 }) })
    expect(screen.getByRole('combobox')).toHaveValue('2')

    // The picker alone is not the contract: what the draft is actually stored under
    // is what decides the envelope sender.
    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url.endsWith('/send'))).toBe(true))
    const created = calls.find(call => call.method === 'POST' && call.url === '/api/v1/drafts')
    expect(JSON.parse(created!.body!).account_id).toBe(2)
  })

  it('keeps a reopened draft on its own account, whatever is open behind it', () => {
    // App passes replyTo=null when it opens a stored draft, but the draft owns a
    // remote copy under its own account, so its id has to win either way.
    open({ initialDraft: draft({ account_id: 1 }), replyTo: message({ account_id: 2 }) })
    expect(screen.getByRole('combobox')).toHaveValue('1')
  })

  it('falls back to a live account when the reply account no longer exists', async () => {
    // A message stays open after its account is deleted unless it was the selected
    // one. The picker cannot show a deleted id — a single-line select with no matching
    // option resets to the first one — so trusting the reply blindly would
    // display account 1 while saving the draft under an account the server no longer
    // has, and every save and the send would be refused with the composer looking fine.
    const calls = stubAPI(call => call.method === 'POST' && call.url === '/api/v1/drafts'
      ? json(draft({ id: 902, account_id: 1, revision: 1 }), 201)
      : json({ id: 902, status: 'queued' }, 202))
    open({ replyTo: message({ account_id: 99 }) })
    expect(screen.getByRole('combobox')).toHaveValue('1')

    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url.endsWith('/send'))).toBe(true))
    const created = calls.find(call => call.method === 'POST' && call.url === '/api/v1/drafts')
    expect(JSON.parse(created!.body!).account_id).toBe(1)
  })

  it('restores every field of a reopened draft and pins its account', () => {
    open({
      initialDraft: draft({
        account_id: 2, to: JSON.stringify(['a@example.com', 'b@example.com']),
        cc: JSON.stringify(['c@example.com']), bcc: JSON.stringify(['d@example.com']),
        subject: '季度报告', body_text: '见附件',
      }),
    })
    expect(field('收件人').value).toBe('a@example.com, b@example.com')
    expect(field('抄送').value).toBe('c@example.com')
    expect(field('密送').value).toBe('d@example.com')
    expect(field('主题').value).toBe('季度报告')
    expect(screen.getByPlaceholderText('写点什么…')).toHaveValue('见附件')
    // The account is fixed once a draft exists: moving it would orphan the remote
    // copy that was appended under the original account.
    const selector = screen.getByRole('combobox')
    expect(selector).toHaveValue('2')
    expect(selector).toBeDisabled()
  })

  it('tolerates address lists that are not decodable', () => {
    open({ initialDraft: draft({ to: 'not json', cc: '{}', bcc: '' }) })
    expect(field('收件人').value).toBe('')
    expect(field('抄送').value).toBe('')
    expect(field('密送').value).toBe('')
  })

  it('lets the account be chosen while no draft exists yet', () => {
    open()
    const selector = screen.getByRole('combobox')
    expect(selector).toBeEnabled()
    // The nameless account falls back to its address in the list.
    expect(screen.getByRole('option', { name: 'alt@163.com' })).toBeInTheDocument()
    fireEvent.change(selector, { target: { value: '2' } })
    expect(selector).toHaveValue('2')
  })

  it('refuses to send on whitespace alone', () => {
    open()
    fireEvent.change(field('收件人'), { target: { value: '   ' } })
    expect(sendButton()).toBeDisabled()
    fireEvent.change(field('收件人'), { target: { value: ' a@example.com ' } })
    expect(sendButton()).toBeEnabled()
  })

  it('closes at once when nothing was typed, and once it is stored when something was', async () => {
    const calls = stubAPI(() => json(draft(), 201))
    const { onClose } = open()
    fireEvent.click(screen.getByRole('button', { name: '关闭' }))
    expect(onClose).toHaveBeenCalledTimes(1)
    expect(calls).toHaveLength(0)
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(screen.getByRole('button', { name: '关闭' }))
    expect(onClose).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(2))
    expect(calls).toHaveLength(1)
  })
})

describe('composer attachments', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  function pick(name: string) {
    const file = new File(['payload'], name, { type: 'application/pdf' })
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [file] } })
  }

  it('creates the draft it needs before uploading, and reports the filename', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/drafts' && call.method === 'POST') return json(draft({ id: 601, revision: 1 }), 201)
      if (call.url === '/api/v1/drafts/601/attachments') return json({ id: 1, filename: '报告.pdf' }, 201)
      return json({})
    })
    open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    pick('报告.pdf')

    expect(await screen.findByText('已添加 报告.pdf')).toBeInTheDocument()
    expect(calls.map(call => `${call.method} ${call.url}`)).toEqual([
      // The attachment needs an id, so the draft is created first rather than the
      // upload being dropped.
      'POST /api/v1/drafts', 'POST /api/v1/drafts/601/attachments',
    ])
    expect(calls[1].body).toBe('form:报告.pdf')
  })

  it('updates the existing draft instead of creating a second one', async () => {
    const calls = stubAPI(call => {
      if (call.method === 'PATCH') return json(draft({ id: 501, revision: 4 }))
      if (call.url === '/api/v1/drafts/501/attachments') return json({ id: 2 }, 201)
      return json({})
    })
    open({ initialDraft: draft() })
    pick('a.pdf')

    await screen.findByText('已添加 a.pdf')
    expect(calls.filter(call => call.url === '/api/v1/drafts' && call.method === 'POST')).toHaveLength(0)
    // The draft's stored files are read first (2026-12-18 R05); the save before the upload is an update.
    expect(calls.find(call => call.method !== 'GET')?.method).toBe('PATCH')
  })

  it('does nothing when the picker is dismissed', async () => {
    const calls = stubAPI(() => json(draft({ id: 603, revision: 1 }), 201))
    open()
    fireEvent.change(screen.getByLabelText('添加附件'), { target: { files: [] } })
    // No file means no draft either: creating one here would leave an empty draft
    // in the outbox every time the picker is opened and cancelled. The save runs in
    // a microtask, so settle the queue before concluding nothing happened.
    await Promise.resolve()
    await Promise.resolve()
    expect(calls).toHaveLength(0)
    expect(screen.getByText('尚未保存')).toBeInTheDocument()
  })

  it('reports a rejected upload and keeps the window open', async () => {
    stubAPI(call => {
      if (call.url === '/api/v1/drafts' && call.method === 'POST') return json(draft({ id: 602, revision: 1 }), 201)
      return json({ error: { code: 'payload_too_large', message: '附件超过大小限制' } }, 413)
    })
    open()
    pick('big.bin')

    expect(await screen.findByText('附件超过大小限制')).toBeInTheDocument()
    // The typed body survives a rejected attachment.
    expect(screen.getByPlaceholderText('写点什么…')).toBeInTheDocument()
  })

  // 2026-12-01 R13: a send clicked while a file is still uploading waits for it, so
  // the worker cannot claim the draft without the file.
  it('holds the send until a running upload has finished', async () => {
    let release: () => void = () => undefined
    const uploaded = new Promise<void>(resolve => { release = resolve })
    const calls = stubAPI(async call => {
      if (call.method === 'PATCH') return json(draft({ id: 501, revision: 4, to: '["a@example.com"]' }))
      if (call.url === '/api/v1/drafts/501/attachments') { await uploaded; return json({ id: 2 }, 201) }
      if (call.url === '/api/v1/drafts/501/send') return json({ id: 501, status: 'queued' }, 202)
      return json({})
    })
    open({ initialDraft: draft({ to: '["a@example.com"]' }) })
    pick('slow.pdf')
    await waitFor(() => expect(calls.some(call => call.url === '/api/v1/drafts/501/attachments')).toBe(true))
    // The button is closed while the upload runs; a click that raced the render
    // still waits rather than sending.
    expect(sendButton()).toBeDisabled()
    release()
    await screen.findByText('已添加 slow.pdf')
    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url === '/api/v1/drafts/501/send')).toBe(true))
    const order = calls.map(call => call.url)
    expect(order.indexOf('/api/v1/drafts/501/attachments')).toBeLessThan(order.indexOf('/api/v1/drafts/501/send'))
  })

  it('refuses to send while a chosen file failed to upload', async () => {
    const calls = stubAPI(call => {
      if (call.method === 'PATCH') return json(draft({ id: 501, revision: 4, to: '["a@example.com"]' }))
      if (call.url === '/api/v1/drafts/501/attachments') return json({ error: { code: 'internal', message: '上传中断' } }, 500)
      return json({})
    })
    open({ initialDraft: draft({ to: '["a@example.com"]' }) })
    pick('lost.pdf')
    await screen.findByText('上传中断')
    expect(screen.getByText('lost.pdf 没有上传成功')).toBeInTheDocument()
    expect(screen.getByText('先重试或移除lost.pdf')).toBeInTheDocument()
    expect(sendButton()).toBeDisabled()
    fireEvent.click(sendButton())
    expect(calls.some(call => call.url.endsWith('/send'))).toBe(false)
  })

  // 2026-12-18 R06: each file keeps its own result. A later file that uploads does not clear an earlier one that
  // failed, and the send waits until that one is retried or removed.
  it('keeps a failed file failed when another one uploads, until it is retried', async () => {
    let failing = true
    const calls = stubAPI(call => {
      if (call.method === 'PATCH') return json(draft({ id: 501, revision: 4, to: '["a@example.com"]' }))
      if (call.url === '/api/v1/drafts/501/attachments' && call.body === 'form:a.pdf' && failing) return json({ error: { code: 'internal', message: '上传中断' } }, 500)
      if (call.url === '/api/v1/drafts/501/attachments') return json({ id: call.body === 'form:a.pdf' ? 11 : 12, filename: call.body?.slice(5) }, 201)
      if (call.url === '/api/v1/drafts/501/send') return json({ id: 501, status: 'queued' }, 202)
      return json({})
    })
    const { onSent } = open({ initialDraft: draft({ to: '["a@example.com"]' }) })
    pick('a.pdf')
    await screen.findByText('a.pdf 没有上传成功')
    pick('b.pdf')
    await screen.findByText('已添加 b.pdf')
    expect(screen.getByText('a.pdf 没有上传成功')).toBeInTheDocument()
    expect(sendButton()).toBeDisabled()

    failing = false
    fireEvent.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => expect(screen.queryByText('a.pdf 没有上传成功')).toBeNull())
    await waitFor(() => expect(sendButton()).toBeEnabled())
    fireEvent.click(sendButton())
    await waitFor(() => expect(onSent).toHaveBeenCalled())
    expect(calls.filter(call => call.url === '/api/v1/drafts/501/attachments')).toHaveLength(3)
  })

  // 2026-12-18 R05: a draft opened again lists the files stored with it, and one removed here is removed from the
  // draft, so the list is what the mail will carry.
  it('lists the files stored with a reopened draft and removes one from the draft', async () => {
    const calls = stubAPI(call => {
      if (call.method === 'GET' && call.url === '/api/v1/drafts/501') {
        return json({ draft: draft(), attachments: [
          { id: 31, draft_id: 501, filename: '旧报告.pdf', content_type: 'application/pdf', size_bytes: 2048, position: 0, created_at: 0 },
          { id: 32, draft_id: 501, filename: '旧表格.xlsx', content_type: 'application/vnd.ms-excel', size_bytes: 10, position: 1, created_at: 0 },
        ] })
      }
      if (call.method === 'DELETE') return new Response(null, { status: 204 })
      return json({})
    })
    open({ initialDraft: draft() })
    expect(await screen.findByText('旧报告.pdf · 2.0 KB')).toBeInTheDocument()
    expect(screen.getByText('随信附件 2 个')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '移除 旧报告.pdf' }))
    await waitFor(() => expect(screen.queryByText('旧报告.pdf · 2.0 KB')).toBeNull())
    expect(calls.some(call => call.method === 'DELETE' && call.url === '/api/v1/drafts/501/attachments/31')).toBe(true)
    expect(screen.getByText('随信附件 1 个')).toBeInTheDocument()
  })

  it('reports a failure to create the draft the upload needed', async () => {
    stubAPI(() => json({ error: { code: 'internal', message: '保存草稿失败' } }, 500))
    open()
    pick('a.pdf')
    expect(await screen.findByText('保存草稿失败')).toBeInTheDocument()
  })
})

describe('composer send failures', () => {
  afterEach(cleanup)
  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('reports a rejected send and re-enables the button', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/drafts' && call.method === 'POST') return json(draft({ id: 701, revision: 1 }), 201)
      return json({ error: { code: 'unprocessable_entity', message: '收件人地址无效' } }, 422)
    })
    const { onSent } = open()
    fireEvent.change(field('收件人'), { target: { value: 'refused@example.com' } })
    fireEvent.click(sendButton())

    expect(await screen.findByText('收件人地址无效')).toBeInTheDocument()
    expect(onSent).not.toHaveBeenCalled()
    // busy released, so the address can be fixed and sent again.
    await waitFor(() => expect(sendButton()).toBeEnabled())
    expect(calls.map(call => `${call.method} ${call.url}`)).toEqual([
      'POST /api/v1/drafts', 'GET /api/v1/drafts/701', 'POST /api/v1/drafts/701/send',
    ])
  })

  it('reports a failed save without attempting the send', async () => {
    const calls = stubAPI(() => json({ error: { code: 'internal', message: '保存失败' } }, 500))
    const { onSent } = open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(sendButton())

    expect(await screen.findByText('保存失败')).toBeInTheDocument()
    expect(onSent).not.toHaveBeenCalled()
    // Sending a draft that was never stored would send an empty message.
    expect(calls.some(call => call.url.endsWith('/send'))).toBe(false)
  })

  // A 409 is recoverable now: the composer re-reads the draft, adopts the server's
  // revision and retries. Before that, draftRef kept the refused revision forever,
  // so this same If-Match was replayed by every later autosave and by send — one
  // conflict wedged both for the life of the window.
  it('recovers from a conflict by adopting the server revision', async () => {
    let patches = 0
    const calls = stubAPI(call => {
      if (call.method === 'PATCH') {
        patches += 1
        return patches === 1
          ? json({ error: { code: 'conflict', message: '草稿已在别处修改' } }, 409)
          : json(draft({ revision: 9 }))
      }
      if (call.method === 'GET') return json({ draft: draft({ revision: 8 }), attachments: [] })
      return json({ id: 501, status: 'queued' }, 202)
    })
    const { onSent } = open({ initialDraft: draft() })
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(sendButton())

    await waitFor(() => expect(onSent).toHaveBeenCalled())
    // The retry carries the revision the re-read returned, not the refused one.
    const retry = calls.filter(call => call.method === 'PATCH')
    expect(retry).toHaveLength(2)
    expect(calls.some(call => call.method === 'GET' && call.url === '/api/v1/drafts/501')).toBe(true)
    expect(calls.some(call => call.url.endsWith('/send'))).toBe(true)
  })

  // Only when the re-read revision is refused too is the conflict terminal, and then
  // the message has to tell the user how to get their text back rather than repeating
  // the server's wording, which does not say what to do.
  it('reports an actionable conflict when even the fresh revision is refused', async () => {
    stubAPI(call => {
      if (call.method === 'PATCH') return json({ error: { code: 'conflict', message: '草稿已在别处修改' } }, 409)
      if (call.method === 'GET') return json({ draft: draft({ revision: 8 }), attachments: [] })
      return json({})
    })
    const { onSent } = open({ initialDraft: draft() })
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(sendButton())
    expect(await screen.findByText(/草稿与发件箱/)).toBeInTheDocument()
    expect(onSent).not.toHaveBeenCalled()
  })

  it('recovers on a second attempt after one failed save', async () => {
    let attempt = 0
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/drafts' && call.method === 'POST') {
        attempt += 1
        return attempt === 1
          ? json({ error: { code: 'internal', message: '保存失败' } }, 500)
          : json(draft({ id: 702, revision: 1 }), 201)
      }
      return json({ id: 702, status: 'queued' }, 202)
    })
    const { onSent } = open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(sendButton())
    expect(await screen.findByText('保存失败')).toBeInTheDocument()

    // A rejected save must not wedge the chain: the retry creates the draft.
    await waitFor(() => expect(sendButton()).toBeEnabled())
    fireEvent.click(sendButton())
    await waitFor(() => expect(onSent).toHaveBeenCalledTimes(1))
    expect(calls.filter(call => call.url === '/api/v1/drafts' && call.method === 'POST')).toHaveLength(2)
  })

  it('reports a transport failure rather than hanging on the spinner', async () => {
    stubAPI(() => { throw new TypeError('Failed to fetch') })
    open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    fireEvent.click(sendButton())
    expect(await screen.findByText(/Failed to fetch/)).toBeInTheDocument()
    await waitFor(() => expect(sendButton()).toBeEnabled())
  })
})

describe('composer autosave feedback', () => {
  afterEach(() => { cleanup(); vi.useRealTimers() })
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('distinguishes a local save from one the provider has taken', async () => {
    stubAPI(() => json(draft({ id: 801, revision: 1, remote_sync_state: 'dirty' }), 201))
    open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    expect(await screen.findByText('已保存，等待远端同步')).toBeInTheDocument()
  })

  it('reports the remote copy once the provider has it', async () => {
    stubAPI(() => json(draft({ id: 802, revision: 1, remote_sync_state: 'synced' }), 201))
    open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    expect(await screen.findByText('已同步到远端')).toBeInTheDocument()
  })

  it('surfaces a failed autosave in place of the saved state', async () => {
    stubAPI(() => json({ error: { code: 'internal', message: '自动保存失败' } }, 500))
    open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(2100)
    expect(await screen.findByText('没有保存：自动保存失败')).toBeInTheDocument()
  })

  // 2026-12-01 R02: opening a draft is not an edit. Saving it two seconds later
  // replaced the provider's copy (with its attachments) by the text held here.
  it('does not save a reopened draft that was not edited', async () => {
    const calls = stubAPI(() => json(draft({ revision: 4 })))
    open({ initialDraft: draft({ to: '["a@example.com"]', subject: '周报', body_text: '正文' }) })
    await vi.advanceTimersByTimeAsync(3000)
    // Only the read of its stored files (2026-12-18 R05): nothing is written.
    const writes = () => calls.filter(call => call.method !== 'GET').map(call => call.method)
    expect(writes()).toEqual([])
    fireEvent.change(field('主题'), { target: { value: '周报（改）' } })
    await vi.advanceTimersByTimeAsync(2100)
    expect(writes()).toEqual(['PATCH'])
  })

  it('shows a draft imported without its attachments read-only', async () => {
    const calls = stubAPI(() => json({}))
    open({ initialDraft: draft({ to: '["a@example.com"]', subject: '带附件', remote_incomplete: true }) })
    expect(screen.getByRole('note')).toHaveTextContent('网页版无法完整保存')
    expect(field('主题').readOnly).toBe(true)
    expect(screen.getByPlaceholderText('写点什么…')).toHaveAttribute('readonly')
    expect(sendButton()).toBeDisabled()
    expect(screen.getByLabelText('添加附件')).toBeDisabled()
    await vi.advanceTimersByTimeAsync(3000)
    expect(calls.filter(call => call.method !== 'GET')).toHaveLength(0)
  })

  it('does not autosave when no account can own the draft', async () => {
    const calls = stubAPI(() => json({}))
    render(<Composer accounts={[]} replyTo={null} initialDraft={null} onClose={() => undefined} onSent={() => undefined} />)
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    await vi.advanceTimersByTimeAsync(3000)
    expect(calls).toHaveLength(0)
    expect(screen.getByText('尚未保存')).toBeInTheDocument()
  })

  it('takes the account that arrives after the window was opened', async () => {
    const calls = stubAPI(() => json(draft(), 201))
    const props = { replyTo: null, initialDraft: null, onClose: () => undefined, onSent: () => undefined }
    const view = render(<Composer accounts={[]} {...props} />)
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    view.rerender(<Composer accounts={accounts} {...props} />)
    await vi.advanceTimersByTimeAsync(3000)
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(JSON.parse(calls[0].body!)).toMatchObject({ account_id: accounts[0].id, to: ['a@example.com'] })
  })

  // Closing parks the draft rather than discarding it: the edit still waiting on the
  // timer is saved at once, and the timer itself is disarmed so no second save lands
  // after the composer is gone.
  it('saves the pending edit once when the window closes, instead of discarding it', async () => {
    const calls = stubAPI(() => json(draft(), 201))
    const view = render(<Composer accounts={accounts} replyTo={null} initialDraft={null} onClose={() => undefined} onSent={() => undefined} />)
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    view.unmount()
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({ url: '/api/v1/drafts', method: 'POST' })
    await vi.advanceTimersByTimeAsync(3000)
    expect(calls).toHaveLength(1)
  })

  it('does not save a prefilled reply that was closed untouched', async () => {
    const calls = stubAPI(() => json(draft(), 201))
    const replyTo = {
      id: 9, account_id: 1, direction: 'incoming' as const, subject: 'Hello', sender: 'Sender <s@example.com>',
      recipients: 'me@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: 'quoted',
      body_state: 'ready', received_at: 0, is_read: true, is_starred: false, has_attachments: false,
    }
    const view = render(<Composer accounts={accounts} replyTo={replyTo} initialDraft={null} onClose={() => undefined} onSent={() => undefined} />)
    view.unmount()
    await vi.advanceTimersByTimeAsync(3000)
    expect(calls).toHaveLength(0)
  })

  it('does not revive the draft with an autosave queued before the send', async () => {
    const calls = stubAPI(call => {
      if (call.url === '/api/v1/drafts' && call.method === 'POST') return json(draft({ id: 803, revision: 1 }), 201)
      return json({ id: 803, status: 'queued' }, 202)
    })
    const { onSent } = open()
    fireEvent.change(field('收件人'), { target: { value: 'a@example.com' } })
    // Typing arms the 2s timer; sending inside that window must disarm it.
    await vi.advanceTimersByTimeAsync(500)
    fireEvent.click(sendButton())
    await waitFor(() => expect(onSent).toHaveBeenCalled())
    await vi.advanceTimersByTimeAsync(3000)

    expect(calls.filter(call => call.url === '/api/v1/drafts' && call.method === 'POST')).toHaveLength(1)
    expect(calls.filter(call => call.method === 'PATCH')).toHaveLength(0)
  })

  it('quotes the loaded body and threads the reply through source_message_id', async () => {
    const calls = stubAPI(call => call.method === 'POST' && call.url === '/api/v1/drafts'
      ? json(draft({ id: 903, revision: 1 }), 201)
      : json({ id: 903, status: 'queued' }, 202))
    open({ replyTo: message({ body_text: '第一行\n第二行' }) })
    expect((screen.getByPlaceholderText('写点什么…') as HTMLTextAreaElement).value).toContain('> 第一行\n> 第二行')
    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url.endsWith('/send'))).toBe(true))
    const created = calls.find(call => call.method === 'POST' && call.url === '/api/v1/drafts')
    expect(JSON.parse(created!.body!).source_message_id).toBe(9)
  })

  it('replies to all recipients except the user, without duplicates', () => {
    open({
      mode: 'replyAll',
      replyTo: message({ from: '["Ada <ada@example.com>"]', to: '["me@qq.com","bob@example.com","ADA@example.com"]', cc: '["carol@example.com","bob@example.com"]' }),
    })
    expect(field('收件人').value).toBe('ada@example.com, bob@example.com')
    expect(field('抄送').value).toBe('carol@example.com')
  })

  it('prefers Reply-To over From for the reply address', () => {
    open({ replyTo: message({ from: '["ada@example.com"]', reply_to: '["list@example.com"]' }) })
    expect(field('收件人').value).toBe('list@example.com')
  })

  it('forwards with an empty recipient, a Fwd: subject and no thread', async () => {
    const calls = stubAPI(call => call.method === 'POST' && call.url === '/api/v1/drafts'
      ? json(draft({ id: 904, revision: 1 }), 201)
      : json({}, 200))
    open({ mode: 'forward', replyTo: message({ subject: 'Fw: 发布计划', body_text: '原文' }) })
    expect(field('收件人').value).toBe('')
    expect(field('主题').value).toBe('Fwd: 发布计划')
    const body = (screen.getByPlaceholderText('写点什么…') as HTMLTextAreaElement).value
    expect(body).toContain('---------- 转发的邮件 ----------')
    expect(body).toContain('原文')
    fireEvent.change(field('收件人'), { target: { value: 'bob@example.com' } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url.endsWith('/send'))).toBe(true))
    const created = calls.find(call => call.method === 'POST' && call.url === '/api/v1/drafts')
    expect(JSON.parse(created!.body!)).not.toHaveProperty('source_message_id')
  })

  it('copies the original attachments into the forward before it is sent', async () => {
    const calls = stubAPI(call => {
      if (call.method === 'POST' && call.url === '/api/v1/drafts') return json(draft({ id: 905, revision: 1 }), 201)
      if (call.url === '/api/v1/messages/9/attachments/71') return new Response('pdf-bytes', { status: 200, headers: { 'content-type': 'application/pdf' } })
      if (call.url === '/api/v1/drafts/905/attachments') return json({ id: 81, draft_id: 905, filename: '报价.pdf', size_bytes: 9 }, 201)
      return json({}, 200)
    })
    open({
      mode: 'forward', replyTo: message(),
      sourceAttachments: [
        { id: 71, message_id: 9, filename: '报价.pdf', content_type: 'application/pdf', size_bytes: 9, fetch_state: 'ready' },
      ],
    })
    expect(screen.getByText('报价.pdf · 9 B')).toBeInTheDocument()
    expect(screen.getByText('待附上')).toBeInTheDocument()
    fireEvent.change(field('收件人'), { target: { value: 'bob@example.com' } })
    fireEvent.click(sendButton())
    await waitFor(() => expect(calls.some(call => call.url.endsWith('/send'))).toBe(true))
    const order = calls.map(call => `${call.method} ${call.url}${call.body?.startsWith('form:') ? ` ${call.body}` : ''}`)
    const upload = order.indexOf('POST /api/v1/drafts/905/attachments form:报价.pdf')
    expect(upload).toBeGreaterThan(-1)
    expect(upload).toBeLessThan(order.indexOf('POST /api/v1/drafts/905/send'))
  })

  // 2026-12-18 R06: a forward sent before its first save copies its files then; one that could not be copied is
  // not left out unless the person says so.
  it('asks before a forward goes without a file it could not copy', async () => {
    const calls = stubAPI(call => {
      if (call.method === 'POST' && call.url === '/api/v1/drafts') return json(draft({ id: 906, revision: 1 }), 201)
      if (call.method === 'PATCH') return json(draft({ id: 906, revision: 2 }))
      if (call.url === '/api/v1/messages/9/attachments/71') return new Response('gone', { status: 404 })
      return json({}, 200)
    })
    const { onSent } = open({
      mode: 'forward', replyTo: message(),
      sourceAttachments: [{ id: 71, message_id: 9, filename: '照片.heic', content_type: 'image/heic', size_bytes: 9, fetch_state: 'ready' }],
    })
    fireEvent.change(field('收件人'), { target: { value: 'bob@example.com' } })
    fireEvent.click(sendButton())
    const ask = await screen.findByRole('alertdialog', { name: '附件没能带上' })
    expect(within(ask).getByText(/有 1 个附件没能带上：照片\.heic/)).toBeInTheDocument()
    expect(screen.getByText('照片.heic 没能从原邮件复制')).toBeInTheDocument()
    expect(calls.some(call => call.url.endsWith('/send'))).toBe(false)

    fireEvent.click(within(ask).getByRole('button', { name: '返回' }))
    expect(screen.queryByRole('alertdialog')).toBeNull()
    expect(onSent).not.toHaveBeenCalled()

    fireEvent.click(sendButton())
    fireEvent.click(within(await screen.findByRole('alertdialog')).getByRole('button', { name: '仍然发送' }))
    await waitFor(() => expect(calls.some(call => call.url === '/api/v1/drafts/906/send')).toBe(true))
    expect(onSent).toHaveBeenCalled()
  })

  it('opens a fresh compose with the account signature and does not save it untouched', async () => {
    vi.useFakeTimers()
    try {
      const calls = stubAPI(() => json(draft(), 201))
      open({ signatures: { '1': 'Ada\n工程部' } })
      expect(screen.getByPlaceholderText('写点什么…')).toHaveValue('\n\n-- \nAda\n工程部')
      await vi.advanceTimersByTimeAsync(3000)
      expect(calls).toHaveLength(0)
    } finally { vi.useRealTimers() }
  })

  it('puts the signature between the cursor and the quoted original', () => {
    open({ replyTo: message(), signatures: { '1': 'Ada' } })
    const body = (screen.getByPlaceholderText('写点什么…') as HTMLTextAreaElement).value
    expect(body.startsWith('\n\n-- \nAda\n\n> 在 ')).toBe(true)
  })
})
