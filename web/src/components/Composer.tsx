import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { FileText, LoaderCircle, Paperclip, Send, TriangleAlert, X } from 'lucide-react'
import { APIError, api, isAuthenticated } from '../lib/api'
import { Dialog } from './shared'
import { decodeAddressList, formatBytes, isAddress, messageOf, splitEmails } from '../lib/format'
import { bodyWith, composePrefill, type ComposeMode } from '../lib/compose'
import { holdCompose, type FileItem, type HeldCompose } from '../lib/heldCompose'
import { spokenFile } from '../lib/missingFile'
import type { Account, Attachment, Draft, DraftAttachment, DraftInput, Message } from '../types'

type Props = {
  accounts: Account[]
  replyTo: Message | null
  // How replyTo is answered; a plain reply when absent.
  mode?: ComposeMode
  // The files a forward takes along (forwardedFiles).
  sourceAttachments?: Attachment[]
  // account id (as string) -> signature text, kept in the browser's preferences.
  signatures?: Record<string, string>
  initialDraft: Draft | null
  // What was on the composer when the session ended under it.
  restored?: HeldCompose | null
  onClose: () => void
  onSent: () => void
}

export function Composer({ accounts, replyTo, mode = 'reply', sourceAttachments = [], signatures = {}, initialDraft: openedDraft, restored = null, onClose, onSent }: Props) {
  const initialDraft = restored ? restored.draft : openedDraft
  const [draft, setDraft] = useState<Draft | null>(initialDraft)
  // A reply belongs to the account the original arrived on. Reading only initialDraft
  // left every reply on accounts[0], so a user with more than one mailbox answered
  // mail delivered to B from A's address — the recipient sees a reply from an address
  // they never wrote to, and the thread splits at the provider. The reply's account is
  // only honoured while it still exists: a message stays open after its account is
  // deleted unless it was the selected one, and an id the option list no longer
  // carries would blank the picker while leaving send enabled.
  const ownAccount = replyTo && accounts.some(account => account.id === replyTo.account_id) ? replyTo.account_id : accounts[0]?.id
  const [accountID, setAccountID] = useState(restored?.accountID ?? initialDraft?.account_id ?? ownAccount ?? 0)
  // Opened before the accounts were there: without this the picker shows the first of them while nothing can be saved.
  useEffect(() => { if (!accountID && ownAccount) setAccountID(ownAccount) }, [accountID, ownAccount])
  // Computed once: the prefill is the starting text, not something that follows
  // later edits to the account picker.
  const [prefill] = useState(() => {
    if (restored || initialDraft || !replyTo) return null
    const own = accounts.map(account => account.email)
    return composePrefill(mode, replyTo, own, signatures[String(accountID)])
  })
  const [to, setTo] = useState(restored ? restored.to : initialDraft ? decodeAddressList(initialDraft.to).join(', ') : prefill?.to.join(', ') ?? '')
  const [cc, setCC] = useState(restored ? restored.cc : initialDraft ? decodeAddressList(initialDraft.cc).join(', ') : prefill?.cc.join(', ') ?? '')
  const [bcc, setBCC] = useState(restored ? restored.bcc : initialDraft ? decodeAddressList(initialDraft.bcc).join(', ') : '')
  const [subject, setSubject] = useState(restored?.subject ?? initialDraft?.subject ?? prefill?.subject ?? '')
  const [body, setBody] = useState(restored?.body ?? initialDraft?.body_text ?? prefill?.body ?? bodyWith(signatures[String(accountID)]))
  const sourceMessageID = restored ? restored.sourceMessageID : initialDraft ? undefined : prefill?.sourceMessageID
  // A fresh compose opens with the signature already in the body. That text is not
  // the user's work, so it must not count as content: an untouched composer still
  // saves nothing.
  const blankBody = useRef(restored || initialDraft || prefill ? '' : bodyWith(signatures[String(accountID)]).trim())
  // A forward carries the original's files. They are copied into the draft by the
  // first save, the moment a draft exists to hold them.
  const forwarded = useMemo(() => (mode === 'forward' && replyTo && !initialDraft ? sourceAttachments : []), [mode, replyTo, initialDraft, sourceAttachments])
  const nextKey = useRef(Math.max(0, ...(restored?.files.map(item => item.key) ?? [])))
  const newKey = () => ++nextKey.current
  // The list is mirrored in a ref: send reads what the uploads have settled, not what the last render held.
  const filesRef = useRef<FileItem[]>([])
  const [files, setFiles] = useState<FileItem[]>(() => {
    filesRef.current = restored ? restored.files : forwarded.map(source => ({ key: newKey(), name: source.filename, size: source.size_bytes, origin: 'forward', state: 'pending', source }))
    return filesRef.current
  })
  const putFiles = useCallback((next: FileItem[]) => { filesRef.current = next; setFiles(next) }, [])
  const changeFile = useCallback((key: number, patch: Partial<FileItem>) => putFiles(filesRef.current.map(item => item.key === key ? { ...item, ...patch } : item)), [putFiles])
  const dropFile = useCallback((key: number) => putFiles(filesRef.current.filter(item => item.key !== key)), [putFiles])
  // Forwarded files that could not be copied, offered to the person before the send goes without them.
  const [missing, setMissing] = useState<string[] | null>(null)
  // The words that speak of a file while the mail has none: the send asks once.
  const [spoken, setSpoken] = useState<string | null>(null)
  const picker = useRef<HTMLInputElement>(null)
  const [busy, setBusy] = useState(false)
  // A draft imported without its attachments or full body is shown, not edited:
  // saving it would replace the provider's copy with a text-only one (2026-12-01 R02).
  const readOnly = Boolean(initialDraft?.remote_incomplete)
  // Uploads still running. Send waits for them, so a slow upload cannot be overtaken
  // by the worker claiming the draft without the file (2026-12-01 R13).
  const uploads = useRef(new Set<Promise<void>>())
  const [uploading, setUploading] = useState(0)
  const [status, setStatus] = useState(restored ? '登录过期时这封信还没有存好或发出，已为你留着' : initialDraft?.status === 'unknown' ? '上次发送没有等到服务器回答，对方可能已经收到；再发一次可能重复' : '尚未保存')
  // Why the text could not be stored when the person closed the window: the window stays and asks.
  const [unstored, setUnstored] = useState<string | null>(null)
  // Counts the saves that failed for a reason that may pass, each of which is tried again.
  const [failures, setFailures] = useState(0)
  const timer = useRef<number | undefined>(undefined)
  const retryTimer = useRef<number | undefined>(undefined)
  // Set by the first edit of the user's: a reply's prefilled fields are not their work,
  // and closing an untouched reply must not park a draft.
  const touched = useRef(Boolean(restored))
  // The input the server last said it has.
  const storedInput = useRef<DraftInput | null>(null)
  // What the server was asked to store since it last answered. A save whose answer is lost on the way leaves the server
  // with any of these, not just the last: that one may never have got there.
  const asked = useRef(new Set<DraftInput>())
  // The draft is mirrored in a ref because three callers persist it — the autosave
  // timer, send and attach — and each has to see what the others already created.
  // Reading the state variable instead captured whatever value existed when the
  // closure was made: two edits two seconds apart both ran with draft === null and
  // each POSTed a new draft, so the second one silently orphaned the first.
  const draftRef = useRef<Draft | null>(initialDraft)
  const latest = useRef<DraftInput | null>(null)
  // Saves are chained rather than fired independently: a create that is still in
  // flight has not returned an id yet, so a concurrent save has nothing to update
  // and would create a second draft.
  const saving = useRef<Promise<unknown>>(Promise.resolve())
  const input: DraftInput = useMemo(() => ({ account_id: accountID, ...(sourceMessageID ? { source_message_id: sourceMessageID } : {}), to: splitEmails(to), cc: splitEmails(cc), bcc: splitEmails(bcc), subject, body_text: body }), [accountID, sourceMessageID, to, cc, bcc, subject, body])
  latest.current = input
  // From an edit until the server has answered for it, not until the save starts: a save under way may still fail, and
  // whoever closes the window meanwhile would lose what was typed.
  const unsaved = useCallback(() => touched.current && storedInput.current !== latest.current, [])
  const shown = useRef<Omit<HeldCompose, 'draft' | 'files'> | null>(null)
  shown.current = { accountID, to, cc, bcc, subject, body, replyTo, mode, sourceMessageID }
  // Left out of the stored draft (storable), and said so.
  const unfinished = [...input.to, ...input.cc, ...input.bcc].filter(value => !isAddress(value))

  // Four paths adopt a stored draft — create, update, the conflict re-read and the
  // retry after it — and each has to move the ref and the state together. The ref is
  // what the next save reads; the state is what disables the account picker.
  // The picker also follows the stored draft: the server keeps the account a draft
  // was created on, and sending goes out from it, so the picker must show that one
  // even if it was changed while the create was in flight (2026-12-18 R04).
  const remember = useCallback((saved: Draft) => { asked.current.clear(); draftRef.current = saved; setDraft(saved); setAccountID(saved.account_id); return saved }, [])
  // True while the first save is creating the draft. The picker is locked from
  // then on: the account is decided by that request, not by the answer to it.
  const [creating, setCreating] = useState(false)

  // finishUpload settles one file's upload. A file removed while it ran is deleted from the draft again.
  const finishUpload = useCallback(async (key: number, draftID: number, upload: () => Promise<DraftAttachment>) => {
    changeFile(key, { state: 'uploading' })
    try {
      const stored = await upload()
      if (filesRef.current.find(item => item.key === key)?.removed) {
        dropFile(key)
        await api.deleteAttachment(draftID, stored.id).catch(() => undefined)
        return true
      }
      changeFile(key, { state: 'added', id: stored.id })
      return true
    } catch (err) {
      if (filesRef.current.find(item => item.key === key)?.removed) dropFile(key)
      else changeFile(key, { state: 'failed' })
      throw err
    }
  }, [changeFile, dropFile])

  const copyOne = useCallback(async (item: FileItem, draftID: number) => {
    if (!replyTo || !item.source) return
    const source = item.source
    await finishUpload(item.key, draftID, async () => api.uploadAttachment(draftID, await api.attachmentFile(replyTo.id, source)))
  }, [replyTo, finishUpload])

  // copyForwarded copies the forward's files once, when the first save gives them a draft. A file that cannot be
  // read stays in the list as failed, with a retry; the send asks before it goes without it.
  const copyForwarded = useCallback(async (saved: Draft) => {
    const pending = filesRef.current.filter(item => item.origin === 'forward' && item.state === 'pending')
    const failed: string[] = []
    for (const item of pending) {
      try { await copyOne(item, saved.id) } catch { failed.push(item.name) }
    }
    if (failed.length) setStatus(`未能转发附件：${failed.join('、')}`)
  }, [copyOne])

  // listStored makes the list say what the server has with the draft, which is what it sends, and returns what that
  // changed: another window can have added a file to the same draft, or taken one away.
  const listStored = useCallback((stored: DraftAttachment[]) => {
    const known = new Set(filesRef.current.filter(item => item.state === 'added').map(item => item.id))
    const there = new Set(stored.map(item => item.id))
    const added = stored.filter(item => !known.has(item.id))
    const gone = filesRef.current.filter(item => item.state === 'added' && !there.has(item.id!))
    if (added.length || gone.length) {
      putFiles([
        ...added.map((item): FileItem => ({ key: newKey(), name: item.filename, size: item.size_bytes, origin: 'stored', state: 'added', id: item.id })),
        ...filesRef.current.filter(item => !gone.includes(item)),
      ])
    }
    return { added: added.map(item => item.filename), gone: gone.map(item => item.name) }
  }, [putFiles])

  // A draft opened again lists what is stored with it: the server sends all of it.
  useEffect(() => {
    if (!initialDraft) return
    let live = true
    api.draft(initialDraft.id).then(detail => {
      if (live) listStored(detail?.attachments ?? [])
    }).catch(err => { if (live) setStatus(`附件列表读取失败：${messageOf(err)}`) })
    return () => { live = false }
  }, [initialDraft, listStored])

  // What keepAsNew or keepOther had to say, until a send has stopped for it: an autosave may have found out long before.
  const replaced = useRef<string | null>(null)

  // keepAsNew stores the text of a draft that is gone as a draft of its own: it was sent or deleted on another device
  // while it was open here. It throws all the same, so that a send stops: the mail may have gone out already. The old
  // draft's files went with it; those this page still has can be uploaded again.
  const keepAsNew = useCallback(async (why = '这封草稿已在别处发出或删除') => {
    const value = latest.current!
    remember(await api.createDraft(storable(value)))
    storedInput.current = value
    const lost = filesRef.current.filter(item => item.state === 'added' && !item.file && !item.source)
    putFiles(filesRef.current.filter(item => !lost.includes(item)).map(item => item.state === 'added' ? { ...item, state: 'failed', id: undefined } : item))
    const again = lost.length ? `，附件需要重新添加：${lost.map(item => item.name).join('、')}` : ''
    replaced.current = `${why}，内容已另存为新草稿${again}。仍要发送，请再点一次`
    throw new Error(replaced.current)
  }, [remember, putFiles])

  // keepOther stores what another device or window wrote in this draft as a draft of its own, named like the server's
  // conflict copies, before the text of this window takes its place. A later version from there replaces a copy only when
  // it is that text with something added: two windows typing in turn would leave one for every save otherwise. Any other
  // gets a copy of its own. Most often it was written into this window's text, and what is in the copy is nowhere else.
  const otherCopies = useRef<Draft[]>([])
  const keepOther = useCallback(async (other: Draft) => {
    const subject = `[冲突副本] ${other.subject}`.trim()
    const value = { account_id: other.account_id, to: decodeAddressList(other.to), cc: decodeAddressList(other.cc), bcc: decodeAddressList(other.bcc), subject, body_text: other.body_text }
    const older = otherCopies.current.find(copy => addedTo(copy, { ...other, subject }))
    // Refused when the copy was changed or deleted since.
    const updated = older && await api.updateDraft(older.id, older.revision, value).catch(() => null)
    otherCopies.current = [...otherCopies.current.filter(copy => copy !== older), updated || await api.createDraft(value)]
    replaced.current = `这封草稿在别处改过，那一版已另存为「${subject}」。仍要发送，请再点一次`
  }, [])

  // The first save whose answer never came, and when it was asked for: the draft may be there. Asked for once more it would be there twice.
  const unanswered = useRef<{ input: DraftInput; at: number } | null>(null)
  // adoptCreated looks for that draft, and makes it this window's. An older one with the same words is somebody's own; the
  // hour is for a server whose clock differs.
  const adoptCreated = useCallback(async () => {
    const lost = unanswered.current
    if (!lost || draftRef.current) return
    const { items } = await api.drafts()
    unanswered.current = null
    const there = (items ?? []).filter(item => item.account_id === lost.input.account_id && item.status === 'draft' && item.updated_at >= lost.at - 3600000 && holds(item, lost.input))
      .sort((a, b) => b.id - a.id)[0]
    if (!there) return
    remember(there)
    await copyForwarded(there)
  }, [remember, copyForwarded])

  // persist writes the newest input and returns the stored draft. Callers never
  // pass the draft in: whether this is a create or an update is decided at the
  // moment the turn actually runs, after any earlier save has settled.
  const persist = useCallback(async () => {
    const run = saving.current.then(async () => {
      let value = latest.current!
      const payload = storable(value)
      await adoptCreated()
      const current = draftRef.current
      const stored = (saved: Draft) => { storedInput.current = value; return remember(saved) }
      if (!current) {
        setCreating(true)
        let created: Draft
        const at = Date.now()
        try { created = stored(await api.createDraft(payload)) } catch (err) {
          if (!(err instanceof APIError) || err.status >= 500) unanswered.current = { input: payload, at }
          throw err
        } finally { setCreating(false) }
        await copyForwarded(created)
        return created
      }
      asked.current.add(value)
      try { return stored(await api.updateDraft(current.id, current.revision, payload)) }
      catch (err) {
        if (err instanceof APIError && err.status === 404) return keepAsNew()
        // A 409 means the revision we hold is not the server's. Replaying it can only
        // fail the same way, so every later autosave and the send itself failed
        // identically with no way out of the composer. This is reachable in normal
        // use: remote draft reconciliation bumps the revision, and the server also
        // refuses an update once the status leaves draft/failed/unknown. Re-read the
        // draft, adopt the server's revision and try once more. Text that was written elsewhere meanwhile is kept
        // first: this window's is about to take its place.
        if (!(err instanceof APIError) || err.status !== 409) throw err
        const fresh = (await api.draft(current.id)).draft
        if (fresh.remote_incomplete) return keepAsNew('这封草稿在别处改过，带有这里存不了的内容')
        const editable = ['draft', 'failed', 'unknown'].includes(fresh.status)
        if (editable && !sameText(fresh, current) && ![...asked.current].some(input => holds(fresh, storable(input)))) await keepOther(fresh)
        remember(fresh)
        value = latest.current!
        asked.current.add(value)
        try { return stored(await api.updateDraft(fresh.id, fresh.revision, storable(value))) }
        catch (retryErr) {
          if (retryErr instanceof APIError && retryErr.status === 409) throw new Error('这封草稿已在别处更新，关闭后从「草稿与发件箱」重新打开即可继续编辑')
          throw retryErr
        }
      }
    })
    // Keep the chain alive after a rejection so one failed save does not wedge
    // every later one, while still surfacing the error to this caller.
    saving.current = run.catch(() => undefined)
    return run
  }, [remember, adoptCreated, copyForwarded, keepAsNew, keepOther])

  useEffect(() => {
    if (!accountID) return
    // An untouched composer must not autosave. accountID defaults to the first
    // account, so opening 「写邮件」 and pausing two seconds used to POST an empty
    // draft, which the server APPENDs to the real remote Drafts folder — and closing
    // the composer neither deleted nor flushed it, so every abandoned compose left a
    // permanent empty draft locally and at the provider. attach() is unaffected: it
    // calls persist() directly and has a file to justify the draft.
    if (isBlank(storable(input), blankBody.current)) return
    // Only an edit is saved. Opening a draft that came from the provider used to save
    // it two seconds later, replacing the provider's copy (with its attachments and
    // formatting) by the text this client holds, though nothing was changed
    // (2026-12-01 R02). A reply's prefilled fields are not an edit either.
    if (!unsaved()) return
    window.clearTimeout(timer.current)
    timer.current = window.setTimeout(async () => {
      if (!unsaved()) return
      try {
        setStatus('保存中…')
        const saved = await persist()
        setStatus(replaced.current ?? (unfinished.length ? `已保存，但不含没写完的收件人：${unfinished.join('、')}` : saved.remote_sync_state === 'synced' ? '已同步到远端' : '已保存，等待远端同步'))
      } catch (err) {
        // Closing asks, and a server that was out of reach is asked again.
        setStatus(`没有保存：${messageOf(err)}`)
        if (!(err instanceof APIError) || err.status >= 500) retryTimer.current = window.setTimeout(() => setFailures(count => count + 1), 10000)
      }
    }, 2000)
    return () => { clearTimeout(timer.current); clearTimeout(retryTimer.current) }
    // unfinished is of the same input.
  }, [input, accountID, persist, failures, unsaved])

  // Escape and the close button. The window goes once what was typed is stored; should that fail, it stays and asks. A
  // send under way keeps it open: what comes of it could not be said any more, and one that failed would look sent.
  const closing = useRef(false)
  const [leaving, setLeaving] = useState(false)
  // From the click on "发送" until it is known what came of it.
  const sending = useRef(false)
  // The window this composer was shown in may be another one's by the time an answer comes.
  const alive = useRef(false)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  async function close() {
    if (busy) { setStatus('正在发送，完成后会自动关闭'); return }
    if (closing.current) { setUnstored('还在保存'); return }
    const payload = storable(latest.current!)
    if (!unsaved() || isBlank(payload, blankBody.current)) { onClose(); return }
    if (!payload.account_id) { setUnstored('还没有可以保存草稿的邮箱账户'); return }
    window.clearTimeout(timer.current)
    window.clearTimeout(retryTimer.current)
    closing.current = true
    setLeaving(true)
    setStatus('保存中…')
    let failure: string | null = null
    // Text that was stored as a draft of its own, the old one being gone, is stored.
    try {
      // A save under way may be the one that has it all.
      await saving.current
      if (unsaved()) await persist()
    } catch (err) { if (messageOf(err) !== replaced.current) failure = messageOf(err) }
    if (!alive.current) return
    setLeaving(false)
    if (failure !== null) {
      setStatus(`没有保存：${failure}`)
      setUnstored(failure)
    } else if (closing.current) onClose()
    else setStatus('已保存，等待远端同步')
    closing.current = false
  }

  // The parent's own unmount ends here. The save is fire-and-forget: the component is
  // going away, and persist() queues behind any save already in flight, so it updates
  // that draft rather than creating another. Without a session nothing can be stored:
  // the mail waits in this tab for the next sign-in, one whose send was cut off too.
  useEffect(() => () => {
    if (!unsaved() && !sending.current) return
    window.clearTimeout(timer.current)
    const payload = latest.current
    if (!payload || isBlank(storable(payload), blankBody.current)) return
    if (!isAuthenticated()) { holdCompose({ ...shown.current!, draft: draftRef.current, files: filesRef.current }); return }
    // The same rule as the autosave: no account, nothing to save.
    if (!payload.account_id) return
    void saving.current.then(() => (unsaved() ? persist() : undefined)).catch(() => undefined)
  }, [persist, unsaved])

  // without is set when the person chose to send without the forwarded files that could not be copied.
  // without: go even though a forwarded file could not be copied. asIs: go even though a file is spoken of and none is there.
  async function send(without = false, asIs = false) {
    // The window is about to close: what came of the send could not be said.
    if (closing.current) return
    const words = asIs || without || filesRef.current.some(item => !item.removed) ? null : spokenFile(body)
    setSpoken(words)
    if (words) return
    setBusy(true)
    setMissing(null)
    setUnstored(null)
    // A pending autosave would otherwise land after the send and revive the draft.
    window.clearTimeout(timer.current)
    if (replaced.current) {
      setStatus(replaced.current)
      replaced.current = null
      setBusy(false)
      return
    }
    if (unfinished.length) {
      setStatus(`收件人没有写完整：${unfinished.join('、')}`)
      setBusy(false)
      return
    }
    sending.current = true
    try {
      // Every file chosen so far is on the server before the send is queued (R13).
      if (uploads.current.size) {
        setStatus('等待附件上传完成…')
        await Promise.allSettled([...uploads.current])
      }
      const unsent = failedChosen(filesRef.current)
      if (unsent.length) throw new Error(`先重试或移除${unsent.join('、')}`)
      const saved = await persist()
      // An autosave ahead of this one in the queue may have been the one to find the draft gone.
      if (replaced.current) throw new Error(replaced.current)
      // A forward sent before its first save copies its files just now; one that could not be copied is not left
      // out without the person saying so (2026-12-18 R06).
      const lost = filesRef.current.filter(item => item.origin === 'forward' && item.state === 'failed').map(item => item.name)
      if (lost.length && !without) {
        setMissing(lost)
        setBusy(false)
        sending.current = false
        return
      }
      // What goes out is what this window shows. Another one open on the same draft can have changed it since, files and
      // text; the revision that was looked at is the one that is sent.
      const now = await api.draft(saved.id)
      const { added, gone } = listStored(now.attachments ?? [])
      remember(now.draft)
      if (added.length || gone.length) {
        const changes = [added.length ? `这封草稿还带有附件：${added.join('、')}` : '', gone.length ? `附件已在别处移除：${gone.join('、')}` : '']
        throw new Error(`${changes.filter(Boolean).join('；')}。请核对后再点发送`)
      }
      if (!sameText(saved, now.draft)) {
        await keepOther(now.draft)
        throw new Error(replaced.current!)
      }
      await api.sendDraft(saved.id, now.draft.revision)
      sending.current = false
      touched.current = false
      if (alive.current) onSent()
    } catch (err) {
      // Said now, so the next click sends.
      if (messageOf(err) === replaced.current) replaced.current = null
      // Signed out: the mail has not gone, and waits with the rest for the next sign-in.
      sending.current = err instanceof APIError && err.status === 401
      const changed = err instanceof APIError && err.status === 409 && err.code === 'conflict'
      setStatus(changed ? '这封草稿刚在别处改过，请核对后再点发送' : messageOf(err)); setBusy(false)
    }
  }
  // track counts a file operation as running, so send waits for it and the button shows it.
  async function track(work: Promise<unknown>) {
    const upload = work.then(() => undefined, () => undefined)
    uploads.current.add(upload)
    setUploading(count => count + 1)
    try { await upload } finally {
      uploads.current.delete(upload)
      setUploading(count => count - 1)
    }
  }
  // Every user edit goes through here, which is what makes `touched` mean typed.
  const edited = <T,>(set: (value: T) => void) => (value: T) => { touched.current = true; set(value) }
  async function upload(item: FileItem) {
    const file = item.file!
    try {
      setStatus(`正在上传 ${file.name}…`)
      changeFile(item.key, { state: 'uploading' })
      const saved = await persist()
      await finishUpload(item.key, saved.id, () => api.uploadAttachment(saved.id, file))
      setStatus(`已添加 ${file.name}`)
    } catch (err) {
      // The draft the upload needed could not be saved: the file never left, so it is failed (or gone, if removed).
      const entry = filesRef.current.find(other => other.key === item.key)
      if (entry?.removed) dropFile(item.key)
      else if (entry && entry.state !== 'failed') changeFile(item.key, { state: 'failed' })
      setStatus(messageOf(err))
    }
  }
  async function attach(file?: File) {
    if (!file) return
    const item: FileItem = { key: newKey(), name: file.name, size: file.size, origin: 'chosen', state: 'uploading', file }
    putFiles([...filesRef.current, item])
    await track(upload(item))
  }
  async function retry(item: FileItem) {
    if (item.origin === 'chosen') return track(upload(item))
    const current = draftRef.current
    if (!current) return
    await track(copyOne(item, current.id).then(() => setStatus(`已添加 ${item.name}`), err => setStatus(messageOf(err))))
  }
  async function remove(item: FileItem) {
    if (item.state === 'uploading') { changeFile(item.key, { removed: true }); return }
    const current = draftRef.current
    if (item.state !== 'added' || item.id === undefined || !current) { dropFile(item.key); return }
    changeFile(item.key, { state: 'uploading' })
    try {
      await api.deleteAttachment(current.id, item.id)
      dropFile(item.key)
      setStatus(`已移除 ${item.name}`)
    } catch (err) {
      changeFile(item.key, { state: 'added' })
      setStatus(messageOf(err))
    }
  }
  const shownFiles = files.filter(item => !item.removed)
  const blocked = failedChosen(shownFiles)
  return <Dialog label="新邮件" onClose={() => { void close() }} className="flex h-[min(92vh,760px)] w-[min(94vw,760px)] flex-col overflow-hidden rounded-panel bg-white shadow-glass-high">
    <header className="flex items-center justify-between border-b border-black/5 px-5 py-4"><div><h2 className="font-serif text-2xl">{initialDraft ? '编辑草稿' : !replyTo ? '新邮件' : mode === 'forward' ? '转发' : mode === 'replyAll' ? '全部回复' : '回复'}</h2><p className="text-[10px] text-black/35">{status}</p></div><button onClick={() => { void close() }} aria-label="关闭" className="icon-button"><X size={19} /></button></header>
    <div className="flex-1 overflow-y-auto p-5">
      {readOnly && <p role="note" className="mb-3 rounded-card bg-amber-50 px-3 py-2 text-xs leading-5 text-amber-900">这封草稿来自邮箱服务商的草稿箱，带有附件或正文过大，网页版无法完整保存。请在原来的邮件客户端里编辑或发送；这里只能查看。</p>}
      <select value={accountID} disabled={Boolean(draft) || creating || readOnly} onChange={event => edited(setAccountID)(Number(event.target.value))} className="input mb-2 disabled:opacity-60">{accounts.map(account => <option key={account.id} value={account.id}>{account.display_name || account.email}</option>)}</select>
      <ComposerField label="收件人" value={to} onChange={edited(setTo)} readOnly={readOnly} placeholder="name@example.com，多个地址用逗号分隔" />
      <div className="grid grid-cols-2 gap-2"><ComposerField label="抄送" value={cc} onChange={edited(setCC)} readOnly={readOnly} /><ComposerField label="密送" value={bcc} onChange={edited(setBCC)} readOnly={readOnly} /></div>
      <ComposerField label="主题" value={subject} onChange={edited(setSubject)} readOnly={readOnly} />
      {shownFiles.length > 0 && <FileList files={shownFiles} readOnly={readOnly} onRetry={item => { void retry(item) }} onRemove={item => { void remove(item) }} />}
      <textarea value={body} readOnly={readOnly} onChange={event => edited(setBody)(event.target.value)} className="mt-3 min-h-[320px] w-full resize-none rounded-card border border-black/5 bg-paper/50 p-4 text-sm leading-6 outline-none focus:ring-2 focus:ring-pine/20" placeholder="写点什么…" />
    </div>
    {unstored && <div role="alertdialog" aria-label="内容没有保存" className="mx-5 mb-3 rounded-card border border-amber-300 bg-amber-50 px-4 py-3 text-xs leading-5 text-amber-900"><p>内容没有保存：{unstored}。现在关闭，写的内容就没有了。</p><div className="mt-2 flex justify-end gap-2"><button onClick={() => { closing.current = false; setLeaving(false); setUnstored(null) }} className="button-secondary">继续编辑</button><button onClick={() => { touched.current = false; onClose() }} className="button-secondary">放弃并关闭</button></div></div>}
    {spoken && shownFiles.length === 0 && body.includes(spoken) && <div role="alertdialog" aria-label="没有添加附件" className="mx-5 mb-3 flex min-h-[52px] shrink-0 flex-wrap items-center gap-x-2 rounded-[1.75rem] bg-[#fdf1e2] py-2 pl-4 pr-2 text-[13px] text-[#7c4412]">
      <Paperclip size={17} className="shrink-0 text-[#c2701f]" aria-hidden="true" />
      <p className="min-w-0 flex-1 truncate">信里写了“<b>{spoken}</b>”，但没有添加附件</p>
      <button type="button" onClick={() => { void send(false, true) }} className="h-9 shrink-0 rounded-full px-3.5 text-xs font-semibold transition hover:bg-[#f9e2c6]">直接发送</button>
      <button type="button" onClick={() => picker.current?.click()} className="h-9 shrink-0 rounded-full bg-[#c2701f] px-4 text-xs font-semibold text-white transition hover:bg-[#a95f17]">添加附件</button>
    </div>}
    {missing && <div role="alertdialog" aria-label="附件没能带上" className="mx-5 mb-3 rounded-card border border-amber-300 bg-amber-50 px-4 py-3 text-xs leading-5 text-amber-900"><p>有 {missing.length} 个附件没能带上：{missing.join('、')}。要不带它发出吗？</p><div className="mt-2 flex justify-end gap-2"><button onClick={() => setMissing(null)} className="button-secondary">返回</button><button onClick={() => { void send(true) }} className="button-secondary">仍然发送</button></div></div>}
    <footer className="flex items-center justify-between gap-3 border-t border-black/5 px-5 py-4"><label className={readOnly ? 'icon-button cursor-not-allowed opacity-40' : 'icon-button cursor-pointer'}><Paperclip size={18} /><input ref={picker} type="file" aria-label="添加附件" disabled={readOnly} className="hidden" onChange={event => attach(event.target.files?.[0])} /></label>{blocked.length > 0 && <p className="min-w-0 flex-1 truncate text-right text-xs text-red-700">先重试或移除{blocked.join('、')}</p>}<button disabled={busy || leaving || readOnly || uploading > 0 || blocked.length > 0 || !accountID || !to.trim()} onClick={() => { void send() }} className="button-primary">{busy || uploading > 0 ? <LoaderCircle className="animate-spin" size={17} /> : <Send size={17} />}发送</button></footer>
  </Dialog>
}

