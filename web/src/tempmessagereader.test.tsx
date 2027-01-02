import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TempMessageReader } from './components/gateway/TempMessageReader'
import type { TempAttachment, TempMessage } from './types'

afterEach(cleanup)

function message(overrides: Partial<TempMessage> = {}): TempMessage {
  return {
    id: 11, mailbox_id: 1, envelope_from: 'sender@example.test', sender: 'Test sender',
    from: '[]', recipients: 'inbox@example.test', subject: 'Test message', snippet: 'Preview',
    body_text: 'The complete message body.', body_html: '', attachments_json: '[]',
    has_attachments: false, size_bytes: 100, ingress: 'webhook', is_read: false,
    loop_detected: false, received_at: 1700000000000, created_at: 1700000000000,
    ...overrides,
  }
}

const attachment: TempAttachment = {
  index: 2, filename: 'note.txt', content_type: 'text/plain', size_bytes: 5,
}

function reader(mail: TempMessage | null, onBack = vi.fn()) {
  return <TempMessageReader
    message={mail}
    onDelete={vi.fn()}
    onShare={vi.fn()}
    onNotice={vi.fn()}
    onBack={onBack}
  />
}

function frameDocument() {
  const frame = screen.getByTitle('邮件正文预览') as HTMLIFrameElement
  return new DOMParser().parseFromString(frame.srcdoc, 'text/html')
}

