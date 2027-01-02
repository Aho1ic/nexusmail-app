import { useRef } from 'react'
import { Copy } from 'lucide-react'
import { copyText } from '../lib/notifications'

interface OtpChipProps {
  code: string
  onNotice?: (message: string) => void
  compact?: boolean
}

export function OtpChip({ code, onNotice, compact = false }: OtpChipProps) {
  const shown = useRef<HTMLSpanElement>(null)
  if (!code) return null

  async function handleCopy(e: React.MouseEvent) {
    e.stopPropagation()
    const copied = await copyText(code)
    const notice = copied ? `已复制验证码 ${code}` : selectText(shown.current) ? `复制失败，验证码为 ${code}，已在页面上选中` : `复制失败，验证码为 ${code}`
    onNotice?.(notice)
  }

  if (compact) {
    return (
      <button
        type="button"
        onClick={handleCopy}
        className="inline-flex items-center gap-1.5 rounded-md border border-pine/20 bg-sage/60 px-2 py-0.5 font-mono text-xs font-bold tracking-[.15em] text-pine transition hover:bg-sage hover:text-ink active:scale-95"
        aria-label={`复制验证码 ${code}`}
      >
        <span ref={shown} className="select-text">{code}</span>
        <Copy size={12} className="opacity-70" />
      </button>
    )
  }

  return (
    <button
      type="button"
      onClick={handleCopy}
      className="card-lift mt-6 flex items-center gap-3 rounded-card bg-sage/60 px-4 py-3 text-left hover:bg-sage"
      aria-label={`复制验证码 ${code}`}
    >
      <span className="grid h-9 w-9 place-items-center rounded-2xl bg-white/70 text-pine">
        <Copy size={16} />
      </span>
      <span>
        <span ref={shown} className="block select-text font-mono text-lg font-bold tracking-[.18em] text-pine">
          {code}
        </span>
        <span className="text-[11px] text-pine/55">检测到验证码，点击复制</span>
      </span>
    </button>
  )
}

// selectText marks the code when the browser would not copy it, so the copy key does. The notice alone was gone again
// before anyone could type the code from it.
function selectText(element: HTMLElement | null) {
  const selection = window.getSelection()
  if (!element || !selection) return false
  const range = document.createRange()
  range.selectNodeContents(element)
  selection.removeAllRanges()
  selection.addRange(range)
  return selection.toString() !== ''
}
