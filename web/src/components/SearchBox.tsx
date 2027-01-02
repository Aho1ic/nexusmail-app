import { useEffect, useRef, useState } from 'react'
import { Calendar, Search, SlidersHorizontal, User, X } from 'lucide-react'
import { between, hasConditions, periodDays, periodLabel, periodNames, type Conditions } from '../lib/conditions'

export type Person = { label: string; email: string }

type Props = {
  query: string
  onQueryChange: (value: string) => void
  conditions: Conditions
  onConditionsChange?: (conditions: Conditions) => void
  // Who wrote the mail that is listed, offered while a sender is typed.
  people: Person[]
}

const capsule = 'flex h-7 min-w-0 shrink items-center gap-1.5 rounded-full px-2.5 text-xs font-semibold'

// SearchBox is the one field a search is typed into. What it asks for beside the words, a time and a sender, stands in
// the field as a capsule each; a press takes it out again, and so does Backspace in an empty field.
export function SearchBox({ query, onQueryChange, conditions, onConditionsChange, people }: Props) {
  const [open, setOpen] = useState(false)
  const box = useRef<HTMLDivElement>(null)
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => {
    if (!open) return
    const onDown = (event: MouseEvent) => { if (!box.current?.contains(event.target as Node)) setOpen(false) }
    const onKey = (event: KeyboardEvent) => { if (event.key === 'Escape') { event.stopPropagation(); setOpen(false); input.current?.focus() } }
    document.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKey, true)
    return () => { document.removeEventListener('mousedown', onDown); document.removeEventListener('keydown', onKey, true) }
  }, [open])
  const { period, sender } = conditions
  const change = (next: Conditions) => onConditionsChange?.(next)
  const withoutPeriod = () => { change({ sender }); input.current?.focus() }
  const withoutSender = () => { change({ period }); input.current?.focus() }
  function onKeyDown(event: React.KeyboardEvent) {
    if (event.key !== 'Backspace' || query !== '' || event.nativeEvent.isComposing) return
    if (period) change({ sender })
    else if (sender) change({})
  }
  return <div ref={box} className="relative mt-4">
    <div className="flex h-[42px] items-center gap-1.5 rounded-2xl border border-black/5 bg-white pl-3 pr-1.5 shadow-lift-1 ring-pine/20 transition focus-within:shadow-lift-2 focus-within:ring-2">
      <Search className="mr-0.5 shrink-0 text-black/30" size={16} />
      {sender && <button type="button" onClick={withoutSender} aria-label={`去掉条件：来自 ${sender.label}`} title={`来自 ${sender.label}，点一下去掉`} className={`${capsule} bg-[#dfeee3] text-[#256b50]`}><User size={13} className="shrink-0" /><span className="truncate">{sender.label}</span></button>}
      {period && <button type="button" onClick={withoutPeriod} aria-label={`去掉条件：${periodLabel(period)}`} title={`${periodLabel(period)}，点一下去掉`} className={`${capsule} bg-[#fbe8d6] text-[#a3561c]`}><Calendar size={13} className="shrink-0" /><span className="truncate">{periodLabel(period)}</span></button>}
      <input ref={input} value={query} onChange={event => onQueryChange(event.target.value)} onKeyDown={onKeyDown} className="h-full min-w-[3.5rem] flex-1 bg-transparent text-sm outline-none" placeholder={hasConditions(conditions) ? '再加个词…' : '搜索主题、发件人或正文…'} aria-label="搜索" />
      {query && <button type="button" onClick={() => onQueryChange('')} aria-label="清空搜索" className="grid h-7 w-6 shrink-0 place-items-center text-black/30 hover:text-black/60"><X size={15} /></button>}
      {onConditionsChange && <button type="button" onClick={() => setOpen(value => !value)} aria-label="按时间和发件人找" title="按时间和发件人找" aria-expanded={open} className={`grid h-[30px] w-[30px] shrink-0 place-items-center rounded-xl transition ${open || hasConditions(conditions) ? 'bg-sage text-pine' : 'text-black/40 hover:bg-sage hover:text-pine'}`}><SlidersHorizontal size={16} /></button>}
    </div>
    {open && <ConditionsPanel conditions={conditions} people={people} onChange={change} />}
  </div>
}

