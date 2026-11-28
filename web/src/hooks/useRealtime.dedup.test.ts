import { beforeEach, describe, expect, it } from 'vitest'
import { isDuplicateEvent, resetEventDedup } from './useRealtime'
import type { EventEnvelope } from '../types'

// The gateway's delivery is at-least-once: the durable event row is written inside the
// accepting transaction and marked delivered only after the publish, so a process that dies in
// between leaves the row for the outbox worker to replay. These cases pin the client half of
// that contract — the server cannot tell whether its first publish arrived, so recognising the
// repeat has to happen here. Without it the user gets a second "收到新邮件" for one message.

const received = (mailboxId: number, messageId: number): EventEnvelope => ({
  type: 'TEMP_MAIL_RECEIVED',
  sequence: 1,
  occurred_at: 1,
  data: { mailbox_id: mailboxId, message_id: messageId },
})

describe('realtime duplicate suppression', () => {
  beforeEach(() => { resetEventDedup() })

  it('treats the same message delivered twice as a duplicate', () => {
    expect(isDuplicateEvent(received(7, 42), 1000)).toBe(false)
    expect(isDuplicateEvent(received(7, 42), 1000)).toBe(true)
  })

  it('keeps different messages of the same mailbox distinct', () => {
    expect(isDuplicateEvent(received(7, 42), 1000)).toBe(false)
    expect(isDuplicateEvent(received(7, 43), 1000)).toBe(false)
  })

  it('keeps the same message number under different mailboxes distinct', () => {
    // Message ids are per mailbox, so the same number under two mailboxes is two facts.
    expect(isDuplicateEvent(received(7, 42), 1000)).toBe(false)
    expect(isDuplicateEvent(received(8, 42), 1000)).toBe(false)
  })

  it('stops suppressing once the window has passed', () => {
    expect(isDuplicateEvent(received(7, 42), 1000)).toBe(false)
    // Outside the window the same identity is a new fact again, so a genuinely reused
    // identifier after the window is never swallowed.
    expect(isDuplicateEvent(received(7, 42), 1000 + 120_001)).toBe(false)
  })

  it('does not deduplicate an event that carries no mailbox identity', () => {
    const noIds: EventEnvelope = { type: 'ACCOUNT_STATUS', sequence: 3, occurred_at: 1, data: { status: 'connected' } }
    // Dropping these would risk discarding a real state change; handling them twice is cheap.
    expect(isDuplicateEvent(noIds, 1000)).toBe(false)
    expect(isDuplicateEvent(noIds, 1000)).toBe(false)
  })

  it('deduplicates a mailbox-level event without a message id', () => {
    const boxOnly: EventEnvelope = { type: 'TEMP_MAILBOX_UPDATED', sequence: 4, occurred_at: 1, data: { mailbox_id: 9 } }
    expect(isDuplicateEvent(boxOnly, 1000)).toBe(false)
    // A replay carries a new sequence but the same fact: same change, same occurred_at.
    expect(isDuplicateEvent({ ...boxOnly, sequence: 5 }, 1000)).toBe(true)
  })

  // A mailbox-level key without the change collapsed every update of one mailbox inside
  // the window into the first: an "expired" a minute after an "updated" was dropped as
  // its duplicate, and the card kept counting down on a mailbox the server had removed.
  it('keeps different changes to one mailbox distinct', () => {
    const updated: EventEnvelope = { type: 'TEMP_MAILBOX_UPDATED', sequence: 1, occurred_at: 1, data: { mailbox_id: 9, change: 'updated' } }
    const expired: EventEnvelope = { type: 'TEMP_MAILBOX_UPDATED', sequence: 2, occurred_at: 2, data: { mailbox_id: 9, change: 'expired' } }
    expect(isDuplicateEvent(updated, 1_000)).toBe(false)
    expect(isDuplicateEvent(expired, 61_000)).toBe(false)
  })

  it('keeps the same kind of change at two moments distinct', () => {
    // Two extensions a minute apart are two facts, not a replay of one.
    const first: EventEnvelope = { type: 'TEMP_MAILBOX_UPDATED', sequence: 1, occurred_at: 1_000, data: { mailbox_id: 9, change: 'extended', expires_at: 2_000 } }
    const second: EventEnvelope = { type: 'TEMP_MAILBOX_UPDATED', sequence: 2, occurred_at: 61_000, data: { mailbox_id: 9, change: 'extended', expires_at: 3_000 } }
    expect(isDuplicateEvent(first, 1_000)).toBe(false)
    expect(isDuplicateEvent(second, 61_000)).toBe(false)
    expect(isDuplicateEvent({ ...second, sequence: 7 }, 62_000)).toBe(true)
  })

  it('keeps successive reconcile passes over one folder distinct', () => {
    // The IMAP reconciler announces each pass on a folder with a mailbox id and no message id.
    const pass = (occurredAt: number): EventEnvelope => ({ type: 'MESSAGE_UPDATED', sequence: occurredAt, occurred_at: occurredAt, data: { bulk: true, mailbox_id: 4, removed: 1 } })
    expect(isDuplicateEvent(pass(1_000), 1_000)).toBe(false)
    expect(isDuplicateEvent(pass(31_000), 31_000)).toBe(false)
  })
})