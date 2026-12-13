import { describe, expect, it } from 'vitest'
import { dateBucket, dateSections } from './dateSections'

describe('list day headers', () => {
  const now = new Date(2026, 10, 26, 15, 0) // Thursday 26 Nov 2026
  const at = (y: number, m: number, d: number, h = 9) => new Date(y, m, d, h).getTime()

  it('names today, yesterday, the last week by weekday, then months', () => {
    expect(dateBucket(at(2026, 10, 26, 1), now).title).toBe('今天')
    expect(dateBucket(at(2026, 10, 25, 23), now).title).toBe('昨天')
    expect(dateBucket(at(2026, 10, 23), now).title).toBe('星期一')
    expect(dateBucket(at(2026, 10, 2), now).title).toBe('11 月')
    expect(dateBucket(at(2025, 11, 30), now).title).toBe('2025 年 12 月')
  })

  it('groups consecutive entries and keeps their order', () => {
    const items = [at(2026, 10, 26), at(2026, 10, 26, 2), at(2026, 10, 25), at(2026, 9, 1)]
    const sections = dateSections(items, value => value, now)
    expect(sections.map(section => [section.title, section.items.length])).toEqual([['今天', 2], ['昨天', 1], ['10 月', 1]])
  })
})