function ConditionsPanel({ conditions, people, onChange }: { conditions: Conditions; people: Person[]; onChange: (conditions: Conditions) => void }) {
  const { period, sender } = conditions
  const [typed, setTyped] = useState('')
  const days = period ? periodDays(period) : { from: '', to: '' }
  const wanted = typed.trim().toLowerCase()
  const found = wanted ? people.filter(person => person.label.toLowerCase().includes(wanted) || person.email.includes(wanted)).slice(0, 4) : []
  const setDays = (from: string, to: string) => onChange({ sender, period: between(from, to) })
  const heading = 'mb-2 text-[11px] font-bold text-black/40'
  const field = 'flex h-9 min-w-0 flex-1 items-center gap-2 rounded-2xl bg-black/[.04] px-3 text-xs text-black/75 focus-within:ring-2 focus-within:ring-pine/20'
  return <div role="group" aria-label="搜索条件" className="absolute -inset-x-3 top-full z-30 mt-2 rounded-card border border-black/5 bg-white p-4 shadow-glass-high">
    <p className={heading}>时间</p>
    <div className="flex flex-wrap gap-1.5">
      {periodNames.map(item => {
        const on = period?.kind === item.kind
        return <button key={item.kind} type="button" aria-pressed={on} onClick={() => onChange({ sender, period: on ? undefined : { kind: item.kind } })} className={`h-[30px] rounded-full px-3 text-xs font-semibold transition ${on ? 'bg-[#c2701f] text-white' : 'bg-black/[.05] text-black/65 hover:bg-black/[.08]'}`}>{item.label}</button>
      })}
    </div>
    <div className="mt-2 flex gap-2">
      <label className={field}><span className="shrink-0 text-black/40">从</span><input type="date" aria-label="从哪天" value={days.from} max={days.to || undefined} onChange={event => setDays(event.target.value, days.to)} className="min-w-0 flex-1 bg-transparent outline-none" /></label>
      <label className={field}><span className="shrink-0 text-black/40">到</span><input type="date" aria-label="到哪天" value={days.to} min={days.from || undefined} onChange={event => setDays(days.from, event.target.value)} className="min-w-0 flex-1 bg-transparent outline-none" /></label>
    </div>
    <p className={`${heading} mt-4`}>来自</p>
    {sender
      ? <div className={`${field} pr-1`}><User size={14} className="shrink-0 text-black/40" /><span className="min-w-0 flex-1 truncate">{sender.label === sender.value ? sender.label : `${sender.label} · ${sender.value}`}</span><button type="button" onClick={() => onChange({ period })} aria-label="不限发件人" className="grid h-7 w-7 shrink-0 place-items-center text-black/35 hover:text-black/70"><X size={14} /></button></div>
      : <form onSubmit={event => { event.preventDefault(); const value = typed.trim(); if (value) { onChange({ period, sender: { label: value, value } }); setTyped('') } }}>
        <label className={field}><User size={14} className="shrink-0 text-black/40" /><input value={typed} onChange={event => setTyped(event.target.value)} aria-label="发件人" placeholder="名字或地址" className="min-w-0 flex-1 bg-transparent outline-none placeholder:text-black/30" /></label>
        {found.length > 0 && <ul aria-label="发件人建议" className="mt-1.5">{found.map(person => <li key={person.email}><button type="button" onClick={() => { onChange({ period, sender: { label: person.label, value: person.email } }); setTyped('') }} className="flex w-full items-center gap-2 rounded-2xl px-3 py-2 text-left text-xs hover:bg-sage/60"><span className="shrink-0 font-semibold">{person.label}</span><span className="truncate text-black/40">{person.email}</span></button></li>)}</ul>}
      </form>}
  </div>
}
