import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useState } from 'react'
import { MessageDetail } from './components/MessageDetail'
import { addressIn, LeavePage, siteOf } from './LeavePage'
import { cautionOf, disguiseOf } from './lib/attachmentKinds'
import { countTrackers, messageDocument, prepareMessageHTML } from './lib/messagehtml'
import { rememberPictures } from './lib/preferences'
import { firstOf, recipientsOf } from './lib/recipients'
import type { Attachment, Message, MessageDetails } from './types'

const message = (extra: Partial<Message> = {}): Message => ({
  id: 7, account_id: 1, direction: 'incoming', subject: '合同', sender: '周敏 <zhou@example.com>', recipients: 'me@qq.com', from: '["周敏 <zhou@example.com>"]',
  to: '["me@qq.com","王倩 <wang@example.com>"]', cc: '["行政 <hr@example.com>"]', bcc: '[]', snippet: 'hi', body_state: 'ready', body_text: 'hello', received_at: 1767000000000,
  is_read: true, is_starred: false, has_attachments: false, ...extra,
})
const own = ['me@qq.com']
let notices: string[]
let senders: string[]

beforeEach(() => { notices = []; senders = [] })
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

function Reader({ mail, details = {}, ask = false }: { mail: Message; details?: Partial<MessageDetails>; ask?: boolean }) {
  const [remembered, setRemembered] = useState(senders)
  return <MessageDetail selected={mail} details={{ message: mail, attachments: [], ...details }} autoLoadRemoteImages={false} own={own} mailbox="me@qq.com" askBeforeLinks={ask}
    pictureSenders={remembered} onRememberPictures={(address, yes) => setRemembered(list => { senders = rememberPictures(list, address, yes); return senders })}
    onBack={() => {}} onStar={() => {}} onArchive={() => {}} onReply={() => {}} onNotice={text => notices.push(text)} />
}

describe('whom it went to', () => {
  it('says it in a line and opens everyone', () => {
    const view = render(<Reader mail={message()} />)
    const line = screen.getByRole('button', { name: '发给 你和另外 2 人' })
    expect(screen.queryByRole('list', { name: '收件人' })).not.toBeInTheDocument()
    fireEvent.click(line)
    expect(within(screen.getByRole('list', { name: '收件人' })).getAllByRole('listitem').map(item => item.textContent)).toEqual(['你 · me@qq.com', '王倩', '抄送行政'])
    // The next message starts closed.
    view.rerender(<Reader mail={message({ id: 8 })} />)
    expect(screen.queryByRole('list', { name: '收件人' })).not.toBeInTheDocument()
  })

  it('names the mailbox when the header does not have it, and who was written to in sent mail', () => {
    expect(recipientsOf(message({ to: '["list@example.com"]', cc: '[]' }), own, 'me@qq.com')).toMatchObject({ first: 'list@example.com', others: 0, deliveredTo: 'me@qq.com' })
    const sent = recipientsOf(message({ direction: 'outgoing', to: '["me@qq.com","王倩 <wang@example.com>"]', cc: '[]', bcc: '["x@example.com"]' }), own, 'me@qq.com')
    expect(sent).toMatchObject({ first: '王倩', others: 2 })
    expect(sent!.deliveredTo).toBeUndefined()
    expect(recipientsOf(message({ to: '[]', cc: '[]' }), own)).toBeNull()
  })

  it('does not believe a name that is an address, nor characters nobody sees', () => {
    const people = recipientsOf(message({ to: JSON.stringify(['"boss@bank.example" <a@evil.example>', '"王\u202e倩" <wang@example.com>', 'WANG@example.com']), cc: '[]' }), own)!.people
    expect(people.map(person => [person.name, person.address])).toEqual([['', 'a@evil.example'], ['王倩', 'wang@example.com']])
  })

  it('keeps the reader among the first', () => {
    const people = recipientsOf(message({ to: JSON.stringify(Array.from({ length: 20 }, (_, index) => `p${index}@example.com`)), cc: '["me@qq.com"]' }), own)!.people
    expect(firstOf(people, 5).map(person => person.address)).toEqual(['p0@example.com', 'p1@example.com', 'p2@example.com', 'p3@example.com', 'me@qq.com'])
  })
})

