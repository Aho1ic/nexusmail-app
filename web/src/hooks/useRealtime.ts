import { useEffect, useRef } from 'react'
import { loadPreferences } from '../lib/preferences'
import type { EventEnvelope } from '../types'

const allRealtimeEvents = [
  'NEW_EMAIL', 'MESSAGE_UPDATED', 'ACCOUNT_STATUS', 'OUTBOX_UPDATED', 'DRAFT_UPDATED',
  'TEMP_MAIL_RECEIVED', 'TEMP_MAILBOX_UPDATED', 'TEMP_DOMAIN_UPDATED',
]

const mailFeedEvents = [
  'NEW_EMAIL', 'MESSAGE_UPDATED', 'ACCOUNT_STATUS', 'OUTBOX_UPDATED', 'DRAFT_UPDATED',
]

// One socket serves the whole session, so a component that needs events of its own
// registers here instead of connecting again. Module scope rather than context
// because the socket already lives outside the React tree.
const subscribers = new Set<(payload: EventEnvelope) => void>()
const resyncSubscribers = new Set<() => void>()

// Duplicate suppression for at-least-once delivery.
//
// The gateway writes a durable event row in the accepting transaction and marks it delivered
// only *after* publishing, so an event can legitimately be delivered twice when the process
// dies inside that window (and the outbox worker then replays it). Without this, the second
// copy runs the handler again and the user gets a second "收到新邮件" notification for one
// message — a duplicate the server cannot prevent from its side, because it cannot know
// whether the first publish reached the client.
//
// Keyed on the resource identity rather than the envelope's `sequence`, which is only a
// per-connection ordering hint: a replayed event gets a *new* sequence from the hub, so
// sequence cannot recognise it as the same event.
const deliveredEvents = new Map<string, number>()

// dedupWindowMs bounds the memory this holds. A replay arrives within the outbox lease (30s
// default) of the original, so a couple of minutes is generous while keeping the map small on
// a long-lived session; entries older than this are dropped on the next event.
const dedupWindowMs = 120_000

// eventKey is the identity of the fact an event announces. Events that carry neither id fall
// back to their type and are not deduplicated — dropping those would risk losing a real state
// change, and they are cheap to handle twice.
//
// A message id names its fact on its own. A mailbox-level event does not: the same mailbox is
// updated, extended, pinned and expired, and keying on the mailbox alone dropped every change
// after the first inside the window. Its identity is the change plus the moment the server
// stamped it — a replay keeps both, a new change differs in at least one.
function eventKey(payload: EventEnvelope): string | null {
  const data = payload?.data ?? {}
  const mailbox = data.mailbox_id
  const message = data.message_id
  if (mailbox === undefined || mailbox === null) return null
  if (message === undefined || message === null) {
    return `${payload.type}:m:${String(mailbox)}:${String(data.change ?? '')}:${String(payload.occurred_at ?? '')}`
  }
  return `${payload.type}:${String(mailbox)}:${String(message)}`
}

// isDuplicateEvent reports whether this event is a replay already handled inside the window.
// Exported so the at-least-once contract has a directly testable seam rather than being
// reachable only through a live socket, which no unit test can open.
export function isDuplicateEvent(payload: EventEnvelope, now: number): boolean {
  const key = eventKey(payload)
  if (key === null) return false
  for (const [k, at] of deliveredEvents) {
    if (now - at > dedupWindowMs) deliveredEvents.delete(k)
  }
  if (deliveredEvents.has(key)) return true
  deliveredEvents.set(key, now)
  return false
}

// resetEventDedup clears the window. Exported for tests, which must not inherit another
// case's identities; production never calls it.
export function resetEventDedup() { deliveredEvents.clear() }

// useRealtimeEvents delivers every accepted event to one extra listener. The
// callback is held in a ref so a caller may pass an inline function without
// re-subscribing on each render.
export function useRealtimeEvents(onEvent: (payload: EventEnvelope) => void) {
  const listener = useRef(onEvent)
  useEffect(() => { listener.current = onEvent }, [onEvent])
  useEffect(() => {
    const forward = (payload: EventEnvelope) => listener.current(payload)
    subscribers.add(forward)
    return () => { subscribers.delete(forward) }
  }, [])
}

