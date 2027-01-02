import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { useState } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import { SearchBox } from './components/SearchBox'
import { applyConditions, between, periodBounds, periodLabel, type Conditions } from './lib/conditions'

afterEach(cleanup)
const now = new Date(2027, 0, 2, 14, 20)
const at = (...parts: [number, number, number]) => new Date(...parts).getTime()

describe('the time of a search', () => {
  it('counts whole days, today among them', () => {
    expect(periodBounds({ kind: 'today' }, now)).toEqual({ since: at(2027, 0, 2) })
    expect(periodBounds({ kind: 'week' }, now)).toEqual({ since: at(2026, 11, 27) })
    expect(periodBounds({ kind: 'month' }, now)).toEqual({ since: at(2026, 11, 4) })
    expect(periodBounds({ kind: 'year' }, now)).toEqual({ since: at(2027, 0, 1) })
  })

  it('takes the last day in to its end, and either end may be open', () => {
    expect(periodBounds(between('2026-12-03', '2026-12-05')!, now)).toEqual({ since: at(2026, 11, 3), until: at(2026, 11, 6) - 1 })
    expect(periodBounds(between('', '2026-12-05')!, now)).toEqual({ until: at(2026, 11, 6) - 1 })
    expect(between('2026-12-05', '2026-12-03')).toEqual({ kind: 'between', from: '2026-12-03', to: '2026-12-05' })
    expect(between('', '')).toBeUndefined()
  })

  it('says it in a few letters', () => {
    expect(periodLabel({ kind: 'month' }, now)).toBe('最近 30 天')
    expect(periodLabel(between('2026-12-03', '2027-01-01')!, now)).toBe('2026/12/3 – 1/1')
    expect(periodLabel(between('2027-01-01', '2027-01-01')!, now)).toBe('1/1')
    expect(periodLabel(between('2027-01-01', '')!, now)).toBe('1/1 起')
    expect(periodLabel(between('', '2027-01-01')!, now)).toBe('1/1 前')
  })

  it('goes into the request, and leaves no trace without one', () => {
    const params = new URLSearchParams('folder=inbox')
    applyConditions(params, {}, now)
    expect(params.toString()).toBe('folder=inbox')
    applyConditions(params, { period: { kind: 'today' }, sender: { label: '周敏', value: 'zhou@example.com' } }, now)
    expect(Object.fromEntries(params)).toEqual({ folder: 'inbox', since: String(at(2027, 0, 2)), sender: 'zhou@example.com' })
  })
})

describe('SearchBox', () => {
  let conditions: Conditions
  function Box() {
    const [query, setQuery] = useState('')
    const [value, setValue] = useState<Conditions>({})
    conditions = value
    return <SearchBox query={query} onQueryChange={setQuery} conditions={value} onConditionsChange={setValue} people={[{ label: '周敏', email: 'zhou@example.com' }, { label: '林工', email: 'lin@example.com' }]} />
  }
  const capsule = (name: string) => screen.queryByRole('button', { name: `去掉条件：${name}` })

  it('puts a time and a sender into the field and takes them out again', () => {
    render(<Box />)
    fireEvent.click(screen.getByRole('button', { name: '按时间和发件人找' }))
    fireEvent.click(screen.getByRole('button', { name: '最近 30 天' }))
    fireEvent.change(screen.getByRole('textbox', { name: '发件人' }), { target: { value: '周' } })
    expect(screen.queryByText('林工')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /周敏/ }))
    expect(conditions).toEqual({ period: { kind: 'month' }, sender: { label: '周敏', value: 'zhou@example.com' } })
    // Backspace in an empty field takes the last one.
    const field = screen.getByRole('textbox', { name: '搜索' })
    fireEvent.change(field, { target: { value: '报' } })
    fireEvent.keyDown(field, { key: 'Backspace' })
    expect(capsule('最近 30 天')).toBeInTheDocument()
    fireEvent.change(field, { target: { value: '' } })
    fireEvent.keyDown(field, { key: 'Backspace' })
    expect(capsule('最近 30 天')).not.toBeInTheDocument()
    fireEvent.click(capsule('来自 周敏')!)
    expect(conditions).toEqual({ period: undefined })
  })

  it('takes a name nobody listed has, and days of its own', () => {
    render(<Box />)
    fireEvent.click(screen.getByRole('button', { name: '按时间和发件人找' }))
    const sender = screen.getByRole('textbox', { name: '发件人' })
    fireEvent.change(sender, { target: { value: ' kefang.com ' } })
    fireEvent.submit(sender.closest('form')!)
    expect(conditions.sender).toEqual({ label: 'kefang.com', value: 'kefang.com' })
    fireEvent.change(screen.getByLabelText('从哪天'), { target: { value: '2026-12-03' } })
    expect(conditions.period).toEqual({ kind: 'between', from: '2026-12-03', to: '' })
    fireEvent.change(screen.getByLabelText('从哪天'), { target: { value: '' } })
    expect(conditions.period).toBeUndefined()
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('group', { name: '搜索条件' })).not.toBeInTheDocument()
  })
})
