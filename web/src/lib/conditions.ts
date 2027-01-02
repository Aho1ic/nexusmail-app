// What a search asks for beside its words: when the mail came and whom it is from. Both narrow the view, so they are
// part of App.viewParams and hold for the unread count and mark-all-read too.

export type Period =
  | { kind: 'today' | 'week' | 'month' | 'year' }
  // Days as <input type="date"> writes them, "" for an open end.
  | { kind: 'between'; from: string; to: string }

export type Conditions = {
  period?: Period
  // value is what the server looks for in the sender, a name or an address; label is what the capsule says.
  sender?: { label: string; value: string }
}

export const noConditions: Conditions = {}

export const periodNames: { kind: 'today' | 'week' | 'month' | 'year'; label: string }[] = [
  { kind: 'today', label: '今天' },
  { kind: 'week', label: '最近 7 天' },
  { kind: 'month', label: '最近 30 天' },
  { kind: 'year', label: '今年' },
]

export function hasConditions(conditions: Conditions) {
  return Boolean(conditions.period || conditions.sender)
}

// Whole days of this browser's clock, so that the same words mean the same view all day long.
export function periodDays(period: Period, now = new Date()): { from: string; to: string } {
  if (period.kind === 'between') return { from: period.from, to: period.to }
  const back = { today: 0, week: 6, month: 29, year: 0 }[period.kind]
  const from = period.kind === 'year' ? new Date(now.getFullYear(), 0, 1) : new Date(now.getFullYear(), now.getMonth(), now.getDate() - back)
  return { from: dayOf(from), to: dayOf(now) }
}

export function periodBounds(period: Period, now = new Date()): { since?: number; until?: number } {
  const { from, to } = periodDays(period, now)
  const since = startOf(from)
  // A named period has no end: mail that comes in meanwhile belongs to it.
  const end = period.kind === 'between' ? startOf(to) : undefined
  return { ...(since !== undefined && { since: Math.max(since, 1) }), ...(end !== undefined && { until: nextDay(end) - 1 }) }
}

export function periodLabel(period: Period, now = new Date()) {
  if (period.kind !== 'between') return periodNames.find(item => item.kind === period.kind)!.label
  const from = shortDay(period.from, now), to = shortDay(period.to, now)
  if (from && to) return from === to ? from : `${from} – ${to}`
  return from ? `${from} 起` : `${to} 前`
}

// between makes the period two typed days mean, or none when both are empty. Days the wrong way round are turned.
export function between(from: string, to: string): Period | undefined {
  if (!from && !to) return undefined
  return from && to && from > to ? { kind: 'between', from: to, to: from } : { kind: 'between', from, to }
}

export function applyConditions(params: URLSearchParams, conditions: Conditions, now = new Date()) {
  if (conditions.period) {
    const { since, until } = periodBounds(conditions.period, now)
    if (since !== undefined) params.set('since', String(since))
    if (until !== undefined) params.set('until', String(until))
  }
  if (conditions.sender) params.set('sender', conditions.sender.value)
}

function dayOf(date: Date) {
  return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`
}

function startOf(day: string): number | undefined {
  const parts = /^(\d{4,6})-(\d{2})-(\d{2})$/.exec(day)
  return parts ? new Date(Number(parts[1]), Number(parts[2]) - 1, Number(parts[3])).getTime() : undefined
}

// Not 24 hours on: a day on which the clocks change has 23 or 25.
function nextDay(start: number) {
  const date = new Date(start)
  return new Date(date.getFullYear(), date.getMonth(), date.getDate() + 1).getTime()
}

function shortDay(day: string, now: Date) {
  const start = startOf(day)
  if (start === undefined) return ''
  const date = new Date(start)
  const short = `${date.getMonth() + 1}/${date.getDate()}`
  return date.getFullYear() === now.getFullYear() ? short : `${date.getFullYear()}/${short}`
}
