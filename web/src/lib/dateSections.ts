// The list's day headers, as the Mac draws them (PersonalMailDateSection): 今天,
// 昨天, a weekday within the last week, then the month, with the year once it is
// not the current one. The feed is newest first, so each bucket appears once and
// grouping consecutive entries is enough.

const weekdays = ['星期日', '星期一', '星期二', '星期三', '星期四', '星期五', '星期六']

function startOfDay(value: Date) {
  return new Date(value.getFullYear(), value.getMonth(), value.getDate()).getTime()
}

export function dateBucket(timestamp: number, now = new Date()): { key: string; title: string } {
  const date = new Date(timestamp)
  const days = Math.round((startOfDay(now) - startOfDay(date)) / 86_400_000)
  if (days <= 0) return { key: 'today', title: '今天' }
  if (days === 1) return { key: 'yesterday', title: '昨天' }
  if (days < 7) return { key: `day-${startOfDay(date)}`, title: weekdays[date.getDay()] }
  const month = `${date.getMonth() + 1} 月`
  const title = date.getFullYear() === now.getFullYear() ? month : `${date.getFullYear()} 年 ${month}`
  return { key: `month-${date.getFullYear()}-${date.getMonth()}`, title }
}

export type DateSection<T> = { key: string; title: string; items: T[] }

export function dateSections<T>(items: T[], timeOf: (item: T) => number, now = new Date()): DateSection<T>[] {
  const sections: DateSection<T>[] = []
  for (const item of items) {
    const bucket = dateBucket(timeOf(item), now)
    const last = sections[sections.length - 1]
    if (last && last.key === bucket.key) last.items.push(item)
    else sections.push({ ...bucket, items: [item] })
  }
  return sections
}
