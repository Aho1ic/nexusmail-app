import { useMemo, useState } from 'react'
import { ArrowLeft, Download, Share2, Trash2, File, Paperclip } from 'lucide-react'
import { formatBytes, formatFullDate, displaySender } from '../../lib/format'
import { messageDocument, prepareMessageHTML, withoutCookies } from '../../lib/messagehtml'
import { loadPreferences } from '../../lib/preferences'
import { Avatar } from '../shared'
import { OtpChip } from '../OtpChip'
import { SignInLinkBar } from '../SignInLinkBar'
import type { TempMessage, TempAttachment } from '../../types'

const noInlineSources = new Map<string, string>()

interface TempMessageReaderProps {
  message: TempMessage | null
  onDelete: (id: number) => void
  onShare: (id: number) => void
  onNotice: (text: string) => void
  onBack?: () => void
}

export function TempMessageReader({
  message,
  onDelete,
  onShare,
  onNotice,
  onBack,
}: TempMessageReaderProps) {
  const attachments = useMemo(() => {
    try {
      // Legacy no-attachment messages store "null": JSON.parse succeeds, but
      // the result is not an array. A type assertion cannot validate wire data.
      const parsed: unknown = JSON.parse(message?.attachments_json || '[]')
      return Array.isArray(parsed) ? parsed.filter(isTempAttachment) : []
    } catch {
      return []
    }
  }, [message?.attachments_json])
  const bodyHTML = message?.body_html ?? ''
  const bodyText = message?.body_text ?? ''
  const hasHTMLBody = useMemo(() => hasHTMLContent(bodyHTML), [bodyHTML])
  const hasBody = hasHTMLBody || hasTextContent(bodyText)

  // Remote images load for one message at a time, when asked; the choice is keyed on
  // the message so the next one starts blocked again (2026-12-01 R89).
  const [imagesAllowedFor, setImagesAllowedFor] = useState<number | null>(null)
  const loadRemoteImages = message !== null && imagesAllowedFor === message.id
  const hasRemoteImages = bodyHTML.includes('data-nexusmail-remote-src') || bodyHTML.includes('data-nexusmail-remote-style-bg')

  // The frame is a sandboxed opaque origin, so contentDocument is unreachable
  // and doc.write would silently no-op; srcDoc is the same contract MessageDetail
  // uses for the primary mailbox. Memoized: a fresh string per render navigates
  // the frame and resets its scroll on every parent update.
  const frameDoc = useMemo(() => {
    const body = hasHTMLBody ? prepareMessageHTML(bodyHTML, noInlineSources, loadRemoteImages, loadPreferences().askBeforeLinks) : `<pre style="white-space: pre-wrap; font-family: sans-serif; font-size: 14px; line-height: 1.6; color: #1a1a1a;">${escapeHTML(bodyText)}</pre>`
    return messageDocument(body)
  }, [bodyHTML, bodyText, hasHTMLBody, loadRemoteImages])

  if (!message) {
    return (
      <div className="flex h-full w-full items-center justify-center p-6 text-center text-sm text-black/40">
        选择左侧邮件以查看详情
      </div>
    )
  }

  function downloadRaw() {
    if (!message) return
    window.open(`/api/v1/gateway/messages/${message.id}/raw`, '_blank')
  }

  function downloadAttachment(index: number) {
    if (!message) return
    window.open(`/api/v1/gateway/messages/${message.id}/attachments/${index}`, '_blank')
  }

  return (
    <div className="flex h-full min-h-0 w-full flex-col overflow-hidden bg-white">
      {/* Top Toolbar */}
      <div className="flex shrink-0 items-center justify-between border-b border-black/5 px-4 py-2.5 sm:px-6">
        <div>
          {onBack && (
            <button
              type="button"
              onClick={onBack}
              className="inline-flex items-center gap-2 rounded-lg px-2 py-1.5 text-xs font-semibold text-pine hover:bg-paper 2xl:hidden"
            >
              <ArrowLeft size={16} />
              <span>返回邮件列表</span>
            </button>
          )}
        </div>

        {/* Action Buttons */}
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => onShare(message.id)}
            className="rounded-xl border border-black/10 bg-white p-2 text-black/60 shadow-sm transition hover:bg-paper hover:text-ink active:scale-95"
            title="生成公开分享链接"
            aria-label="生成公开分享链接"
          >
            <Share2 size={15} />
          </button>
          <button
            type="button"
            onClick={downloadRaw}
            className="rounded-xl border border-black/10 bg-white p-2 text-black/60 shadow-sm transition hover:bg-paper hover:text-ink active:scale-95"
            title="下载原始 .eml 文件"
            aria-label="下载原始 .eml 文件"
          >
            <Download size={15} />
          </button>
          <button
            type="button"
            onClick={() => onDelete(message.id)}
            className="rounded-xl border border-black/10 bg-white p-2 text-coral/80 shadow-sm transition hover:bg-coral/10 hover:text-coral active:scale-95"
            title="删除邮件"
            aria-label="删除邮件"
          >
            <Trash2 size={15} />
          </button>
        </div>
      </div>

      {/* Message Header (A-side NexusMail style) */}
      <div className="flex shrink-0 flex-col border-b border-black/5 p-5 sm:p-7">
        <p className="text-[10px] font-bold uppercase tracking-[.2em] text-pine/40">
          {formatFullDate(message.received_at)}
        </p>
        <h1 className="mt-2.5 break-words font-serif text-2xl font-bold leading-tight text-ink sm:text-3xl">
          {message.subject || '（无主题）'}
        </h1>
        <div className="mt-5 flex items-center gap-3 border-t border-black/5 pt-4">
          <Avatar label={displaySender(message.sender || message.envelope_from)} />
          <div className="min-w-0">
            <div className="truncate font-serif text-base font-semibold text-ink sm:text-lg">
              {displaySender(message.sender || message.envelope_from)}
            </div>
            <div className="truncate text-xs text-black/45">
              发给 {message.recipients || '我'}
            </div>
          </div>
        </div>

        {message.otp_code && (
          <OtpChip code={message.otp_code} onNotice={onNotice} />
        )}
        <SignInLinkBar message={message} />
      </div>

      {/* Attachments bar */}
      {attachments.length > 0 && (
        <div className="flex max-h-[25%] shrink-0 flex-wrap items-center gap-2 overflow-y-auto border-b border-black/5 bg-paper/50 px-4 py-3 sm:px-6">
          <div className="flex items-center gap-1.5 text-xs font-semibold text-black/50">
            <Paperclip size={14} />
            <span>附件 ({attachments.length}):</span>
          </div>
          {attachments.map(att => (
            <button
              key={att.index}
              type="button"
              onClick={() => downloadAttachment(att.index)}
              className="inline-flex items-center gap-1.5 rounded-lg border border-black/10 bg-white px-2.5 py-1 text-xs font-medium shadow-sm transition hover:bg-paper active:scale-95"
            >
              <File size={13} className="text-pine" />
              <span className="max-w-[150px] truncate">{att.filename}</span>
              <span className="text-[10px] text-black/40">({formatBytes(att.size_bytes)})</span>
            </button>
          ))}
        </div>
      )}

      {hasRemoteImages && !loadRemoteImages && (
        <div role="status" className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-amber-200/80 bg-amber-50 px-4 py-2.5 text-xs text-amber-900 sm:px-6">
          <span>已阻止远程图片，避免发件人追踪阅读。</span>
          <button
            type="button"
            onClick={() => setImagesAllowedFor(message.id)}
            className="rounded-xl bg-amber-800 px-3 py-1.5 font-semibold text-white transition hover:bg-amber-900"
          >
            加载本封图片
          </button>
        </div>
      )}

      {/* Sandboxed Body Iframe */}
      <div className="min-h-0 flex-1 overflow-hidden p-2">
        {hasBody ? (
          <iframe
            key={message.id}
            title="邮件正文预览"
            sandbox="allow-popups allow-popups-to-escape-sandbox"
            referrerPolicy="no-referrer"
            {...withoutCookies}
            srcDoc={frameDoc}
            className="h-full w-full rounded-card border border-black/5 bg-white"
          />
        ) : (
          <div role="status" className="grid h-full place-items-center p-6 text-center text-sm text-black/40">
            这封邮件没有正文，可查看附件或下载原始邮件。
          </div>
        )}
      </div>
    </div>
  )
}

