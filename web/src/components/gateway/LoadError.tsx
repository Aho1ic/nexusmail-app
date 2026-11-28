import { AlertCircle, RotateCw } from 'lucide-react'

// LoadError is what a gateway view shows when its data could not be loaded. Every
// load used to swallow its failure, so an unreachable server looked exactly like an
// empty mailbox, domain pool or policy list — the one state that tells the user
// nothing is wrong. The retry is part of it because the next step is always "try
// again", and a reload of the whole page loses the other tabs' state.
export function LoadError({ message, onRetry, className = '' }: { message: string; onRetry?: () => void; className?: string }) {
  return (
    <div role="alert" className={`flex items-center justify-between gap-3 rounded-card border border-coral/30 bg-coral/10 p-3 text-xs text-coral ${className}`}>
      <span className="flex min-w-0 items-center gap-2">
        <AlertCircle size={14} className="shrink-0" />
        <span className="break-words">加载失败：{message}</span>
      </span>
      {onRetry && (
        <button
          type="button"
          onClick={onRetry}
          className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-white px-2.5 py-1 font-semibold text-ink shadow-sm transition hover:bg-paper"
        >
          <RotateCw size={12} />
          <span>重试</span>
        </button>
      )}
    </div>
  )
}