// failedChosen names the files picked here whose upload failed: the send waits until each is retried or removed.
function failedChosen(files: FileItem[]) {
  return files.filter(item => !item.removed && item.origin === 'chosen' && item.state === 'failed').map(item => item.name)
}

function FileList({ files, readOnly, onRetry, onRemove }: { files: FileItem[]; readOnly: boolean; onRetry: (item: FileItem) => void; onRemove: (item: FileItem) => void }) {
  return <div className="mt-3">
    <p className="mb-1.5 text-xs text-black/45">随信附件 {files.length} 个</p>
    <ul aria-label="随信附件" className="flex flex-col gap-1.5">{files.map(item => {
      const failed = item.state === 'failed'
      const label = failed ? (item.origin === 'forward' ? `${item.name} 没能从原邮件复制` : `${item.name} 没有上传成功`) : `${item.name}${item.size !== undefined ? ` · ${formatBytes(item.size)}` : ''}`
      const state = item.state === 'uploading' ? '上传中…' : item.state === 'pending' ? '待附上' : item.state === 'added' ? (item.origin === 'forward' ? '已转发' : '已添加') : ''
      // A forward's file that could not be copied has no remove: the send asks whether to go without it.
      const removable = !readOnly && !(failed && item.origin === 'forward')
      return <li key={item.key} className={failed ? 'flex items-center gap-2 rounded-card border border-red-200 bg-red-50 px-2.5 py-1.5 text-xs text-red-700' : 'flex items-center gap-2 rounded-card border border-black/5 px-2.5 py-1.5 text-xs'}>
        {failed ? <TriangleAlert size={14} aria-hidden="true" /> : <FileText size={14} aria-hidden="true" className="text-black/45" />}
        <span className="min-w-0 flex-1 truncate">{label}</span>
        {state && <span className={item.state === 'added' ? 'text-pine' : 'text-black/45'}>{state}</span>}
        {failed && !readOnly && <button onClick={() => onRetry(item)} className="underline">重试</button>}
        {removable && <button onClick={() => onRemove(item)} aria-label={`移除 ${item.name}`} className="text-black/45 hover:text-black"><X size={14} /></button>}
      </li>
    })}</ul>
  </div>
}

