import { afterEach, describe, expect, it, vi } from 'vitest'
import { exportMessagePDF } from './messageActions'
import type { Message } from '../types'

// The print view is an about:blank popup, and an about:blank document inherits the
// opener's Content-Security-Policy. Production serves `script-src 'self'`, so the
// inline `<script>window.print()</script>` the view used to carry never ran there: the
// window opened and the print dialog never came. The parent now drives the print.

const message: Message = {
  id: 7, account_id: 1, direction: 'incoming', subject: '季度报告 <draft>', sender: 'Boss <boss@example.com>',
  recipients: 'me@example.com', from: '[]', to: '[]', cc: '[]', bcc: '[]', snippet: 'numbers',
  body_text: 'Body with <b>markup</b> & entities', body_state: 'ready', received_at: 0,
  is_read: true, is_starred: false, has_attachments: false,
}

function fakePrintWindow(readyState: DocumentReadyState = 'complete') {
  const written: string[] = []
  const listeners: Record<string, () => void> = {}
  const popup = {
    opener: {} as unknown,
    document: {
      title: '',
      readyState,
      write: vi.fn((html: string) => { written.push(html) }),
      close: vi.fn(),
    },
    focus: vi.fn(),
    print: vi.fn(),
    addEventListener: vi.fn((type: string, listener: () => void) => { listeners[type] = listener }),
  }
  return { popup, written, listeners }
}

afterEach(() => { vi.restoreAllMocks() })

describe('export to PDF', () => {
  it('prints from the parent rather than from a script inside the print view', () => {
    const { popup, written } = fakePrintWindow()
    vi.spyOn(window, 'open').mockReturnValue(popup as unknown as Window)

    expect(exportMessagePDF(message, null)).toContain('打印视图')

    const html = written.join('')
    expect(html).not.toMatch(/<script/i)
    expect(html).not.toMatch(/\son\w+\s*=/i)
    expect(popup.print).toHaveBeenCalledTimes(1)
    expect(popup.opener).toBeNull()
  })

  it('waits for the print view to finish loading before printing', () => {
    const { popup, listeners } = fakePrintWindow('loading')
    vi.spyOn(window, 'open').mockReturnValue(popup as unknown as Window)

    exportMessagePDF(message, null)
    expect(popup.print).not.toHaveBeenCalled()

    listeners.load()
    expect(popup.print).toHaveBeenCalledTimes(1)
  })

  it('escapes the message into the print view rather than writing it as markup', () => {
    const { popup, written } = fakePrintWindow()
    vi.spyOn(window, 'open').mockReturnValue(popup as unknown as Window)

    exportMessagePDF(message, { message, attachments: [] })

    const html = written.join('')
    expect(html).toContain('季度报告 &lt;draft&gt;')
    expect(html).toContain('Body with &lt;b&gt;markup&lt;/b&gt; &amp; entities')
  })

  it('reports a blocked popup instead of failing silently', () => {
    vi.spyOn(window, 'open').mockReturnValue(null)
    expect(exportMessagePDF(message, null)).toContain('拦截')
  })
})
