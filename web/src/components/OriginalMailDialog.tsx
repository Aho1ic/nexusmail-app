import { useEffect, useMemo, useState } from 'react'
import { Copy, Download, LoaderCircle, X } from 'lucide-react'
import { api, APIError } from '../lib/api'
import { messageOf } from '../lib/format'
import { downloadBlob } from '../lib/messageActions'
import { copyText } from '../lib/notifications'
import { withoutUnseen } from '../lib/recipients'
import type { Message } from '../types'
import { Dialog } from './shared'

// A browser grows slow over megabytes of text, and nobody reads that far.
const mostShown = 256 * 1024

// The message as the provider sent it. It is shown as text and never as a page.
export function OriginalMailDialog({ message, onClose, onNotice }: { message: Message; onClose: () => void; onNotice: (text: string) => void }) {
  const [source, setSource] = useState<{ file: Blob; text: string } | null>(null)
  const [problem, setProblem] = useState('')
  const [whole, setWhole] = useState(false)
  useEffect(() => {
    let live = true
    void (async () => {
      try {
        const file = await api.messageSource(message.id)
        const text = await file.text()
        if (live) setSource({ file, text })
      } catch (err) {
        if (!live) return
        setProblem(err instanceof APIError && err.status === 404 ? '邮箱里已经没有这封信。' : err instanceof APIError && err.status === 503 ? '暂时连不上邮箱，过一会儿再试。' : messageOf(err))
      }
    })()
    return () => { live = false }
  }, [message.id])
  const chosen = useMemo(() => {
    if (!source || whole) return source?.text ?? ''
    const end = /\r?\n\r?\n/.exec(source.text)
    return end ? source.text.slice(0, end.index) : source.text
  }, [source, whole])
  const name = `${withoutUnseen(message.subject).replace(/[\\/:*?"<>|\s]+/g, ' ').trim().slice(0, 80) || '邮件'}.eml`
  async function copy() { onNotice(await copyText(chosen) ? `已拷贝${whole ? '全文' : '信头'}` : '没能拷贝，可以存成文件') }
  const action = 'flex h-9 items-center gap-1.5 rounded-full px-4 text-xs font-semibold transition disabled:opacity-40'
  return <Dialog label="原始邮件" onClose={onClose} className="flex max-h-[min(88vh,760px)] w-[min(94vw,760px)] flex-col overflow-hidden rounded-panel bg-white shadow-glass-high outline-none">
    <header className="flex shrink-0 items-center gap-3 px-6 pb-4 pt-5">
      <h2 className="min-w-0 flex-1 truncate font-serif text-2xl">原始邮件</h2>
      <div role="radiogroup" aria-label="显示" className="relative flex shrink-0 rounded-full bg-black/[.06] p-[3px] text-xs font-semibold">
        <span aria-hidden="true" className={`absolute inset-y-[3px] left-[3px] w-14 rounded-full bg-white shadow-lift-1 transition-transform ${whole ? 'translate-x-14' : ''}`} />
        {[false, true].map(value => <button key={String(value)} type="button" role="radio" aria-checked={whole === value} onClick={() => setWhole(value)} className={`relative h-7 w-14 ${whole === value ? 'text-ink' : 'text-black/45'}`}>{value ? '全文' : '信头'}</button>)}
      </div>
      <button type="button" onClick={onClose} aria-label="关闭" className="grid h-8 w-8 shrink-0 place-items-center text-black/40 hover:text-black/75"><X size={17} /></button>
    </header>
    <div className="mx-5 min-h-[200px] flex-1 overflow-auto rounded-card bg-paper">
      {problem ? <p role="alert" className="p-6 text-sm text-black/55">没能取到原始邮件：{problem}</p>
        : !source ? <p className="flex h-full min-h-[200px] items-center justify-center gap-2 text-sm text-black/40"><LoaderCircle size={17} className="animate-spin" />正在取原件…</p>
          : <pre data-testid="source" className="whitespace-pre-wrap break-all p-4 font-mono text-xs leading-[1.75] text-black/75">{chosen.slice(0, mostShown)}</pre>}
    </div>
    <footer className="flex shrink-0 items-center justify-end gap-2 px-5 py-4">
      {chosen.length > mostShown && <span className="min-w-0 flex-1 truncate pl-2 text-xs text-black/40">只显示开头 256 KB，存下来的是完整原件。</span>}
      <button type="button" disabled={!source} onClick={() => void copy()} className={`${action} border border-black/10 hover:bg-paper`}><Copy size={14} />拷贝</button>
      <button type="button" disabled={!source} onClick={() => downloadBlob(name, source!.file)} className={`${action} bg-pine text-white hover:bg-[#183e2e]`}><Download size={14} />存成文件</button>
    </footer>
  </Dialog>
}
