import { cleanup, createEvent, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MessageDetail } from './components/MessageDetail'
import type { Message } from './types'

// An attachment used to be a plain link: with the mailbox offline the whole page turned into the server's JSON error,
// and the open mail was gone.

const message: Message = {
  id: 7, account_id: 1, direction: 'incoming', subject: '合同', sender: 'A <a@x.com>', recipients: 'me@example.com', from: '[]', to: '[]',
  cc: '[]', bcc: '[]', snippet: 'hi', body_state: 'ready', body_text: 'hello', received_at: 1767000000000, is_read: true, is_starred: false, has_attachments: true,
}
const attachment = { id: 3, message_id: 7, filename: '合同.pdf', content_type: 'application/pdf', size_bytes: 9, fetch_state: 'remote' }

let saved: { name: string; url: string }[]
let answer: () => Response | Promise<Response>

beforeEach(() => {
  saved = []
  vi.stubGlobal('fetch', vi.fn(async () => answer()))
  URL.createObjectURL = vi.fn(() => 'blob:saved')
  URL.revokeObjectURL = vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push({ name: this.download, url: this.href }) })
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

function link() {
  render(<MessageDetail selected={message} details={{ message, attachments: [attachment] }} autoLoadRemoteImages={false}
    onBack={() => {}} onStar={() => {}} onArchive={() => {}} onReply={() => {}} onNotice={() => {}} />)
  return screen.getByRole('link', { name: /合同\.pdf/ })
}

describe('saving an attachment', () => {
  it('saves the file under its name once all of it is there', async () => {
    answer = () => new Response('pdf-bytes', { headers: { 'content-type': 'application/pdf', 'content-length': '9' } })
    const target = link()
    const click = createEvent.click(target)
    fireEvent(target, click)
    // The page stays where it is.
    expect(click.defaultPrevented).toBe(true)
    await waitFor(() => expect(saved).toEqual([{ name: '合同.pdf', url: 'blob:saved' }]))
    expect(fetch).toHaveBeenCalledWith('/api/v1/messages/7/attachments/3', { credentials: 'include' })
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it.each([
    ['the mailbox is offline', () => new Response('{"error":{"code":"provider_unavailable"}}', { status: 503, headers: { 'content-type': 'application/json' } }), '没有保存：暂时连不上邮箱服务器，点一下重试'],
    ['the file is gone', () => new Response('{}', { status: 404 }), '没有保存：邮箱里已经没有这个附件'],
    ['the transfer was cut short', () => new Response('pdf-', { headers: { 'content-length': '9' } }), '没有保存：下载不完整，点一下重试'],
    ['the connection dropped', () => { throw new TypeError('Failed to fetch') }, '没有保存：连接中断了，点一下重试'],
  ])('says so when %s, and leaves no file', async (_, reply, text) => {
    answer = reply
    const target = link()
    fireEvent.click(target)
    expect(await screen.findByRole('alert')).toHaveTextContent(text)
    expect(saved).toEqual([])

    answer = () => new Response('pdf-bytes')
    fireEvent.click(target)
    await waitFor(() => expect(saved).toHaveLength(1))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('does not mistake a compressed transfer for a short one', async () => {
    answer = () => new Response('pdf-bytes', { headers: { 'content-length': '5', 'content-encoding': 'gzip' } })
    fireEvent.click(link())
    await waitFor(() => expect(saved).toHaveLength(1))
  })

  it('leaves a click for another tab to the browser', () => {
    const target = link()
    const click = createEvent.click(target, { metaKey: true })
    fireEvent(target, click)
    expect(click.defaultPrevented).toBe(false)
    expect(fetch).not.toHaveBeenCalled()
  })
})