describe('pictures', () => {
  const pictures = '<p>正文</p><img data-nexusmail-remote-src="https://cdn.example.com/a.png"><img data-nexusmail-tracker=""><img data-nexusmail-tracker="">'
  const loads = () => screen.getByTitle<HTMLIFrameElement>('邮件正文').srcdoc.includes(' src="https://cdn.example.com/a.png"')

  it('remembers a sender the provider vouches for, and forgets them again', () => {
    const mail = message({ body_html: pictures })
    const view = render(<Reader mail={mail} details={{ sender_verified: true }} />)
    expect(screen.getByText('拦下 2 个追踪像素')).toBeInTheDocument()
    expect(loads()).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: '显示图片' }))
    expect(loads()).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: '以后都显示' }))
    expect(senders).toEqual(['zhou@example.com'])
    // The next one of theirs shows them at once, as long as it is vouched for too.
    view.rerender(<Reader mail={{ ...mail, id: 8 }} details={{ sender_verified: true }} />)
    expect(loads()).toBe(true)
    view.rerender(<Reader mail={{ ...mail, id: 9 }} />)
    expect(loads()).toBe(false)
    view.rerender(<Reader mail={{ ...mail, id: 8 }} details={{ sender_verified: true }} />)
    fireEvent.click(screen.getByRole('button', { name: '不再自动显示' }))
    expect(senders).toEqual([])
    expect(loads()).toBe(false)
  })

  it('says why an unproven sender cannot be remembered', () => {
    render(<Reader mail={message({ body_html: pictures })} />)
    fireEvent.click(screen.getByRole('button', { name: '显示图片' }))
    expect(screen.queryByRole('button', { name: '以后都显示' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '为什么不能记住这个发件人' }))
    expect(screen.getByRole('note')).toHaveTextContent('收信的服务商没有说明这封信真是对方发的')
  })

  it('asks anew for the next message, and says nothing where there is nothing', () => {
    const mail = message({ body_html: pictures })
    const view = render(<Reader mail={mail} />)
    fireEvent.click(screen.getByRole('button', { name: '显示图片' }))
    view.rerender(<Reader mail={{ ...mail, id: 8 }} />)
    expect(loads()).toBe(false)
    view.rerender(<Reader mail={message({ id: 9, body_html: '<p>正文</p>' })} />)
    expect(screen.queryByRole('group', { name: '图片' })).not.toBeInTheDocument()
  })

  it('counts the marks of the server alone', () => {
    expect(countTrackers('<img data-nexusmail-tracker=""><p>&lt;img data-nexusmail-tracker=</p><img data-nexusmail-remote-src="x">')).toBe(1)
  })
})

describe('the letters a reply quotes', () => {
  it('are named in the style and not in the mail', () => {
    const page = (count: string) => messageDocument(prepareMessageHTML(`<p>好</p><details data-nexusmail-earlier="${count}"><summary></summary><blockquote>旧</blockquote></details>`, new Map(), false))
    expect(page('3')).toContain('content:"⋯  前面还有 3 封往来"')
    expect(page('')).toContain('content:"⋯  前面的往来"')
    expect(new DOMParser().parseFromString(page('3'), 'text/html').body.textContent).toBe('好旧')
    expect(messageDocument('<p>好</p>')).not.toContain('往来"')
  })
})

