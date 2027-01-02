import { undoTime, type Departure } from '../hooks/useDepartures'

// The one capsule at the bottom of the page: what was done, the time left in a ring, and the way back.
export function UndoCapsule({ departure, onUndo }: { departure: Departure; onUndo: () => void }) {
  return <div key={departure.key} role="status" className="fixed bottom-6 left-1/2 z-50 flex h-[46px] max-w-[calc(100vw-2rem)] -translate-x-1/2 items-center gap-3 whitespace-nowrap rounded-full bg-pine pl-3.5 pr-1.5 text-[13px] font-semibold text-white shadow-lift-4">
    <svg width="18" height="18" viewBox="0 0 18 18" aria-hidden="true" className="shrink-0 -rotate-90">
      <circle cx="9" cy="9" r="7" fill="none" stroke="currentColor" strokeWidth="2.4" className="opacity-25" />
      <circle cx="9" cy="9" r="7" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" pathLength={1} strokeDasharray={1} className="undo-ring" style={{ animationDuration: `${undoTime}ms` }} />
    </svg>
    <span className="min-w-0 truncate">{departure.said}</span>
    <button type="button" onClick={onUndo} title="撤销（⌘Z 或 Ctrl+Z）" className="h-[34px] shrink-0 rounded-full bg-white/15 px-4 font-bold transition hover:bg-white/25">撤销</button>
  </div>
}