export function useRealtimeResync(onResync: () => void) {
  const listener = useRef(onResync)
  useEffect(() => { listener.current = onResync }, [onResync])
  useEffect(() => {
    const forward = () => listener.current()
    resyncSubscribers.add(forward)
    return () => { resyncSubscribers.delete(forward) }
  }, [])
}
// The socket handler calls notify() from outside the React tree, so the desktop
// notification preference is mirrored here rather than read from state.
export const notificationsEnabled = { current: loadPreferences().desktopNotifications }

// Notification is absent in insecure contexts and some browsers; a throw here
// would kill the socket handler and stall realtime updates.
export function notify() {
  if (!notificationsEnabled.current) return
  try { if ('Notification' in window && Notification.permission === 'granted') new Notification('NexusMail 收到新邮件') }
  catch { /* notifications are best-effort */ }
}

export function useRealtime(onChange: () => void, onEvent: (payload: EventEnvelope) => void, onResync: () => void) {
  // Events are not persisted server-side, so the socket must outlive filter
  // changes. Holding the callbacks in refs keeps one connection for the
  // session instead of reconnecting whenever the mailbox or query changes.
  const handler = useRef(onChange)
  const events = useRef(onEvent)
  // Separate from onChange because the two have different costs: an event only
  // needs the feed (the hot path, deliberately cheap), while a reconnect has to
  // re-read everything that is carried by an event it may have missed. Account
  // status is the one that bites — the transition back to 'connected' is sent
  // once per session, so a socket that was down for it never learns the account
  // came back and the dot stays grey until a manual reload.
  const resync = useRef(onResync)
  useEffect(() => { handler.current = onChange }, [onChange])
  useEffect(() => { events.current = onEvent }, [onEvent])
  useEffect(() => { resync.current = onResync }, [onResync])
  useEffect(() => {
    let socket: WebSocket | undefined; let timer = 0; let coalesce = 0; let stopped = false; let delay = 250
    // A backlog of body fetches emits a burst of events; coalesce them into one refresh.
    const schedule = () => { window.clearTimeout(coalesce); coalesce = window.setTimeout(() => handler.current(), 80) }
    const connect = () => {
      const scheme = location.protocol === 'https:' ? 'wss' : 'ws'; socket = new WebSocket(`${scheme}://${location.host}/api/v1/ws`)
      // Any event missed while reconnecting is unrecoverable, so resync on open.
      // That includes the first open: a page loaded while an account was still
      // syncing would otherwise keep the offline dot it snapshotted at mount.
      socket.onopen = () => {
        delay = 250
        resync.current()
        schedule()
        resyncSubscribers.forEach(cb => cb())
      }
      // carries a verification code worth notifying about.
      //
      // Parsed defensively for the same reason notify() is: the server only ever
      // writes json.Marshal output and the keepalive is a ping frame the browser
      // answers without surfacing it here, so a frame that is not JSON should not
      // arrive — but an unhandled throw in this handler drops the schedule() that
      // was about to resync, and a proxy that injects a text frame would do it.
      socket.onmessage = event => {
        let payload: EventEnvelope
        try { payload = JSON.parse(event.data) as EventEnvelope } catch { return }
        if (!allRealtimeEvents.includes(payload?.type)) return
        // A replayed event is dropped before it can notify or refresh: the server's delivery
        // is at-least-once by design, so recognising the repeat is the client's job.
        if (isDuplicateEvent(payload, Date.now())) return
        if (mailFeedEvents.includes(payload?.type)) {
          schedule()
        }
        events.current(payload)
        subscribers.forEach(subscriber => subscriber(payload))
      }
      socket.onclose = () => { if (!stopped) { timer = window.setTimeout(connect, delay); delay = Math.min(delay * 2, 10000) } }
    }
    connect()
    return () => { stopped = true; clearTimeout(timer); clearTimeout(coalesce); socket?.close() }
  }, [])
}