function hasTextContent(text: string): boolean {
  return Boolean(text.replace(/[\u200b-\u200d\u2060\ufeff]/g, '').trim())
}

function hasHTMLContent(html: string): boolean {
  if (!html.trim()) return false
  // Inspect an inert fragment, never attach mail HTML to the host document.
  // Empty editor markup and zero-width spacing are not a readable alternative.
  const template = document.createElement('template')
  template.innerHTML = html
  const content = template.content
  content.querySelectorAll('script, style, template, title').forEach(node => node.remove())
  if (hasTextContent(content.textContent ?? '')
    || content.querySelector('img:not([data-nexusmail-tracker]), [data-nexusmail-remote-src], [data-nexusmail-remote-style-bg]')) return true
  return Array.from(content.querySelectorAll<HTMLElement>('[style]'))
    .some(element => element.style.backgroundImage.includes('url('))
}

function isTempAttachment(value: unknown): value is TempAttachment {
  if (!value || typeof value !== 'object') return false
  const item = value as Partial<TempAttachment>
  return typeof item.index === 'number' && Number.isSafeInteger(item.index) && item.index >= 0
    && typeof item.filename === 'string' && typeof item.content_type === 'string'
    && typeof item.size_bytes === 'number' && Number.isFinite(item.size_bytes) && item.size_bytes >= 0
}

function escapeHTML(str: string): string {
  return str.replace(/[&<>'"]/g, tag => ({
    '&': '&amp;',
    '<': '&lt;',
    '>': '&gt;',
    "'": '&#39;',
    '"': '&quot;',
  }[tag] || tag))
}