describe('links', () => {
  const links = (html: string, ask: boolean) => Array.from(new DOMParser().parseFromString(prepareMessageHTML(html, new Map(), false, ask), 'text/html').querySelectorAll('a'), link => link.getAttribute('href'))

  it('stop at the page that shows their address', () => {
    const html = '<a href="https://files.example.cn/a?b=1&amp;c=2#d">a</a><a href="mailto:a@example.com">b</a><a href="//example.com/x">c</a><a href="#top">d</a><a href="/unsubscribe">e</a>'
    expect(links(html, true)).toEqual(['http://localhost:3000/leave#https://files.example.cn/a?b=1&c=2#d', 'mailto:a@example.com', 'http://localhost:3000/leave#https://example.com/x', '#top', null])
    expect(links(html, false)[0]).toBe('https://files.example.cn/a?b=1&c=2#d')
  })

  it('show whose site it is, whatever stands before it', () => {
    expect(siteOf('files.beiyuan-design.cn')).toBe('beiyuan-design.cn')
    expect(siteOf('www.icbc.com.cn')).toBe('icbc.com.cn')
    expect(siteOf('paypal.com.evil.net')).toBe('evil.net')
    expect(siteOf('localhost')).toBe('localhost')
    expect(siteOf('192.168.1.10')).toBe('192.168.1.10')
    render(<LeavePage hash="#https://paypal.com@login.evil.example/evil.example?to=paypal.com" />)
    expect(screen.getByTestId('address')).toHaveTextContent('https://paypal.com@login.evil.example/evil.example?to=paypal.com')
    expect(screen.getByTestId('address').querySelector('b')).toHaveTextContent('evil.example')
    const open = screen.getByRole('link', { name: '打开 evil.example' })
    expect(open).toHaveAttribute('href', 'https://paypal.com@login.evil.example/evil.example?to=paypal.com')
    expect(open).toHaveAttribute('rel', 'noopener noreferrer')
  })

  it('go nowhere but to the web', () => {
    for (const hash of ['', '#', '#javascript:alert(1)', '#data:text/html,x', '#/inbox', '#not an address']) expect(addressIn(hash)).toBeNull()
    render(<LeavePage hash="#javascript:alert(1)" />)
    expect(screen.queryByRole('link')).not.toBeInTheDocument()
    expect(screen.getByText('这个链接打不开')).toBeInTheDocument()
  })

  it('reach the message only when the setting is on', () => {
    const mail = message({ body_html: '<a href="https://example.com/">a</a>' })
    const view = render(<Reader mail={mail} ask />)
    expect(screen.getByTitle<HTMLIFrameElement>('邮件正文').srcdoc).toContain('/leave#https://example.com/')
    view.rerender(<Reader mail={mail} />)
    expect(screen.getByTitle<HTMLIFrameElement>('邮件正文').srcdoc).not.toContain('/leave#')
  })
})