describe('TempMessageReader', () => {
  it.each(['null', '[]', '', '{broken', '{}', 'false', '"not an array"', '[null, {}]'])(
    'renders the body safely with attachment metadata %s',
    attachments_json => {
      render(reader(message({ attachments_json })))
      expect(screen.getByRole('heading', { name: 'Test message' })).toBeInTheDocument()
      expect(frameDocument().body.textContent).toBe('The complete message body.')
      expect(screen.queryByText(/附件 \(/)).not.toBeInTheDocument()
    },
  )

  it('shows the text when the HTML holds nothing but a tracker', () => {
    render(reader(message({ body_html: '<div><img data-nexusmail-tracker=""></div>' })))
    expect(frameDocument().body.textContent).toBe('The complete message body.')
  })

  it('names the link that finishes signing up and the site it goes to', () => {
    const view = render(reader(message({ sign_in_link: 'https://www.luobi.example/confirm?t=8f21' })))
    const bar = screen.getByRole('group', { name: '登录或验证链接' })
    expect(bar).toHaveTextContent('luobi.example')
    expect(screen.getByRole('link', { name: '打开 luobi.example' })).toHaveAttribute('href', 'https://www.luobi.example/confirm?t=8f21')
    view.rerender(reader(message({ sign_in_link: 'https://a.example/1', password_link: 'https://a.example/reset' })))
    expect(screen.getByRole('group', { name: '重置密码链接' })).toBeInTheDocument()
    view.rerender(reader(message({ sign_in_link: 'javascript:alert(1)' })))
    expect(screen.queryByRole('link')).not.toBeInTheDocument()
  })

  it('keeps valid attachments and ignores malformed entries', () => {
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    render(reader(message({
      has_attachments: true,
      attachments_json: JSON.stringify([
        null, {}, { ...attachment, index: -1 }, { ...attachment, index: '2' },
        { ...attachment, filename: {} }, { ...attachment, size_bytes: -1 }, attachment,
      ]),
    })))

    expect(screen.getByText('附件 (1):')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /note\.txt/ }))
    expect(open).toHaveBeenCalledWith('/api/v1/gateway/messages/11/attachments/2', '_blank')
  })

  it('does not retain attachments from the previously selected message', () => {
    const { rerender } = render(reader(message({
      has_attachments: true, attachments_json: JSON.stringify([attachment]),
    })))
    expect(screen.getByRole('button', { name: /note\.txt/ })).toBeInTheDocument()

    rerender(reader(message({ id: 12, attachments_json: 'null', body_text: 'Second message.' })))
    expect(screen.queryByRole('button', { name: /note\.txt/ })).not.toBeInTheDocument()
    expect(frameDocument().body.textContent).toBe('Second message.')
  })

  it('escapes plain text and preserves the sandbox isolation', () => {
    const text = '<script>alert("unsafe")</script>\nA & B'
    render(reader(message({ body_text: text })))
    const frame = screen.getByTitle('邮件正文预览')
    expect(frame).toHaveAttribute('sandbox', 'allow-popups allow-popups-to-escape-sandbox')
    expect(frame).toHaveAttribute('credentialless')
    expect(frame).toHaveAttribute('referrerpolicy', 'no-referrer')
    expect(frameDocument().body.textContent).toBe(text)
    expect(frameDocument().querySelector('script')).toBeNull()
  })

  it('prefers the sanitized HTML body over the text alternative', () => {
    render(reader(message({ body_html: '<p>HTML <strong>message</strong></p>' })))
    expect(frameDocument().querySelector('strong')?.textContent).toBe('message')
    expect(frameDocument().body.textContent).toBe('HTML message')
  })

  it.each([' \n\t ', '<p><br></p>', '<div>&nbsp;&#8203;</div>', '<!-- no body -->'])(
    'falls back to text when the HTML body has no content: %s',
    body_html => {
      render(reader(message({ body_html })))
      expect(frameDocument().body.textContent).toBe('The complete message body.')
    },
  )

  it.each([
    '<img src="cid:logo" alt="Logo">',
    '<img data-nexusmail-remote-src="https://example.test/image.png">',
    '<div data-nexusmail-remote-style-bg="https://example.test/image.png">&nbsp;</div>',
    '<div style="background-image:url(cid:logo)">&nbsp;</div>',
  ])('preserves non-text image content: %s', body_html => {
    render(reader(message({ body_html, body_text: '' })))
    expect(screen.getByTitle('邮件正文预览')).toBeInTheDocument()
    expect(screen.queryByText(/这封邮件没有正文/)).not.toBeInTheDocument()
  })

  it('loads remote images for the open message only when asked', () => {
    const body_html = '<img data-nexusmail-remote-src="https://example.test/image.png">'
    const { rerender } = render(reader(message({ body_html })))
    expect(frameDocument().querySelector('img')?.hasAttribute('src')).toBe(false)

    fireEvent.click(screen.getByRole('button', { name: '加载本封图片' }))
    expect(frameDocument().querySelector('img')?.getAttribute('src')).toBe('https://example.test/image.png')
    expect(screen.queryByRole('button', { name: '加载本封图片' })).not.toBeInTheDocument()

    rerender(reader(message({ id: 12, body_html })))
    expect(frameDocument().querySelector('img')?.hasAttribute('src')).toBe(false)
    expect(screen.getByRole('button', { name: '加载本封图片' })).toBeInTheDocument()
  })

  it('keeps the frame across metadata updates but replaces it when changing messages', () => {
    const { rerender } = render(reader(message()))
    const firstFrame = screen.getByTitle('邮件正文预览')
    rerender(reader(message({ is_read: true })))
    expect(screen.getByTitle('邮件正文预览')).toBe(firstFrame)
    rerender(reader(message({ id: 12 })))
    expect(screen.getByTitle('邮件正文预览')).not.toBe(firstFrame)
  })

  it.each([
    { body_html: '', body_text: '' },
    { body_html: ' \n ', body_text: '\n\t ' },
    { body_html: '<p><br></p>', body_text: '' },
    { body_html: '<div>&nbsp;&#8203;</div>', body_text: '' },
    { body_html: '<p>&#8203;</p>', body_text: '\u200b' },
    { body_html: '', body_text: '\u200b\u200c\u200d\u2060\ufeff' },
    { body_html: undefined, body_text: undefined },
  ])('shows an explicit empty-body state for %j', body => {
    render(reader(message({ ...body, has_attachments: true, attachments_json: JSON.stringify([attachment]) })))
    expect(screen.getByRole('status')).toHaveTextContent('这封邮件没有正文')
    expect(screen.queryByTitle('邮件正文预览')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /note\.txt/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '下载原始 .eml 文件' })).toBeInTheDocument()
  })

  it('returns to the list through the narrow-screen back button', () => {
    const onBack = vi.fn()
    render(reader(message(), onBack))
    fireEvent.click(screen.getByRole('button', { name: '返回邮件列表' }))
    expect(onBack).toHaveBeenCalledOnce()
  })

  it('shows the selection prompt before opening a message', () => {
    render(reader(null))
    expect(screen.getByText('选择左侧邮件以查看详情')).toBeInTheDocument()
    expect(screen.queryByTitle('邮件正文预览')).not.toBeInTheDocument()
  })
})
