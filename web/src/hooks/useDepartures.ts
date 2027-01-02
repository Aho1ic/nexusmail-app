import { useCallback, useEffect, useRef, useState } from 'react'
import { APIError, api } from '../lib/api'
import type { Message, MessagePatch } from '../types'

export type Move = Pick<MessagePatch, 'archive' | 'junk' | 'trash' | 'mailbox_id'>
export type Departure = {
  key: number
  messages: Message[]
  move: Move
  // What the capsule says ("已归档 3 封"), and how the same is called when it fails ("归档").
  said: string
  verb: string
}
export type Settled = { done: Set<number>; failed: Set<number>; code: string; verb: string }

// How long a departure can be taken back, the apps' time (UndoTime).
export const undoTime = 6000

const nobody: ReadonlySet<number> = new Set()

// useDepartures holds back mail that is leaving the list: archived, deleted or moved. Nobody is told for undoTime, so
// taking it back cannot fail and the mail is where it was. The next departure, leaving the page and signing out send
// the one before at once.
//
// hidden names the mail the list must not show: what is held back, and what was sent and is not answered yet. onSettled
// runs in the same step that lifts it, so mail that is gone for good never shows for a moment in between.
export function useDepartures(onSettled: (result: Settled) => void) {
  const [current, setCurrent] = useState<Departure | null>(null)
  const [hidden, setHidden] = useState<ReadonlySet<number>>(nobody)
  const pending = useRef<Departure | null>(null)
  const timer = useRef<number | undefined>(undefined)
  const keys = useRef(0)
  const settled = useRef(onSettled)
  useEffect(() => { settled.current = onSettled })

  const show = useCallback((ids: Iterable<number>) => setHidden(before => {
    const next = new Set(before)
    for (const id of ids) next.delete(id)
    return next.size ? next : nobody
  }), [])

  const flush = useCallback(async (leaving = false) => {
    const departure = pending.current
    if (!departure) return
    pending.current = null
    window.clearTimeout(timer.current)
    setCurrent(shown => shown?.key === departure.key ? null : shown)
    // A request for each account: each has its own connection, so they need not wait for each other.
    const accounts = new Map<number, number[]>()
    for (const message of departure.messages) accounts.set(message.account_id, [...accounts.get(message.account_id) ?? [], message.id])
    const result: Settled = { done: new Set(), failed: new Set(), code: '', verb: departure.verb }
    await Promise.all(Array.from(accounts.values(), async ids => {
      try {
        const answer = await api.patchMessages(ids, departure.move, leaving)
        answer.done.forEach(id => result.done.add(id))
        answer.failed.forEach(one => { result.failed.add(one.id); result.code ||= one.code })
      } catch (err) {
        ids.forEach(id => result.failed.add(id))
        result.code ||= err instanceof APIError ? err.code : 'unreachable'
      }
    }))
    settled.current(result)
    show(departure.messages.map(message => message.id))
  }, [show])

  const leave = useCallback((messages: Message[], move: Move, said: string, verb: string) => {
    if (messages.length === 0) return
    void flush()
    const departure = { key: ++keys.current, messages, move, said, verb }
    pending.current = departure
    setCurrent(departure)
    setHidden(before => new Set([...before, ...messages.map(message => message.id)]))
    timer.current = window.setTimeout(() => void flush(), undoTime)
  }, [flush])

  const undo = useCallback(() => {
    const departure = pending.current
    if (!departure) return false
    pending.current = null
    window.clearTimeout(timer.current)
    setCurrent(null)
    show(departure.messages.map(message => message.id))
    return true
  }, [show])

  useEffect(() => {
    const leaving = () => void flush(true)
    window.addEventListener('pagehide', leaving)
    return () => { window.removeEventListener('pagehide', leaving); leaving() }
  }, [flush])

  return { current, hidden, leave, undo, flush }
}
