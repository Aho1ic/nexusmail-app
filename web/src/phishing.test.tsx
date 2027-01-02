import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it } from 'vitest'
import { PhishingWarning } from './components/PhishingWarning'
import { MessageDetail } from './components/MessageDetail'
import type { Message, PhishingSignal } from './types'

const forgedLink: PhishingSignal = {
  kind: 'link-text-mismatch', level: 'danger', brand: '工商银行', shown: 'https://www.icbc.com.cn/verify', actual: 'icbc-verify.top',
  href: 'https://icbc-verify.top/login',
}

describe('phishing warning', () => {
  afterEach(cleanup)

  it('names both addresses of a forged link, in red', () => {
    render(<PhishingWarning signals={[forgedLink]} />)
    const bar = screen.getByRole('alert')
    expect(bar.textContent).toBe('链接写着 icbc.com.cn，其实去 icbc-verify.top')
    expect(bar.className).toContain('text-red-700')
    // The address is there to be read, never to be followed from here.
    expect(bar.querySelector('a')).toBeNull()
  })

  it('says who a sender poses as', () => {
    render(<PhishingWarning signals={[{ kind: 'brand-display-name', level: 'danger', brand: 'PayPal', shown: 'PayPal Support', actual: 'mail.example.com' }]} />)
    expect(screen.getByRole('alert').textContent).toBe('自称 PayPal，其实是 mail.example.com 发来的')
  })

  it('is amber when only a link needs a look, and lists three reasons at most', () => {
    const links = [1, 2, 3, 4].map(n => ({ kind: 'ip-link', level: 'caution', actual: `203.0.113.${n}` }))
    render(<PhishingWarning signals={links} />)
    const bar = screen.getByRole('alert')
    expect(bar.className).toContain('text-amber-900')
    expect(bar.querySelectorAll('p')).toHaveLength(3)
  })

  it('says nothing without a sign, or with one it does not know', () => {
    const { container, rerender } = render(<PhishingWarning />)
    expect(container.innerHTML).toBe('')
    rerender(<PhishingWarning signals={[{ kind: 'from-a-newer-server', level: 'danger' }]} />)
    expect(container.innerHTML).toBe('')
  })

  it('stands in the reader above the body', () => {
    const message = {
      id: 7, account_id: 1, direction: 'incoming', subject: '您的账户需要重新验证', sender: '工商服务 <notice@service-mail.example>',
      recipients: 'me@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: '', body_state: 'ready', body_html: '<p>请尽快登录</p>',
      received_at: 0, is_read: true, is_starred: false, has_attachments: false,
    } satisfies Message
    const nothing = () => undefined
    render(<MessageDetail selected={message} details={{ message, attachments: [], phishing: [forgedLink] }} autoLoadRemoteImages={false}
      onBack={nothing} onStar={nothing} onArchive={nothing} onReply={nothing} onNotice={nothing} />)
    const bar = screen.getByRole('alert')
    expect(bar.compareDocumentPosition(screen.getByTitle('邮件正文')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })
})
