import { useEffect, useRef, useState } from 'react'
import { Archive, FolderInput, Mail, MailOpen, Trash2 } from 'lucide-react'
import { api } from '../lib/api'
import { messageOf } from '../lib/format'
import type { Mailbox, Message } from '../types'

// The mail that is ticked in the list and what can be done with it.
export type Choice = {
  messages: Message[]
  // All that is listed is ticked, and there is more that is not listed yet.
  isAll: boolean
  hasMore: boolean
  canArchive: boolean
  canTrash: boolean
  currentMailboxID: number | null
  onAll: () => void
  onNone: () => void
  onArchive: () => void
  onMove: (mailbox: Mailbox) => void
  onRead: (read: boolean) => void
  onTrash: () => void
}

// ChoiceBar stands where the filters are while mail is ticked, as high as they are: the list below does not move.
export function ChoiceBar({ choice }: { choice: Choice }) {
  const [moving, setMoving] = useState(false)
  const bar = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (!moving) return
    const onDown = (event: MouseEvent) => { if (!bar.current?.contains(event.target as Node)) setMoving(false) }
    const onKey = (event: KeyboardEvent) => { if (event.key === 'Escape') { event.stopPropagation(); setMoving(false) } }
    document.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKey, true)
    return () => { document.removeEventListener('mousedown', onDown); document.removeEventListener('keydown', onKey, true) }
  }, [moving])
  const unread = choice.messages.some(message => !message.is_read)
  const action = 'flex h-[27px] items-center gap-1.5 rounded-full px-2.5 text-[11.5px] font-semibold transition hover:bg-sage'
  return <div ref={bar} className="relative mt-3 flex h-[24.5px] items-center">
    <div role="toolbar" aria-label="处理选中的邮件" className="flex rounded-full bg-white text-pine shadow-lift-1">
      {choice.canArchive && <button type="button" className={action} onClick={choice.onArchive}><Archive size={14} />归档</button>}
      <button type="button" className={action} aria-haspopup="menu" aria-expanded={moving} onClick={() => setMoving(value => !value)}><FolderInput size={14} />移动</button>
      <button type="button" className={action} onClick={() => choice.onRead(unread)}>{unread ? <MailOpen size={14} /> : <Mail size={14} />}{unread ? '已读' : '未读'}</button>
      {choice.canTrash && <button type="button" className={`${action} text-[#b9402a] hover:bg-red-50`} onClick={choice.onTrash}><Trash2 size={14} />删除</button>}
    </div>
    {moving && <MoveMenu choice={choice} onPick={mailbox => { setMoving(false); choice.onMove(mailbox) }} />}
  </div>
}

// A folder belongs to one account, so mail of several cannot go to one together.
function MoveMenu({ choice, onPick }: { choice: Choice; onPick: (mailbox: Mailbox) => void }) {
  const accounts = new Set(choice.messages.map(message => message.account_id))
  const accountID = accounts.size === 1 ? choice.messages[0].account_id : null
  const [folders, setFolders] = useState<Mailbox[] | null>(null)
  const [problem, setProblem] = useState('')
  useEffect(() => {
    if (accountID === null) return
    let live = true
    api.mailboxes(accountID).then(result => { if (live) setFolders(result.items) }, err => { if (live) setProblem(`读取文件夹失败：${messageOf(err)}`) })
    return () => { live = false }
  }, [accountID])
  const words = accountID === null ? `选中的信在 ${accounts.size} 个邮箱里，文件夹各是各的，请一个邮箱一个邮箱地移动。` : problem || (folders ? '' : '读取文件夹…')
  return <div role="menu" aria-label="移动到" className="menu-pop absolute left-0 top-full z-30 mt-2 max-h-72 w-60 overflow-y-auto !bg-white">
    {words ? <p className="px-4 py-3 text-xs leading-5 text-black/50">{words}</p>
      : folders!.filter(box => box.id !== choice.currentMailboxID).map(box => <button key={box.id} type="button" role="menuitem" className="menu-item" onClick={() => onPick(box)}><span className="truncate">{box.display_name || box.remote_name}</span></button>)}
  </div>
}

// What the reading pane says meanwhile.
export function ChoiceSummary({ messages, accountName }: { messages: Message[]; accountName: (id: number) => string }) {
  const counts = new Map<number, number>()
  for (const message of messages) counts.set(message.account_id, (counts.get(message.account_id) ?? 0) + 1)
  return <div className="m-auto p-8 text-center">
    <p className="font-serif text-3xl">已选 {messages.length} 封</p>
    <p className="mt-2 text-[13px] text-black/40">{Array.from(counts, ([id, count]) => `${accountName(id)} ${count} 封`).join(' · ')}</p>
  </div>
}