// storable is what a draft can hold. A recipient that is not written out yet would have the server refuse all of it, the
// text too.
function storable(input: DraftInput): DraftInput {
  return { ...input, to: input.to.filter(isAddress), cc: input.cc.filter(isAddress), bcc: input.bcc.filter(isAddress) }
}

// sameText says whether two answers of the server have the same mail, whatever happened to the draft's revision.
function sameText(a: Draft, b: Draft) {
  return a.to === b.to && a.cc === b.cc && a.bcc === b.bcc && a.subject === b.subject && a.body_text === b.body_text
}

// addedTo says whether a draft is an older one with recipients or, in one place, some text added: nothing of the older
// one is lost when it takes its place.
function addedTo(older: Draft, draft: Draft) {
  const all = (list: string, other: string) => { const there = decodeAddressList(other); return decodeAddressList(list).every(address => there.includes(address)) }
  const was = older.body_text, now = draft.body_text
  let same = 0
  while (same < was.length && was[same] === now[same]) same++
  return older.subject === draft.subject && all(older.to, draft.to) && all(older.cc, draft.cc) && all(older.bcc, draft.bcc) &&
    now.length >= was.length && now.endsWith(was.slice(same))
}

// holds says whether a draft has the text of an input. The lists are read out first: the server writes them its own way.
function holds(draft: Draft, input: DraftInput) {
  const same = (list: string, value: string[]) => JSON.stringify(decodeAddressList(list)) === JSON.stringify(value)
  return same(draft.to, input.to) && same(draft.cc, input.cc) && same(draft.bcc, input.bcc) &&
    draft.subject === input.subject.trim() && draft.body_text === input.body_text
}

// blankBody is the body the composer opened with when that is only the signature.
function isBlank(input: DraftInput, blankBody = '') {
  const body = input.body_text.trim()
  return !input.to.length && !input.cc.length && !input.bcc.length && !input.subject.trim() && (!body || body === blankBody)
}

function ComposerField({ label, value, onChange, placeholder = '', readOnly = false }: { label: string; value: string; onChange: (value: string) => void; placeholder?: string; readOnly?: boolean }) { return <label className="mt-2 flex items-center border-b border-black/5 py-2"><span className="w-16 text-xs font-semibold text-black/40">{label}</span><input value={value} readOnly={readOnly} onChange={event => onChange(event.target.value)} placeholder={placeholder} className="min-w-0 flex-1 bg-transparent py-1 text-sm outline-none" /></label> }
