import { X } from 'lucide-react'

// A page that takes the place of the settings inside their panel, which keeps its size.
export function SettingsPage({ title, onBack, children, footer }: { title: string; onBack: () => void; children: React.ReactNode; footer: React.ReactNode }) {
  return <>
    <header className="flex shrink-0 items-center justify-between border-b border-black/5 px-7 py-6"><div><p className="text-[10px] font-bold tracking-[.2em] text-pine/40">设置</p><h2 className="font-serif text-3xl">{title}</h2></div><button type="button" onClick={onBack} className="icon-button" aria-label="返回设置"><X size={19} /></button></header>
    <div className="flex-1 overflow-y-auto px-7 py-4">{children}</div>
    <footer className="flex shrink-0 items-center justify-between gap-3 border-t border-black/5 px-7 py-5">{footer}</footer>
  </>
}

export function BackButton({ onClick, disabled }: { onClick: () => void; disabled?: boolean }) {
  return <button type="button" onClick={onClick} disabled={disabled} className="text-xs font-semibold text-black/50 hover:text-black/80 disabled:opacity-40">取消</button>
}

// One fact on one line.
export function FactLine({ name, children, tone = 'plain' }: { name: string; children: React.ReactNode; tone?: 'plain' | 'added' | 'kept' | 'todo' }) {
  return <li className={`flex h-9 items-center justify-between gap-3 rounded-full px-4 text-[13px] ${tone === 'todo' ? 'bg-amber-50' : 'bg-paper'}`}>
    <span className={`min-w-0 truncate font-semibold ${tone === 'kept' ? 'text-black/50' : ''}`}>{name}</span>
    <span className={`flex shrink-0 items-center gap-1 text-xs ${tone === 'added' ? 'font-semibold text-emerald-700' : tone === 'todo' ? 'text-amber-800' : 'text-black/45'}`}>{children}</span>
  </li>
}

export function Caution({ children }: { children: React.ReactNode }) {
  return <p className="mt-4 rounded-2xl bg-amber-50 px-4 py-2 text-xs leading-5 text-amber-800">{children}</p>
}
