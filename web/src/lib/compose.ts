import { decodeAddressList, decodeEncodedWords, displaySender, formatFullDate } from './format'
import type { Message } from '../types'

// The three ways to answer a message, the same set the Mac reader offers.
export type ComposeMode = 'reply' | 'replyAll' | 'forward'

export type ComposePrefill = {
  to: string[]
  cc: string[]
  subject: string
  body: string
  // Set for replies only: the server derives In-Reply-To and References from it,
  // which is what keeps the answer in the original's thread at the provider. A
  // forward starts a thread of its own.
  sourceMessageID?: number
}

const emailPattern = /[\w.!#$%&'*+/=?^`{|}~-]+@[\w-]+(?:\.[\w-]+)+/g

// addressIn is the one address of a stored "Name <address>" or bare entry. The last
// <…> is it: a display name may hold an address of its own, in brackets or not.
function addressIn(entry: string): string | undefined {
  const bracketed = entry.match(/<([^<>\s]+@[^<>\s]+)>\s*$/)
  if (bracketed) return bracketed[1]
  const bare = entry.trim()
  return /^[^\s<>]+@[^\s<>]+$/.test(bare) ? bare : undefined
}

// emailsOf pulls bare addresses out of a JSON address list or a header string.
// Display names are dropped: the recipient fields take addresses only. A header
// string that is not a single address is searched for anything shaped like one.
export function emailsOf(value: string | undefined): string[] {
  if (!value) return []
  const decoded = decodeAddressList(value)
  const single = decoded.length > 0 ? undefined : addressIn(value)
  if (single) return [single]
  if (decoded.length === 0) return Array.from(value.matchAll(emailPattern), match => match[0])
  return decoded.map(addressIn).filter(address => address !== undefined)
}

// unique keeps the first copy of each address, case-insensitively, and skips the
// ones already used — the user's own addresses and the ones placed earlier — so a
// reply-all never mails the user back or lists a recipient twice.
function unique(values: string[], seen: Set<string>): string[] {
  const out: string[] = []
  for (const value of values) {
    const key = value.toLowerCase()
    if (seen.has(key)) continue
    seen.add(key)
    out.push(value)
  }
  return out
}

// prefix adds Re:/Fwd: once. An English tag already there is normalised ("re:  x"
// becomes "Re: x"); a Chinese one ("回复：x") is kept as written, so answering it
// does not become "Re: 回复：x".
function prefix(tag: 'Re:' | 'Fwd:', subject: string) {
  const clean = subject.trim()
  const english = tag === 'Re:' ? /^re\s*:\s*/i : /^fwd?\s*:\s*/i
  const chinese = tag === 'Re:' ? /^回复\s*[:：]/ : /^转发\s*[:：]/
  if (english.test(clean)) return `${tag} ${clean.replace(english, '')}`
  if (chinese.test(clean)) return clean
  return clean ? `${tag} ${clean}` : tag
}

// signatureBlock is the RFC 3676 4.3 "-- " separator and the signature, the form
// mail clients recognise and the Mac composer writes.
export function signatureBlock(signature: string | undefined) {
  const clean = (signature ?? '').replace(/\r\n?/g, '\n').trim()
  return clean ? `-- \n${clean}` : ''
}

// bodyWith leaves two blank lines for the cursor, then the signature, then the
// quoted or forwarded original — the Mac's PersonalSignature.body order.
export function bodyWith(signature: string | undefined, tail = '') {
  const parts = [signatureBlock(signature), tail].filter(Boolean)
  return parts.length ? `\n\n${parts.join('\n\n')}` : ''
}

// The original's text: the full body when the reading pane has loaded it, the
// feed snippet otherwise (a row carries no body).
function originalText(message: Message) {
  return (message.body_text ?? '').trim() || message.snippet || ''
}

export function composePrefill(mode: ComposeMode, message: Message, ownAddresses: string[], signature?: string): ComposePrefill {
  const seen = new Set(ownAddresses.map(address => address.toLowerCase()))
  const from = decodeEncodedWords(displaySender(message.sender))
  const header = `在 ${formatFullDate(message.received_at)}，${from} 写道：`
  if (mode === 'forward') {
    const recipients = emailsOf(message.to)
    const original = [
      '---------- 转发的邮件 ----------',
      `发件人：${decodeEncodedWords(message.sender)}`,
      `日期：${formatFullDate(message.received_at)}`,
      `主题：${message.subject}`,
      ...(recipients.length ? [`收件人：${recipients.join(', ')}`] : []),
      '',
      originalText(message),
    ].join('\n')
    return { to: [], cc: [], subject: prefix('Fwd:', message.subject), body: bodyWith(signature, original) }
  }
  const target = emailsOf(message.reply_to).length ? emailsOf(message.reply_to) : emailsOf(message.from).length ? emailsOf(message.from) : emailsOf(message.sender)
  let primary = unique(target, seen)
  // Answering one's own sent mail addresses its recipients, not the user again.
  if (primary.length === 0) primary = unique(emailsOf(message.to), seen)
  const otherTo = mode === 'replyAll' ? unique(emailsOf(message.to), seen) : []
  const cc = mode === 'replyAll' ? unique(emailsOf(message.cc), seen) : []
  const quoted = [header, ...originalText(message).split('\n')].map(line => `> ${line}`).join('\n')
  return {
    to: [...primary, ...otherTo],
    cc,
    subject: prefix('Re:', message.subject),
    body: bodyWith(signature, quoted),
    sourceMessageID: message.id,
  }
}
