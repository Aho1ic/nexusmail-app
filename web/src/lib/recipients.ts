import { decodeAddressList, decodeEncodedWords } from './format'
import type { Message } from '../types'

export type Recipient = { address: string; name: string; isMe: boolean; kind: 'to' | 'cc' | 'bcc' }

// Everyone a message went to, the reader first among each group, and how to say it in a line: "发给 你 和另外 3 人".
export type Recipients = {
  people: Recipient[]
  // Who the line names; null is the reader.
  first: string | null
  others: number
  // The mailbox it came to, where the header has none of the reader's addresses: a list, a blind copy, a forward.
  deliveredTo?: string
}

// Characters nobody sees can turn a name around or hide an address in it.
// eslint-disable-next-line no-control-regex
const unseen = /[\u0000-\u001f\u007f-\u009f\u00ad\u061c\u180e\u200b-\u200f\u202a-\u202e\u2060-\u206f\ufeff]/g
export function withoutUnseen(value: string) { return value.replace(unseen, '') }

export function recipientsOf(message: Message, own: string[], mailbox?: string): Recipients | null {
  const mine = new Set(own.map(address => address.toLowerCase()))
  const seen = new Set<string>()
  const group = (value: string, kind: Recipient['kind']) => {
    const found: Recipient[] = []
    for (const entry of decodeAddressList(value)) {
      const person = parse(entry)
      if (!person || seen.has(person.address.toLowerCase())) continue
      seen.add(person.address.toLowerCase())
      found.push({ ...person, isMe: mine.has(person.address.toLowerCase()), kind })
    }
    return [...found.filter(person => person.isMe), ...found.filter(person => !person.isMe)]
  }
  const sent = message.direction === 'outgoing'
  const people = [...group(message.to, 'to'), ...group(message.cc, 'cc'), ...(sent ? group(message.bcc, 'bcc') : [])]
  if (people.length === 0) return null
  const includesMe = people.some(person => person.isMe)
  // Of mail the reader sent, themselves in copy are not who it was for.
  const named = sent ? people.find(person => !person.isMe) : includesMe ? undefined : people[0]
  return {
    people,
    first: named ? shownName(named) : null,
    others: people.length - 1,
    ...(!sent && !includesMe && mailbox && { deliveredTo: mailbox }),
  }
}

export function shownName(person: Recipient) { return person.name || person.address }

// The first of them that fit, the reader always among them.
export function firstOf(people: Recipient[], most: number) {
  if (people.length <= most) return people
  const first = people.slice(0, most)
  const me = people.find(person => person.isMe)
  return !me || first.includes(me) ? first : [...first.slice(0, -1), me]
}

function parse(entry: string): { address: string; name: string } | null {
  const text = withoutUnseen(decodeEncodedWords(entry)).trim()
  const bracketed = /^(.*)<([^<>\s]+@[^<>\s]+)>$/s.exec(text)
  const address = bracketed ? bracketed[2] : /^[^\s<>]+@[^\s<>]+$/.test(text) ? text : null
  if (!address) return null
  const name = (bracketed?.[1] ?? '').trim().replace(/^"(.*)"$/s, '$1').replace(/\\(.)/g, '$1').trim()
  // A name that is itself an address may be somebody else's.
  return { address, name: name.includes('@') ? '' : name }
}
