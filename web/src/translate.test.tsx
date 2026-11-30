import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MessageDetail } from './components/MessageDetail'
import type { Message, MessageDetails } from './types'

// A01 of review round 2: the translate menu item sent the message body to the
// deployment's NEXUSMAIL_TRANSLATE_URL without saying where, never asked again
// after the endpoint changed, and kept the request running after the user left.

function message(overrides: Partial<Message> = {}): Message {
  return {
    id: 1, account_id: 1, direction: 'incoming', subject: '主题', sender: 'A <a@x.com>',
    recipients: 'me@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: 'hi',
    body_state: 'ready', body_text: 'hello', received_at: 1767000000000,
    is_read: true, is_starred: false, has_attachments: false, ...overrides,
  }
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

function disclosure(endpointID: string, endpoint: string) {
  return { configured: true, endpoint, host: new URL(endpoint).hostname, endpoint_id: endpointID, local: false, fields: ['text', 'target_lang'], max_chars: 12000 }
}

let current = disclosure('endpoint-1', 'https://translate.one.test/v1')
let translateReply: (init: RequestInit) => Promise<Response> = async () => json({ text: '你好' })
const translateCalls: RequestInit[] = []

function mount() {
  const onNotice = vi.fn()
  const view = render(<MessageDetail
    selected={message()}
    details={{ message: message(), attachments: [] } as MessageDetails}
    autoLoadRemoteImages={false}
    onBack={() => {}} onStar={() => {}} onArchive={() => {}} onJunk={() => {}} onReply={() => {}}
    onNotice={onNotice}
  />)
  return { onNotice, view }
}

async function clickTranslate() {
  fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
  fireEvent.click(await screen.findByRole('menuitem', { name: /一键翻译/ }))
}

describe('translation consent', () => {
  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem('nexusmail.csrf', 'csrf')
    translateCalls.length = 0
    current = disclosure('endpoint-1', 'https://translate.one.test/v1')
    translateReply = async () => json({ text: '你好' })
    vi.stubGlobal('fetch', vi.fn(async (path: string, init: RequestInit = {}) => {
      if (path === '/api/v1/translate/disclosure') return json(current)
      if (path.endsWith('/translate')) { translateCalls.push(init); return translateReply(init) }
      return json({}, 404)
    }))
  })
  afterEach(cleanup)

  it('shows the endpoint and fields first, and sends nothing when declined', async () => {
    mount()
    await clickTranslate()
    const prompt = await screen.findByRole('dialog', { name: '确认翻译服务' })
    expect(prompt).toHaveTextContent('https://translate.one.test/v1')
    expect(prompt).toHaveTextContent('text、target_lang')
    expect(prompt).toHaveTextContent('12,000')
    fireEvent.click(screen.getByRole('button', { name: '不发送' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '确认翻译服务' })).not.toBeInTheDocument())
    expect(translateCalls).toHaveLength(0)

    // Declining stores nothing: the next attempt asks again.
    await clickTranslate()
    expect(await screen.findByRole('dialog', { name: '确认翻译服务' })).toBeInTheDocument()
    expect(translateCalls).toHaveLength(0)
  })

  it('sends with the agreed endpoint_id, and asks again after the endpoint changes', async () => {
    mount()
    await clickTranslate()
    fireEvent.click(await screen.findByRole('button', { name: '同意并翻译' }))
    expect(await screen.findByText('你好')).toBeInTheDocument()
    expect(translateCalls).toHaveLength(1)
    expect(JSON.parse(String(translateCalls[0].body))).toEqual({ target_lang: 'zh-CN', endpoint_id: 'endpoint-1' })

    // Same endpoint: no second prompt.
    await clickTranslate()
    await waitFor(() => expect(translateCalls).toHaveLength(2))
    expect(screen.queryByRole('dialog', { name: '确认翻译服务' })).not.toBeInTheDocument()

    // The operator changes NEXUSMAIL_TRANSLATE_URL.
    current = disclosure('endpoint-2', 'https://translate.two.test/v2')
    await clickTranslate()
    expect(await screen.findByRole('dialog', { name: '确认翻译服务' })).toHaveTextContent('https://translate.two.test/v2')
    expect(translateCalls).toHaveLength(2)
  })

  it('asks again when the server reports the consent is for another endpoint', async () => {
    localStorage.setItem('nexusmail.translate-consent', 'endpoint-1')
    translateReply = async () => json({ error: { code: 'translate_consent_required', message: 'confirm' } }, 409)
    mount()
    current = disclosure('endpoint-1', 'https://translate.one.test/v1')
    await clickTranslate()
    await waitFor(() => expect(translateCalls).toHaveLength(1))
    expect(await screen.findByRole('dialog', { name: '确认翻译服务' })).toBeInTheDocument()
    expect(localStorage.getItem('nexusmail.translate-consent')).toBeNull()
  })

  it('cancels a translation in flight when the reader goes away', async () => {
    localStorage.setItem('nexusmail.translate-consent', 'endpoint-1')
    let signal: AbortSignal | undefined
    translateReply = init => new Promise((_, reject) => {
      signal = init.signal ?? undefined
      signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    })
    const { view, onNotice } = mount()
    await clickTranslate()
    await waitFor(() => expect(signal).toBeDefined())
    view.unmount()
    expect(signal?.aborted).toBe(true)
    expect(onNotice).not.toHaveBeenCalledWith(expect.stringContaining('翻译失败'))
  })

  // Review round 3, A01: on a narrow screen "back" hides the reader without unmounting it.
  it('cancels a translation in flight when the person goes back to the list', async () => {
    localStorage.setItem('nexusmail.translate-consent', 'endpoint-1')
    let signal: AbortSignal | undefined
    translateReply = init => new Promise((_, reject) => {
      signal = init.signal ?? undefined
      signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    })
    mount()
    await clickTranslate()
    await waitFor(() => expect(signal).toBeDefined())
    fireEvent.click(screen.getByRole('button', { name: '返回列表' }))
    expect(signal?.aborted).toBe(true)
  })

  it('does not start a translation for a message left while its disclosure was loading', async () => {
    localStorage.setItem('nexusmail.translate-consent', 'endpoint-1')
    let releaseDisclosure: () => void = () => {}
    vi.mocked(fetch).mockImplementation(async (path: string | URL | Request, init: RequestInit = {}) => {
      if (path === '/api/v1/translate/disclosure') {
        await new Promise<void>(resolve => { releaseDisclosure = resolve })
        return json(current)
      }
      if (String(path).endsWith('/translate')) { translateCalls.push(init); return translateReply(init) }
      return json({}, 404)
    })
    mount()
    await clickTranslate()
    fireEvent.click(screen.getByRole('button', { name: '返回列表' }))
    releaseDisclosure()
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(translateCalls).toHaveLength(0)
  })

  it('sends nothing when no endpoint is configured', async () => {
    current = { configured: false, local: false, fields: ['text', 'target_lang'], max_chars: 12000 } as unknown as typeof current
    const { onNotice } = mount()
    await clickTranslate()
    await waitFor(() => expect(onNotice).toHaveBeenCalledWith(expect.stringContaining('未配置翻译服务')))
    expect(translateCalls).toHaveLength(0)
  })
})
