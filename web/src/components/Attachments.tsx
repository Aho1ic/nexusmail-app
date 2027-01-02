import { useState } from 'react'
import { Download, File, LoaderCircle, TriangleAlert } from 'lucide-react'
import { api, APIError } from '../lib/api'
import { cautionOf, disguiseOf } from '../lib/attachmentKinds'
import { formatBytes } from '../lib/format'
import { downloadBlob } from '../lib/messageActions'
import { withoutUnseen } from '../lib/recipients'
import type { Attachment } from '../types'
import { Dialog } from './shared'

// Attachments lists a message's files. One of a message at a time: the caller keys it on the message.
//
// A plain link handed the page to whatever the server answered: with the mailbox offline, a screen of JSON instead of
// the mail. The file is fetched first and saved once it is all there. It stays a link, so opening it in another tab
// works as before.
export function Attachments({ messageID, attachments }: { messageID: number; attachments: Attachment[] }) {
  const [loading, setLoading] = useState<ReadonlySet<number>>(new Set())
  const [problems, setProblems] = useState<ReadonlyMap<number, string>>(new Map())
  const [asking, setAsking] = useState<Attachment | null>(null)
  // All of them: how far it is, then what came of it.
  const [all, setAll] = useState('')
  const [busy, setBusy] = useState(false)
  const plain = attachments.filter(item => !disguiseOf(item.filename))
  const skipped = attachments.length - plain.length

  async function save(attachment: Attachment) {
    setLoading(current => new Set(current).add(attachment.id))
    setProblems(current => { const next = new Map(current); next.delete(attachment.id); return next })
    try {
      const file = await api.attachmentFile(messageID, attachment)
      downloadBlob(file.name, file)
      return true
    } catch (err) {
      setProblems(current => new Map(current).set(attachment.id, attachmentProblem(err)))
      return false
    } finally {
      setLoading(current => { const next = new Set(current); next.delete(attachment.id); return next })
    }
  }

  // One after the other, so that a slow mailbox is asked for one file at a time and what failed can be named.
  async function saveAll() {
    setBusy(true)
    let kept = 0
    for (const [index, attachment] of plain.entries()) {
      setAll(`正在下载 ${index + 1}/${plain.length}…`)
      if (await save(attachment)) kept += 1
    }
    const missing = plain.length - kept
    setAll([kept ? `存好 ${kept} 个` : '都没存成', kept && missing ? `${missing} 个没存成` : '', skipped ? `跳过 ${skipped} 个程序` : ''].filter(Boolean).join('，'))
    setBusy(false)
  }

  function press(event: React.MouseEvent, attachment: Attachment) {
    const inAnotherTab = event.metaKey || event.ctrlKey || event.shiftKey || event.altKey
    if (disguiseOf(attachment.filename)) { event.preventDefault(); setAsking(attachment); return }
    if (inAnotherTab) return
    event.preventDefault()
    if (!loading.has(attachment.id)) void save(attachment)
  }

  return <div className="mt-10 border-t border-black/5 pt-5">
    <div className="flex min-h-[30px] items-center gap-3">
      <h2 className="text-[13px] font-semibold text-black/60">附件 {attachments.length}</h2>
      <span className="flex-1" />
      {all && <span role="status" className="truncate text-xs text-black/45">{all}</span>}
      {plain.length > 1 && <button type="button" onClick={() => void saveAll()} disabled={busy} className="flex h-[30px] shrink-0 items-center gap-1.5 rounded-full bg-sage px-3.5 text-xs font-semibold text-pine transition hover:brightness-95 disabled:opacity-50">{busy ? <LoaderCircle size={14} className="animate-spin" /> : <Download size={14} />}全部存储</button>}
    </div>
    <div className="mt-3 grid gap-2 sm:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-4">{attachments.map(attachment => {
      const disguise = disguiseOf(attachment.filename)
      const caution = disguise ? null : cautionOf(attachment.filename)
      const problem = problems.get(attachment.id)
      const isLoading = loading.has(attachment.id)
      return <a key={attachment.id} href={`/api/v1/messages/${messageID}/attachments/${attachment.id}`} onClick={event => press(event, attachment)} aria-busy={isLoading}
        className={`card-lift flex items-center gap-3 rounded-card border p-3 ${disguise ? 'border-[#b9402a]/25 bg-[#fdf0ec] hover:bg-[#fbe6df]' : 'border-black/5 bg-white hover:bg-paper'}`}>
        <span className={`grid h-9 w-9 shrink-0 place-items-center rounded-xl ${disguise ? 'bg-[#f6d4ca] text-[#b9402a]' : 'bg-sage'}`}>{isLoading ? <LoaderCircle size={17} className="animate-spin" /> : disguise ? <TriangleAlert size={17} /> : <File size={17} />}</span>
        <span className="min-w-0">
          <FileName name={withoutUnseen(attachment.filename)} />
          {problem ? <span role="alert" className="block text-[10px] leading-4 text-red-600">{problem}</span>
            : disguise ? <span className="text-[11px] font-semibold text-[#b9402a]">{disguise.claims ? '其实是程序' : '是脚本'}</span>
              : caution ? <span className="text-[11px] font-semibold text-[#a3561c]">{caution}</span>
                : <span className="text-[10px] text-black/35">{formatBytes(attachment.size_bytes)}</span>}
        </span>
      </a>
    })}</div>
    {asking && <DisguiseDialog attachment={asking} onClose={() => setAsking(null)} onSave={() => { setAsking(null); void save(asking) }} />}
  </div>
}

// The end of a name says what the file is, so a long one is shortened before it.
function FileName({ name }: { name: string }) {
  const at = name.lastIndexOf('.')
  const ending = at > 0 && name.length - at <= 9 ? name.slice(at) : ''
  return <span title={name} className="flex min-w-0 text-xs font-semibold"><span className="truncate">{ending ? name.slice(0, at) : name || '未命名附件'}</span><span className="shrink-0">{ending}</span></span>
}

function DisguiseDialog({ attachment, onClose, onSave }: { attachment: Attachment; onClose: () => void; onSave: () => void }) {
  const disguise = disguiseOf(attachment.filename)!
  const title = disguise.claims ? `这是程序，不是 ${disguise.claims}` : '这是会运行的脚本'
  return <Dialog label={title} onClose={onClose} className="w-[min(92vw,420px)] rounded-panel bg-white p-7 shadow-glass-high outline-none">
    <p className="font-serif text-2xl">{title}</p>
    <p className="mt-3 break-all rounded-2xl bg-[#fdf0ec] px-4 py-3 text-[13px] font-semibold text-[#8d2f1e]">{withoutUnseen(attachment.filename)}</p>
    <p className="mt-3 text-[13px] leading-6 text-black/60">名字最后是 {disguise.ending}，打开就会运行。不确定是谁发来的，就不要存。</p>
    <div className="mt-6 flex justify-end gap-2">
      <button type="button" onClick={onSave} className="h-10 rounded-full px-4 text-xs font-semibold text-[#b9402a] transition hover:bg-red-50">仍然存储</button>
      <button type="button" onClick={onClose} className="h-10 rounded-full bg-pine px-5 text-xs font-semibold text-white transition hover:bg-[#183e2e]">不存</button>
    </div>
  </Dialog>
}

function attachmentProblem(error: unknown): string {
  if (!(error instanceof APIError)) return '没有保存：连接中断了，点一下重试'
  if (error.code === 'attachment_incomplete') return '没有保存：下载不完整，点一下重试'
  if (error.status === 404) return '没有保存：邮箱里已经没有这个附件'
  return '没有保存：暂时连不上邮箱服务器，点一下重试'
}
