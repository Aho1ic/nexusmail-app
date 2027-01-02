import { useId, useMemo, useState } from 'react'
import { ChevronDown } from 'lucide-react'
import { decodeEncodedWords } from '../lib/format'
import { firstOf, recipientsOf, shownName, type Recipient } from '../lib/recipients'
import type { Message } from '../types'

const mostShown = 12
const kindNames = { to: '', cc: '抄送', bcc: '密送' }

// Under the sender: whom the message went to in one line, and behind it everyone, a capsule each. The list goes below the
// sender's whole row, so the two parts are handed out apart.
export function useRecipients(message: Message, own: string[], mailbox?: string) {
  // Opened for one message: the next one starts closed.
  const [openFor, setOpenFor] = useState<number | null>(null)
  const [allFor, setAllFor] = useState<number | null>(null)
  const open = openFor === message.id, all = allFor === message.id
  const id = useId()
  const recipients = useMemo(() => recipientsOf(message, own, mailbox), [message, own, mailbox])
  if (!recipients) return { line: <span className="truncate text-xs text-black/40">发给 {decodeEncodedWords(message.recipients) || '我'}</span>, list: null }
  const { people, first, others, deliveredTo } = recipients
  const line = <button type="button" onClick={() => setOpenFor(open ? null : message.id)} aria-expanded={open} aria-controls={id} className="flex min-w-0 items-center gap-1 rounded text-xs text-black/45 hover:text-black/70">
    <span className="truncate">发给 {first ?? <b className="font-semibold text-[#5b46a8]">你</b>}</span>
    {others > 0 && <span className="shrink-0">和另外 {others} 人</span>}
    <ChevronDown size={13} aria-hidden="true" className={`shrink-0 transition-transform ${open ? 'rotate-180' : ''}`} />
  </button>
  const shown = all ? people : firstOf(people, mostShown)
  const names = people.map(person => person.name)
  const twice = (person: Recipient) => person.name !== '' && names.indexOf(person.name) !== names.lastIndexOf(person.name)
  const chip = 'inline-flex h-[26px] max-w-full items-center rounded-full px-3 text-xs'
  const list = open && <div id={id} className="mt-3.5">
    <ul aria-label="收件人" className="flex flex-wrap items-center gap-1.5">
      {shown.map((person, index) => <li key={person.address} className="flex min-w-0 max-w-full items-center gap-1.5">
        {person.kind !== 'to' && shown[index - 1]?.kind !== person.kind && <span className="ml-1 shrink-0 text-[11px] text-black/40">{kindNames[person.kind]}</span>}
        <span title={person.address} className={person.isMe ? `${chip} bg-[#ebe6f8] font-semibold text-[#5b46a8]` : `${chip} bg-black/[.06] text-black/80`}><span className="truncate">{person.isMe ? `你 · ${person.address}` : twice(person) ? `${person.name} · ${person.address}` : shownName(person)}</span></span>
      </li>)}
      {shown.length < people.length && <li><button type="button" onClick={() => setAllFor(message.id)} className={`${chip} bg-[#e4ecfa] font-semibold text-[#2a5db0]`}>还有 {people.length - shown.length} 人</button></li>}
    </ul>
    {deliveredTo && <p className="mt-2 text-xs text-black/45">收件人里没有你的地址，这封信送到了 {deliveredTo}。</p>}
  </div>
  return { line, list }
}