describe('files that are not what they are called', () => {
  it('are known by their name, as in the apps', () => {
    expect(disguiseOf('报价单.pdf.exe')).toEqual({ ending: '.exe', claims: 'PDF' })
    expect(disguiseOf('合同.docx      .scr')).toEqual({ ending: '.scr', claims: 'DOCX' })
    expect(disguiseOf('invoice.vbs')).toEqual({ ending: '.vbs' })
    // A character nobody sees turned this into "报价exe.pdf". It is taken out, so the name shows its real ending.
    expect(disguiseOf('报价\u202efdp.exe')).toBeNull()
    expect(disguiseOf('a.pdf\u202e.exe')).toEqual({ ending: '.exe', claims: 'PDF' })
    for (const name of ['setup.exe', 'main.js', 'photos.zip', '合同.pdf', 'v1.2.exe', 'README', '.exe']) expect(disguiseOf(name), name).toBeNull()
    expect([cautionOf('发票.html'), cautionOf('预算.xlsm'), cautionOf('预算.xlsx')]).toEqual(['网页文件', '带宏', null])
  })

  const file = (id: number, filename: string): Attachment => ({ id, message_id: 7, filename, content_type: 'application/octet-stream', size_bytes: 9, fetch_state: 'ready' })
  let saved: string[]
  let fails: number[]
  beforeEach(() => {
    saved = []; fails = []
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => fails.includes(Number(String(input).split('/').at(-1))) ? new Response('{}', { status: 503 }) : new Response('bytes')))
    URL.createObjectURL = vi.fn(() => 'blob:saved')
    URL.revokeObjectURL = vi.fn()
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download) })
  })

  it('are left out when all are saved, and the rest says what came of it', async () => {
    fails = [3]
    render(<Reader mail={message()} details={{ attachments: [file(1, 'a.pdf'), file(2, 'b.pdf.exe'), file(3, 'c.pdf'), file(4, 'd.pdf')] }} />)
    fireEvent.click(screen.getByRole('button', { name: '全部存储' }))
    expect(await screen.findByText('存好 2 个，1 个没存成，跳过 1 个程序')).toBeInTheDocument()
    expect(saved).toEqual(['a.pdf', 'd.pdf'])
    expect(screen.getByRole('alert')).toHaveTextContent('没有保存')
    fails = []
    fireEvent.click(screen.getByRole('link', { name: /c\.pdf/ }))
    await waitFor(() => expect(saved).toHaveLength(3))
  })

  it('are saved alone only after a word', async () => {
    render(<Reader mail={message()} details={{ attachments: [file(2, 'b.pdf.exe')] }} />)
    expect(screen.getByText('其实是程序')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('link', { name: /b\.pdf\.exe/ }), { metaKey: true })
    const dialog = screen.getByRole('dialog', { name: '这是程序，不是 PDF' })
    fireEvent.click(within(dialog).getByRole('button', { name: '不存' }))
    expect(fetch).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('link', { name: /b\.pdf\.exe/ }))
    fireEvent.click(screen.getByRole('button', { name: '仍然存储' }))
    await waitFor(() => expect(saved).toEqual(['b.pdf.exe']))
  })
})

describe('the original mail', () => {
  const source = 'Subject: =?utf-8?B?5ZCI5ZCM?=\r\nFrom: a@example.com\r\n\r\n<script>alert(1)</script>'
  function openSource() {
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    fireEvent.click(screen.getByRole('menuitem', { name: '查看原始邮件' }))
    return screen.getByRole('dialog', { name: '原始邮件' })
  }

  it('shows the header first, then all of it, as text, and saves the whole file', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(source)))
    let file: Blob | undefined
    URL.createObjectURL = vi.fn(blob => { file = blob as Blob; return 'blob:x' })
    const names: string[] = []
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { names.push(this.download) })
    render(<Reader mail={message({ subject: 'a/b: 合同' })} />)
    const dialog = openSource()
    expect(await within(dialog).findByTestId('source')).toHaveTextContent('Subject: =?utf-8?B?5ZCI5ZCM?= From: a@example.com')
    expect(within(dialog).getByTestId('source')).not.toHaveTextContent('script')
    fireEvent.click(within(dialog).getByRole('radio', { name: '全文' }))
    expect(within(dialog).getByTestId('source')).toHaveTextContent('<script>alert(1)</script>')
    expect(dialog.querySelector('script')).toBeNull()
    fireEvent.click(within(dialog).getByRole('button', { name: '存成文件' }))
    expect(names).toEqual(['a b 合同.eml'])
    expect(await file!.text()).toBe(source)
  })

  it('says when it cannot be had, and is not offered for a local copy', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":{"code":"provider_unavailable","message":"offline"}}', { status: 503, headers: { 'content-type': 'application/json' } })))
    const view = render(<Reader mail={message()} />)
    const dialog = openSource()
    expect(await within(dialog).findByRole('alert')).toHaveTextContent('暂时连不上邮箱')
    expect(within(dialog).getByRole('button', { name: '存成文件' })).toBeDisabled()
    fireEvent.click(within(dialog).getByRole('button', { name: '关闭' }))
    view.rerender(<Reader mail={message({ id: 8, direction: 'outgoing' })} />)
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.queryByRole('menuitem', { name: '查看原始邮件' })).not.toBeInTheDocument()
  })
})
