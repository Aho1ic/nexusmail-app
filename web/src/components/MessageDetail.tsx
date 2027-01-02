import { useEffect, useMemo, useRef, useState } from 'react'
import { Archive, CalendarPlus, ChevronDown, CodeXml, FileDown, FolderInput, Forward, Languages, LoaderCircle, Mail, MailOpen, MoreVertical, Reply, ReplyAll, Share2, Star, ShieldAlert, Trash2, Type } from 'lucide-react'
import { displaySender, formatFullDate, messageOf } from '../lib/format'
import { countTrackers, inlineImageRefs, messageDocument, prepareMessageHTML, withoutCookies } from '../lib/messagehtml'
import { copyText } from '../lib/notifications'
import { buildCalendarICS, exportMessagePDF, isMacLike, openSystemCalendar, shareMessage } from '../lib/messageActions'
import { api, APIError } from '../lib/api'
import { defaultTextSize, textSizes } from '../lib/preferences'
import { senderEmail } from '../lib/sender'
import { grantTranslateConsent, revokeTranslateConsent, translateConsentFor } from '../lib/translateConsent'
import type { Mailbox, Message, MessageDetails, TranslateDisclosure } from '../types'
import { Attachments } from './Attachments'
import { OriginalMailDialog } from './OriginalMailDialog'
import { PictureLine } from './PictureLine'
import { useRecipients } from './RecipientsLine'
import { Avatar } from './shared'
import { OtpChip } from './OtpChip'
import { PhishingWarning } from './PhishingWarning'

type Props = {
  selected: Message
  details: MessageDetails | null
  loadError?: string
  autoLoadRemoteImages: boolean
  onBack: () => void
  onStar: () => void
  onArchive: () => void
  onJunk?: () => void
  onReply: () => void
  onReplyAll?: () => void
  onForward?: () => void
  onTrash?: () => void
  onToggleRead?: () => void
  onMove?: (mailbox: Mailbox) => void
  // The account tag (邮箱标签) and its colour, shown beside the recipient line.
  tag?: string
  accountColor?: string
  // The folder on screen, left out of the move targets.
  currentMailboxID?: number | null
  canTrash?: boolean
  onNotice: (text: string) => void
  // The reader's own addresses, and the one of the mailbox this message is in.
  own?: string[]
  mailbox?: string
  // Stop at a page that shows a link's whole address before it opens.
  askBeforeLinks?: boolean
  textSize?: number
  onTextSize?: (size: number) => void
  // Addresses whose pictures are shown without asking, as long as the provider vouches for the sender.
  pictureSenders?: string[]
  onRememberPictures?: (address: string, remember: boolean) => void
}

// noInlineSources is a shared empty map so the pre-resolution render and the
// message-change reset both settle on one identity, which lets setState bail out
// instead of scheduling a render that changes nothing.
const noInlineSources: Map<string, string> = new Map()
const nobody: string[] = []

export function MessageDetail({ selected, details, loadError, autoLoadRemoteImages, onBack, onStar, onArchive, onJunk, onReply, onReplyAll, onForward, onTrash, onToggleRead, onMove, tag, accountColor, currentMailboxID, canTrash = true, onNotice, own = nobody, mailbox, askBeforeLinks = false, textSize = defaultTextSize, onTextSize, pictureSenders = nobody, onRememberPictures }: Props) {
  const message = details?.message ?? selected
  const bodyHTML = message.body_html ?? ''
  // Pictures are blocked again for every message, so a yes to one sender never tells the next that their mail is read.
  // The yes is kept with its message rather than taken back in an effect, which would come one drawing late.
  const [picturesAskedFor, setPicturesAskedFor] = useState<number | null>(null)
  const [showSource, setShowSource] = useState(false)
  const [menuOpen, setMenuOpen] = useState(false)
  const [translation, setTranslation] = useState<{ id: number; text: string } | null>(null)
  const [translating, setTranslating] = useState(false)
  // Move targets: the message's own account's folders, read when the move list is
  // first opened rather than with every message.
  const [moveTargets, setMoveTargets] = useState<Mailbox[] | null>(null)
  const [showMove, setShowMove] = useState(false)
  // The disclosure waiting for the user's answer before the first translation
  // to this endpoint. Nothing is sent while it is open, or after "不发送".
  const [consentPrompt, setConsentPrompt] = useState<TranslateDisclosure | null>(null)
  const translateAbort = useRef<AbortController | null>(null)
  // Bumped whenever the person leaves the message or the reader, so a translation whose disclosure was still loading
  // does not start for the mail they left (review round 3, A01).
  const translateGeneration = useRef(0)
  const menuRef = useRef<HTMLDivElement>(null)
  const moreButtonRef = useRef<HTMLButtonElement>(null)
  useEffect(() => { setMenuOpen(false); setTranslation(null); setTranslating(false); setConsentPrompt(null); setShowMove(false); setShowSource(false) }, [message.id])
  useEffect(() => { setMoveTargets(null) }, [message.account_id])
  // Leaving the message (or the reader) cancels a translation in flight: the
  // fetch is aborted, and the server cancels its request to the translator.
  useEffect(() => () => { translateGeneration.current++; translateAbort.current?.abort(); translateAbort.current = null }, [message.id])
  // On a narrow screen "back" only hides the reader, which stays mounted: leaving it cancels like leaving the message.
  function leaveReader() {
    translateGeneration.current++
    translateAbort.current?.abort()
    translateAbort.current = null
    setTranslating(false)
    setConsentPrompt(null)
    onBack()
  }
  useEffect(() => {
    if (!menuOpen) {
      moreButtonRef.current?.focus()
      return
    }
    const items = () => Array.from(menuRef.current?.querySelectorAll<HTMLElement>('[role="menuitem"]') ?? [])
    items()[0]?.focus()
    const onDown = (event: MouseEvent) => {
      if (menuRef.current && !menuRef.current.contains(event.target as Node)) setMenuOpen(false)
    }
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        setMenuOpen(false)
        moreButtonRef.current?.focus()
        return
      }
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp' && event.key !== 'Home' && event.key !== 'End') return
      const list = items()
      if (list.length === 0) return
      event.preventDefault()
      const index = list.indexOf(document.activeElement as HTMLElement)
      if (event.key === 'Home') list[0].focus()
      else if (event.key === 'End') list[list.length - 1].focus()
      else if (event.key === 'ArrowDown') list[(index + 1 + list.length) % list.length].focus()
      else list[(index - 1 + list.length) % list.length].focus()
    }
    document.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onDown)
      document.removeEventListener('keydown', onKey)
    }
  }, [menuOpen])
  const [inlineSources, setInlineSources] = useState(noInlineSources)
  const attachments = details?.attachments
  const inlineRefs = useMemo(() => inlineImageRefs(bodyHTML, attachments ?? [], message.id), [bodyHTML, attachments, message.id])
  // The frame cannot fetch its own inline parts — see prepareMessageHTML — so the
  // parent fetches them with its credentials and the bytes are substituted into the
  // document before it is handed to srcDoc. Nothing is retained across messages:
  // the map is dropped on every change and the request is aborted, so reading mail
  // does not accumulate one resolved part per inline image per message.
  useEffect(() => {
    setInlineSources(noInlineSources)
    if (inlineRefs.length === 0) return
    const abort = new AbortController()
    let live = true
    void (async () => {
      const resolved = await Promise.all(inlineRefs.map(async ref => {
        try {
          const response = await fetch(ref.url, { credentials: 'same-origin', signal: abort.signal })
          if (!response.ok) return null
          const blob = await response.blob()
          // FileReader rather than a hand-rolled base64 pass: it takes arbitrary
          // binary without a per-byte String.fromCharCode loop, and carries the
          // part's own content type into the URL.
          const source = await new Promise<string>((resolve, reject) => {
            const reader = new FileReader()
            reader.onerror = () => reject(reader.error)
            reader.onload = () => resolve(String(reader.result))
            reader.readAsDataURL(blob)
          })
          return [ref.contentID, source] as const
        } catch {
          // A part that cannot be fetched — 4xx, a transport failure, or the abort
          // when the message changes — falls back to the blocked-image presentation,
          // the same placeholder a blocked remote image gets.
          return null
        }
      }))
      if (!live) return
      const next = new Map(resolved.filter((entry): entry is readonly [string, string] => entry !== null))
      if (next.size > 0) setInlineSources(next)
    })()
    return () => { live = false; abort.abort() }
  }, [inlineRefs])
  const address = senderEmail(message)
  const canRemember = details?.sender_verified === true && onRememberPictures !== undefined
  const isRemembered = pictureSenders.includes(address)
  const showing = autoLoadRemoteImages ? 'always' : canRemember && isRemembered ? 'remembered' : picturesAskedFor === message.id ? 'asked' : 'no'
  const loadRemoteImages = showing !== 'no'
  const renderedHTML = useMemo(() => prepareMessageHTML(bodyHTML, inlineSources, loadRemoteImages, askBeforeLinks), [bodyHTML, inlineSources, loadRemoteImages, askBeforeLinks])
  // messageDocument() allocates a fresh string every call. React treats a new
  // srcDoc prop as a navigation, so every parent re-render (MESSAGE_UPDATED
  // details refetch, menu open, toast, …) reloaded the sandbox frame and reset
  // its scrollTop to 0 — the intermittent "Craft 邮件不能上下滑动" report. Memo
  // on the rendered body keeps srcDoc referentially stable for one message.
  const frameDoc = useMemo(() => messageDocument(renderedHTML), [renderedHTML])
  const hasRemoteImages = bodyHTML.includes('data-nexusmail-remote-src') || bodyHTML.includes('data-nexusmail-remote-style-bg')
  const trackers = useMemo(() => countTrackers(bodyHTML), [bodyHTML])
  // The line about pictures parts the head from the text where it stands, and a rule does where it does not.
  const saysPictures = trackers > 0 || hasRemoteImages && showing !== 'always'
  const recipients = useRecipients(message, own, mailbox)
  // The size is the frame's and not the document's: another document would load anew and lose its place.
  const scale = textSize / defaultTextSize
  // The chip is both the Safari path (no notification buttons there) and the way
  // back to a code whose notification was dismissed or missed on a reconnect.
  const otpCode = details?.otp_code ?? ''
  async function copyCode() {
    const copied = await copyText(otpCode)
    onNotice(copied ? `已复制验证码 ${otpCode}` : `复制失败，验证码为 ${otpCode}`)
  }
  async function handleShare() {
    setMenuOpen(false)
    onNotice(await shareMessage(message) || '已取消分享')
  }
  function handlePDF() {
    setMenuOpen(false)
    onNotice(exportMessagePDF(message, details))
  }
  async function handleCalendar() {
    setMenuOpen(false)
    const built = buildCalendarICS(message, details)
    if (!built) { onNotice('未能从邮件中识别时间，请手动创建日程'); return }
    onNotice(await openSystemCalendar(message, details))
  }
  async function handleTranslate() {
    setMenuOpen(false)
    if (translating) return
    const generation = translateGeneration.current
    const messageID = message.id
    let disclosure: TranslateDisclosure
    try { disclosure = await api.translateDisclosure() } catch (err) { onNotice(`翻译失败：${messageOf(err)}`); return }
    if (generation !== translateGeneration.current) return
    if (!disclosure.configured || !disclosure.endpoint_id) {
      onNotice('未配置翻译服务：请在网关设置 NEXUSMAIL_TRANSLATE_URL')
      return
    }
    if (!translateConsentFor(disclosure.endpoint_id)) { setConsentPrompt(disclosure); return }
    await runTranslate(disclosure.endpoint_id, messageID)
  }
  async function acceptTranslateConsent() {
    const disclosure = consentPrompt
    setConsentPrompt(null)
    if (!disclosure?.endpoint_id) return
    grantTranslateConsent(disclosure.endpoint_id)
    await runTranslate(disclosure.endpoint_id)
  }
  async function runTranslate(endpointID: string, messageID = message.id) {
    translateAbort.current?.abort()
    const controller = new AbortController()
    translateAbort.current = controller
    setTranslating(true)
    try {
      const result = await api.translateMessage(messageID, 'zh-CN', endpointID, controller.signal)
      if (controller.signal.aborted) return
      setTranslation({ id: messageID, text: result.text })
      onNotice('已翻译为中文')
    } catch (err) {
      if (controller.signal.aborted) return
      if (err instanceof APIError && err.code === 'translate_consent_required') {
        // The endpoint changed since consent was given: ask again for the new one.
        revokeTranslateConsent()
        try { setConsentPrompt(await api.translateDisclosure()) } catch { onNotice('翻译服务已更换，请重新确认') }
      } else if (err instanceof APIError && err.code === 'translate_not_configured') {
        onNotice('未配置翻译服务：请在网关设置 NEXUSMAIL_TRANSLATE_URL')
      } else {
        onNotice(`翻译失败：${messageOf(err)}`)
      }
    } finally {
      if (translateAbort.current === controller) { translateAbort.current = null; setTranslating(false) }
    }
  }
  async function openMove() {
    setShowMove(open => !open)
    if (moveTargets) return
    try { setMoveTargets((await api.mailboxes(message.account_id)).items) }
    catch (err) { setShowMove(false); onNotice(`读取文件夹失败：${messageOf(err)}`) }
  }
  function handleMove(mailbox: Mailbox) {
    setMenuOpen(false)
    setShowMove(false)
    onMove?.(mailbox)
  }
  function handleJunk() {
    setMenuOpen(false)
    onJunk?.()
  }
  return <>
    {/* pb is tighter than pt so the divider sits closer to the toolbar, and the
        menu's top-full lands on that border rather than floating above it. */}
    <header ref={menuRef} className="relative flex items-center justify-between border-b border-black/10 px-3 pb-2 pt-3.5 sm:px-5">
      <button onClick={leaveReader} aria-label="返回列表" className="md:hidden icon-button"><ChevronDown className="rotate-90" size={19} /></button>
      <div className="flex sm:gap-1">
        <button onClick={onArchive} className="icon-button" title="归档 (e)"><Archive size={18} /></button>
        {onTrash && canTrash && <button onClick={onTrash} className="icon-button" title="移到废纸篓 (#)" aria-label="移到废纸篓"><Trash2 size={18} /></button>}
        <button onClick={onStar} className="icon-button" title="星标"><Star size={18} className={message.is_starred ? 'fill-amber-400 text-amber-400' : ''} /></button>
        {onToggleRead && <button onClick={onToggleRead} className="icon-button" title={message.is_read ? '标为未读 (u)' : '标为已读 (u)'} aria-label={message.is_read ? '标为未读' : '标为已读'}>{message.is_read ? <Mail size={18} /> : <MailOpen size={18} />}</button>}
        <button ref={moreButtonRef} onClick={() => setMenuOpen(open => !open)} className={`icon-button ${menuOpen ? 'bg-sage text-pine' : ''}`} aria-label="更多操作" aria-haspopup="menu" aria-expanded={menuOpen} title="更多操作"><MoreVertical size={18} /></button>
      </div>
      <div className="flex items-center sm:gap-1.5">
        {onReplyAll && <button onClick={onReplyAll} className="icon-button" title="全部回复 (a)" aria-label="全部回复"><ReplyAll size={18} /></button>}
        {onForward && <button onClick={onForward} className="icon-button" title="转发 (f)" aria-label="转发"><Forward size={18} /></button>}
        <button onClick={onReply} className="button-secondary shrink-0 whitespace-nowrap !px-3 sm:!px-4"><Reply size={16} />回复</button>
      </div>
      {menuOpen && <div role="menu" className="menu-pop absolute left-5 top-full z-40 w-[13.5rem]">
        {onTextSize && <div role="group" aria-label="正文字号" className="flex items-center border-b border-black/5 py-2 pl-3.5 pr-2 text-sm text-black/75">
          <Type size={15} className="mr-2.5" />字号<span className="flex-1" />
          <span className="flex h-[30px] items-center rounded-full bg-[#eef2ee] font-semibold text-pine">
            <button type="button" role="menuitem" aria-label="小一号" disabled={textSize <= textSizes.least} onClick={() => onTextSize(textSize - 1)} className="h-full w-9 rounded-full text-xs hover:bg-sage disabled:opacity-30">A</button>
            <span aria-live="polite" className="w-5 text-center text-xs font-normal text-black/55">{textSize}</span>
            <button type="button" role="menuitem" aria-label="大一号" disabled={textSize >= textSizes.most} onClick={() => onTextSize(textSize + 1)} className="h-full w-9 rounded-full text-[17px] leading-none hover:bg-sage disabled:opacity-30">A</button>
          </span>
        </div>}
        <MenuButton icon={<Share2 size={15} />} label="分享" onClick={handleShare} />
        {isMacLike() && <MenuButton icon={<CalendarPlus size={15} />} label="添加到日历" onClick={handleCalendar} />}
        <MenuButton icon={<FileDown size={15} />} label="导出 PDF" onClick={handlePDF} />
        {message.direction === 'incoming' && <MenuButton icon={<CodeXml size={15} />} label="查看原始邮件" onClick={() => { setMenuOpen(false); setShowSource(true) }} />}
        <MenuButton icon={<Languages size={15} />} label={translating ? '翻译中…' : '一键翻译'} onClick={handleTranslate} />
        {onMove && message.direction === 'incoming' && <>
          <div className="border-t border-black/5" />
          <MenuButton icon={<FolderInput size={15} />} label="移动到…" onClick={() => void openMove()} />
          {showMove && <div className="max-h-56 overflow-y-auto pl-6">
            {!moveTargets && <p className="px-3 py-2 text-[11px] text-black/40">读取文件夹…</p>}
            {moveTargets?.filter(box => box.id !== currentMailboxID).map(box => <MenuButton key={box.id} icon={null} label={box.display_name || box.remote_name} onClick={() => handleMove(box)} />)}
          </div>}
        </>}
        <div className="border-t border-black/5" />
        <MenuButton icon={<ShieldAlert size={15} />} label="举报垃圾邮件" danger onClick={handleJunk} />
      </div>}
    </header>
    {/* no-scrollbar: the reading pane is the one place the wheel is the primary
        navigation, and a permanent grey bar down the edge of every mail bought
        nothing — the wheel, J/K and touch all scroll without it. */}
    {/* The padding ramp starts at xl, not lg. At lg it was taking 96px from a pane
        that only had 266px, so a third of the reading width went to margin at the
        one width where the article could least afford it. */}
    <article className="no-scrollbar flex-1 overflow-y-auto px-6 py-8 xl:px-12 2xl:px-16">
      {/* Date, subject and sender take the full reading-pane content box (article
          width minus its responsive padding). Do not put max-w-5xl / mx-auto on this
          column: on a wide display the pane is far larger than 1024px, so a long
          subject wrapped inside that measure while hundreds of pixels of the pane
          stayed blank on the right — exactly the "first line still has a large empty
          margin" complaint. Greedy wrap at the pane edge is the strategy; the edge
          itself already moves with screen size via the three-pane layout + padding
          ramp (px-6 / xl:px-12 / 2xl:px-16).
          It is also a full-height flex column, which is what lets the body frame below
          claim the height the header and attachments do not use. min-h-full rather than
          h-full: mail taller than the pane still grows the column and scrolls the
          article, exactly as before. */}
      {/* break-words is what stops a subject from leaving the pane: a bracketed
          order number or a commit hash is one unbreakable token.
          Do not put text-balance / text-wrap:pretty on the subject: those wrap early
          to even the lines and reintroduce the blank-on-the-right look.
          The size ramp waits for xl for the same reason as the padding — 36px type in
          a 266px column wrapped every four characters. */}
      <div className="flex min-h-full w-full flex-col"><p className="text-[10px] font-bold uppercase tracking-[.2em] text-pine/40">{formatFullDate(message.received_at)}</p><h1 className="mt-3 break-words font-serif text-3xl leading-tight xl:text-4xl">{message.subject || '（无主题）'}</h1>
        <div className={`mt-7 ${details && saysPictures ? '' : 'border-b border-black/5 pb-6'}`}><div className="flex items-center gap-3"><Avatar label={displaySender(message.sender)} /><div className="min-w-0"><div className="truncate font-serif text-lg">{displaySender(message.sender)}</div><div className="flex min-w-0 items-center gap-1.5">{recipients.line}{tag && <span style={accountColor ? { color: accountColor, borderColor: `${accountColor}55` } : undefined} className="shrink-0 rounded-full border px-1.5 py-px text-[9px] font-bold">{tag}</span>}</div></div></div>{recipients.list}</div>
        <PhishingWarning signals={details?.phishing} />
        {otpCode && <OtpChip code={otpCode} onNotice={onNotice} />}
        {consentPrompt && <div role="dialog" aria-label="确认翻译服务" className="mt-6 max-w-3xl rounded-card border border-amber-300/70 bg-amber-50 p-4 text-sm text-amber-950">
          <p className="font-semibold">翻译会把这封邮件发给{consentPrompt.local ? '本机上的' : '外部'}翻译服务</p>
          <dl className="mt-2 grid grid-cols-[auto,1fr] gap-x-3 gap-y-1 text-xs leading-5">
            <dt className="text-amber-900/60">接收方</dt><dd className="break-all font-mono" data-testid="translate-endpoint">{consentPrompt.endpoint}</dd>
            <dt className="text-amber-900/60">发送内容</dt><dd>正文纯文本（无正文时为摘要），最多 {consentPrompt.max_chars.toLocaleString()} 个字符；以及目标语言。字段：{consentPrompt.fields.join('、')}</dd>
          </dl>
          <p className="mt-2 text-xs leading-5 text-amber-900/70">正文可能含有地址、签名或验证码。同意只对这个地址有效，网关换了翻译地址会再次询问。不同意则不发送任何内容。</p>
          <div className="mt-3 flex gap-2">
            <button type="button" onClick={acceptTranslateConsent} className="button-primary">同意并翻译</button>
            <button type="button" onClick={() => setConsentPrompt(null)} className="button-secondary">不发送</button>
          </div>
        </div>}
        {translation && translation.id === message.id && <div className="mt-6 max-w-3xl rounded-card border border-pine/10 bg-sage/40 p-4">
          <div className="mb-2 flex items-center justify-between gap-2">
            <span className="text-[10px] font-bold uppercase tracking-[.18em] text-pine/50">译文 · 中文</span>
            <button onClick={() => setTranslation(null)} className="text-[11px] text-black/40 hover:text-black/70">关闭</button>
          </div>
          <p className="whitespace-pre-wrap text-sm leading-6 text-black/75">{translation.text}</p>
        </div>}
        {!details && !loadError && <div className="grid h-52 place-items-center"><LoaderCircle className="animate-spin text-pine/40" /></div>}
        {!details && loadError && <div role="alert" className="my-10 max-w-3xl rounded-card bg-red-50 p-5 text-sm text-red-700 shadow-lift-1">
          <p className="font-semibold">正文加载失败</p>
          <p className="mt-1.5 leading-5 text-red-700/80">{loadError}</p>
          <p className="mt-2 text-xs text-red-700/60">关闭后重新打开这封邮件可以再试一次。</p>
        </div>}
        {/* Not "will retry on the next sync": the prefetch gives up on a body after
            maxBodyAttempts and stops enqueueing it for the life of the process, so that
            promise expires. Reopening does retry — the foreground fetch is not capped —
            and it is the only move left once the prefetch has written this state. */}
        {details && message.body_state === 'error' && <div className="my-10 max-w-3xl rounded-card bg-amber-50 p-5 text-sm text-amber-800 shadow-lift-1">正文获取失败，重新打开这封邮件可以再试一次。</div>}
        {details && message.body_state !== 'ready' && message.body_state !== 'error' && <div className="my-10 max-w-3xl rounded-card bg-sage/50 p-5 text-sm text-pine shadow-lift-1">正文正在从邮件服务商异步获取，稍后会自动刷新。</div>}
        {details && <PictureLine key={`pictures-${message.id}`} trackers={trackers} hasPictures={hasRemoteImages} showing={showing} canRemember={canRemember} isRemembered={isRemembered} sender={displaySender(message.sender)}
          onShow={() => setPicturesAskedFor(message.id)} onRemember={() => onRememberPictures?.(address, true)} onForget={() => { onRememberPictures?.(address, false); setPicturesAskedFor(null) }} />}
        {/* Only the HTML frame takes the full pane measure: the sender controls that
            layout and needs the room. Plain text wraps to whatever it is given, so it
            keeps a measure of its own — inheriting the full pane would set an
            unreadably long line on wide displays.
            flex-1 is what fixes the frame that used to render as a 520px band with the
            rest of a 1300px pane blank underneath it. The frame cannot size itself to
            its content — it is a scriptless sandbox, so nothing on either side may
            measure the document — so it takes the pane's leftover height and scrolls
            internally.
            The floor drops at md, where the pane is a column of its own. 520px there
            was larger than the height a 1440x900 pane has left to give (469px), so the
            floor pushed the article into an outer scrollbar to honour a minimum the
            screen could have filled by itself. 200px only guards the degenerate case —
            a window short enough that the header eats the column and flex-basis 0
            would otherwise leave the frame nothing. Below md the taller floor stays:
            a phone scrolls the article, and a frame that scrolls inside a scrolling
            page is worse on touch than a long page. */}
        {details && message.body_html ? <div className="relative mt-8 min-h-[520px] w-full flex-1 overflow-hidden md:min-h-[200px]"><iframe key={message.id} title="邮件正文" sandbox="allow-popups allow-popups-to-escape-sandbox" referrerPolicy="no-referrer" {...withoutCookies} srcDoc={frameDoc} className="absolute left-0 top-0 h-full w-full origin-top-left border-0" style={scale === 1 ? undefined : { width: `${100 / scale}%`, height: `${100 / scale}%`, transform: `scale(${scale})` }} /></div> : details && <pre className="mt-8 max-w-3xl whitespace-pre-wrap font-sans text-[15px] leading-7 text-black/75" style={scale === 1 ? undefined : { fontSize: 15 * scale, lineHeight: 28 / 15 }}>{message.body_text || message.snippet}</pre>}
        {!!details?.attachments?.length && <Attachments key={`files-${message.id}`} messageID={message.id} attachments={details.attachments} />}
      </div>
    </article>
    {showSource && <OriginalMailDialog message={message} onClose={() => setShowSource(false)} onNotice={onNotice} />}
  </>
}

function MenuButton({ icon, label, onClick, danger }: { icon: React.ReactNode; label: string; onClick: () => void; danger?: boolean }) {
  return <button role="menuitem" type="button" onClick={onClick} className={danger ? 'menu-item-danger' : 'menu-item'}>{icon}{label}</button>
}
