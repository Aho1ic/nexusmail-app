import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { Archive, AtSign, Bell, FileText, Image, Keyboard, KeyRound, LockKeyhole, LogIn, LogOut, Plus, Trash2, X } from 'lucide-react'
import { Dialog } from './shared'
import { OAuthClientForm } from './OAuthClientForm'
import { APITokensSection, Chip, PushTargetsSection } from './IntegrationSettings'
import { BackupPage, RestorePage, summaryOf } from './BackupPages'
import { RecoveryCodesPage, SignInCodeOffPage, SignInCodeSetupPage } from './SignInCodePages'
import { providerLabel } from './providers'
import { accountStatusLabel, formatFullDate, messageOf } from '../lib/format'
import { accountPalette, defaultAccountColor, normalizeHexColor } from '../lib/accountColors'
import { APIError, api } from '../lib/api'
import { notificationPermission, requestNotificationPermission, restoredPreferences, rowActionChoices, signatureLimit, tagLimit, type Preferences, type RowAction } from '../lib/preferences'
import { downloadBlob } from '../lib/messageActions'
import type { Account, BackupPlan, OAuthClientStatus, SignInCodeStatus } from '../types'

type Props = { preferences: Preferences; accounts: Account[]; onChange: (patch: Partial<Preferences>) => void; onClose: () => void; onAddAccount: () => void; onRenewAccount: (account: Account) => void; onDeleted: (id: number) => void; onRestored: () => void; onLogout: () => void }

// A page in place of the settings. What it needs comes along with it.
type Page = { name: 'code-on' } | { name: 'codes'; codes: string[] } | { name: 'code-off' } | { name: 'backup' } | { name: 'restore'; file: File }

const pageTitles: Record<Page['name'], string> = { 'code-on': '打开登录验证码', codes: '存好恢复码', 'code-off': '关闭登录验证码', backup: '导出备份', restore: '从备份恢复' }

export function SettingsDialog({ preferences, accounts, onChange, onClose, onAddAccount, onRenewAccount, onDeleted, onRestored, onLogout }: Props) {
  const [page, setPage] = useState<Page | null>(null)
  const [backupNote, setBackupNote] = useState('')
  const [signInCode, setSignInCode] = useState<SignInCodeStatus | null>(null)
  // Back from a page the settings stand where they were left, and the focus is on what opened it.
  const list = useRef<HTMLDivElement>(null)
  const left = useRef<{ top: number; opener: Element | null }>({ top: 0, opener: null })
  function open(next: Page) { left.current = { top: list.current?.scrollTop ?? 0, opener: document.activeElement }; setBackupNote(''); setPage(next) }
  useLayoutEffect(() => {
    const panel = list.current?.closest<HTMLElement>('[role=dialog]')
    if (!panel || !list.current) return
    const { top, opener } = left.current
    if (!page) {
      list.current.scrollTop = top
      if (opener instanceof HTMLElement && panel.contains(opener)) opener.focus({ preventScroll: true })
    } else if (list.current.contains(document.activeElement) || !panel.contains(document.activeElement)) {
      // A page without a field of its own. Outside the panel Tab would walk through the mailbox behind it.
      panel.focus({ preventScroll: true })
    }
  }, [page])
  useEffect(() => {
    let live = true
    // Without an answer the switch stays out of reach.
    if (!page) api.signInCode().then(result => { if (live && typeof result?.enabled === 'boolean') setSignInCode(result) }, () => undefined)
    return () => { live = false }
  }, [page])
  function restored(plan: BackupPlan) {
    if (plan.preferences) onChange(restoredPreferences(preferences, plan.preferences, plan.accounts))
    onRestored()
    setBackupNote(summaryOf(plan))
    setPage(null)
  }
  const [permission, setPermission] = useState(notificationPermission)
  const [asking, setAsking] = useState(false)
  // Deletion is irreversible and takes the account's stored mail with it, so it is
  // confirmed in place and the row names what is about to go.
  const [confirming, setConfirming] = useState<number | null>(null)
  const [deleting, setDeleting] = useState<number | null>(null)
  const [deleteError, setDeleteError] = useState('')
  async function askPermission() { setAsking(true); try { setPermission(await requestNotificationPermission()) } finally { setAsking(false) } }
  function setAccountColor(accountID: number, hex: string | null) {
    const next = { ...preferences.accountColors }
    if (hex) next[String(accountID)] = hex
    else delete next[String(accountID)]
    onChange({ accountColors: next })
  }
  // Blank text removes the entry, so a cleared field means "none", not an empty
  // string that would still be inserted or drawn.
  function setAccountText(key: 'signatures' | 'accountTags', accountID: number, value: string) {
    const next = { ...preferences[key] }
    if (value.trim()) next[String(accountID)] = value
    else delete next[String(accountID)]
    onChange({ [key]: next })
  }
  async function remove(account: Account) {
    setDeleting(account.id)
    setDeleteError('')
    try {
      await api.deleteAccount(account.id)
      setConfirming(null)
      onDeleted(account.id)
    } catch (err) {
      // A 404 means it is already gone — a second tab or a repeated press got there
      // first — which is the state the press was asking for, so it is not reported as
      // a failure. Deletion is by primary key server-side and does not report a
      // missing row, so this only shows up when the row was read before the delete.
      if (err instanceof APIError && err.status === 404) { setConfirming(null); onDeleted(account.id); return }
      setDeleteError(messageOf(err))
    } finally { setDeleting(null) }
  }
  const back = () => setPage(null)
  // Escape leaves the page first. The recovery codes are seen once, so a key pressed by mistake does not take them away.
  const leave = !page ? onClose : page.name === 'codes' ? () => undefined : back
  return <Dialog label={page ? pageTitles[page.name] : '设置'} onClose={leave} className="flex h-[min(88vh,780px)] w-[min(94vw,540px)] flex-col overflow-hidden rounded-panel bg-white shadow-glass-high outline-none">
    {page?.name === 'code-on' && <SignInCodeSetupPage onBack={back} onEnabled={codes => setPage({ name: 'codes', codes })} />}
    {page?.name === 'codes' && <RecoveryCodesPage codes={page.codes} onDone={back} />}
    {page?.name === 'code-off' && <SignInCodeOffPage onBack={back} onDisabled={back} />}
    {page?.name === 'backup' && <BackupPage preferences={preferences} onBack={back} onSaved={name => { setBackupNote(`已存成 ${name}。`); back() }} />}
    {page?.name === 'restore' && <RestorePage file={page.file} onBack={back} onRestored={restored} />}
    <div hidden={page !== null} className={page ? 'hidden' : 'contents'}>
      <header className="flex shrink-0 items-center justify-between border-b border-black/5 px-7 py-6"><div><p className="text-[10px] font-bold uppercase tracking-[.2em] text-pine/40">Preferences</p><h2 className="font-serif text-3xl">设置</h2></div><button onClick={onClose} className="icon-button" aria-label="关闭设置"><X size={19} /></button></header>
      <div ref={list} className="flex-1 overflow-y-auto px-7 py-2">
        <SettingsSection icon={<Bell size={14} />} title="通知">
          <SettingsToggle label="新邮件桌面通知" hint="收到新邮件时弹出系统通知，需要浏览器授权。" checked={preferences.desktopNotifications} onChange={value => onChange({ desktopNotifications: value })} />
          <SettingsToggle label="验证码通知" hint="识别到验证码时改为弹出带「复制验证码」按钮的通知，点按钮即可复制。需先开启上面的桌面通知。" checked={preferences.verificationCodeNotifications} onChange={value => onChange({ verificationCodeNotifications: value })} />
          {permission === 'default' && <div className="flex items-center justify-between gap-3 rounded-card bg-sage/50 px-3.5 py-3 text-xs text-pine"><span>浏览器尚未授权通知。</span><button onClick={askPermission} disabled={asking} className="button-secondary shrink-0">{asking ? '请求中…' : '授权'}</button></div>}
          {permission === 'denied' && <p className="rounded-card bg-amber-50 px-3.5 py-3 text-xs leading-5 text-amber-800">浏览器已拒绝通知权限，需在地址栏的站点设置中重新允许后才会生效。</p>}
          {permission === 'unsupported' && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs leading-5 text-black/45">当前浏览器或非 HTTPS 环境不支持桌面通知。</p>}
        </SettingsSection>

        <SettingsSection icon={<Image size={14} />} title="阅读">
          <SettingsToggle label="自动加载远程图片" hint="关闭时每封邮件的外部图片都需手动加载，可避免发件人通过图片追踪你的阅读行为。" checked={preferences.autoLoadRemoteImages} onChange={value => onChange({ autoLoadRemoteImages: value })} />
          <SettingsToggle label="打开链接前先看地址" hint="点邮件里的链接时，先停在一页写着完整地址的页面，再点一下才打开。" checked={preferences.askBeforeLinks} onChange={value => onChange({ askBeforeLinks: value })} />
          <SettingsToggle label="相同的发信者进行折叠" hint="当前列表中同一发件人的多封邮件叠成一行，点击后在右侧查看该发件人的邮件列表。" checked={preferences.stackBySender} onChange={value => onChange({ stackBySender: value, stackConsecutive: value ? preferences.stackConsecutive : false })} />
          <SettingsToggle label="进阶：连续同发件人堆叠" hint="仅把时间上连续的同发件人邮件叠起来（更适合 All Inboxes）。打开堆叠时会自动将其中未读邮件标为已读。开启后覆盖上面的基础折叠。" checked={preferences.stackConsecutive} onChange={value => onChange({ stackConsecutive: value })} />
          <div>
            <span className="block text-sm font-semibold">鼠标停在邮件上时显示的按钮</span>
            <span className="mt-1 block text-xs leading-5 text-black/40">一个都不选，就不显示按钮。</span>
            <div className="mt-2 flex flex-wrap gap-1.5" role="group" aria-label="鼠标停在邮件上时显示的按钮">
              {rowActionChoices.map(action => <Chip key={action} label={rowActionNames[action]} pressed={preferences.rowActions.includes(action)}
                onClick={() => onChange({ rowActions: rowActionChoices.filter(item => preferences.rowActions.includes(item) !== (item === action)) })} />)}
            </div>
          </div>
        </SettingsSection>

        <SettingsSection icon={<Keyboard size={14} />} title="快捷键">
          <SettingsToggle label="启用单键快捷键" hint="关闭后下面的单键不再触发操作，可避免误触归档或删除。" checked={preferences.keyboardShortcuts} onChange={value => onChange({ keyboardShortcuts: value })} />
          <div className={`grid grid-cols-2 gap-2 text-xs ${preferences.keyboardShortcuts ? 'text-black/55' : 'text-black/25'}`}>
            {[['J', '下一封'], ['K', '上一封'], ['C', '写邮件'], ['R', '回复'], ['A', '全部回复'], ['F', '转发'], ['E', '归档当前邮件'], ['#', '移到废纸篓'], ['U', '标为已读 / 未读'], ['S', '收藏 / 取消收藏'], ['G', '切换到临时邮箱'], ['⌘A', '全选列出的邮件'], ['⌘Z', '撤销归档、移动、删除']].map(([key, label]) => <div key={key} className="flex items-center gap-2 rounded-2xl bg-paper/70 px-3 py-2"><kbd>{key}</kbd>{label}</div>)}
          </div>
        </SettingsSection>

        <SettingsSection icon={<AtSign size={14} />} title="账户">
          {accounts.length === 0 && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs text-black/45">还没有连接任何邮箱。</p>}
          {accounts.map(account => <div key={account.id} className="rounded-card border border-black/5 bg-paper/60 p-3.5 shadow-lift-1">
            <div className="flex items-center gap-2.5">
              <span className={`h-2 w-2 shrink-0 rounded-full ${account.status === 'connected' ? 'bg-emerald-500' : account.status === 'backoff' ? 'bg-amber-500' : 'bg-black/20'}`} />
              <span className="min-w-0 flex-1"><span className="block truncate text-sm font-semibold">{account.display_name || account.email}</span><span className="block truncate text-[11px] text-black/40">{account.email}</span></span>
              <span className="shrink-0 rounded-full bg-black/[.05] px-2 py-0.5 text-[9px] font-bold tracking-wide text-black/45">{providerLabel(account.provider)}</span>
            </div>
            <p className="mt-2 text-[11px] text-black/35">{accountStatusLabel(account.status)}{account.last_connected_at ? ` · 最近连接 ${formatFullDate(account.last_connected_at)}` : ''}</p>
            <AccountColorRow color={preferences.accountColors[String(account.id)]} defaultColor={defaultAccountColor(account.id)} onPick={hex => setAccountColor(account.id, hex)} />
            <label className="mt-2.5 block border-t border-black/5 pt-2.5">
              <span className="text-[10px] font-bold uppercase tracking-[.18em] text-black/40">邮箱标签</span>
              <input value={preferences.accountTags[String(account.id)] ?? ''} maxLength={tagLimit} onChange={event => setAccountText('accountTags', account.id, event.target.value)} placeholder="例如“工作”，最多 8 个字" aria-label={`${account.display_name || account.email} 的邮箱标签`} className="mt-1.5 w-full rounded-xl border border-black/10 bg-white px-2.5 py-1.5 text-xs outline-none focus:border-pine/30" />
            </label>
            <label className="mt-2.5 block">
              <span className="text-[10px] font-bold uppercase tracking-[.18em] text-black/40">签名</span>
              <textarea value={preferences.signatures[String(account.id)] ?? ''} maxLength={signatureLimit} onChange={event => setAccountText('signatures', account.id, event.target.value)} rows={3} placeholder="写邮件、回复和转发时自动附在正文下方" aria-label={`${account.display_name || account.email} 的签名`} className="mt-1.5 w-full resize-y rounded-xl border border-black/10 bg-white px-2.5 py-1.5 text-xs leading-5 outline-none focus:border-pine/30" />
            </label>
            {account.last_error && <p className="mt-2 break-words rounded-xl bg-red-50 px-2.5 py-2 text-[11px] leading-4 text-red-700" role="alert">{account.last_error}</p>}
            {confirming === account.id
              ? <div className="mt-2.5 rounded-xl bg-red-50 p-3">
                  <p className="text-[11px] leading-5 text-red-800">确认删除账户「{account.display_name || account.email}」（{account.email}）？该账户在本地保存的邮件、文件夹与草稿会一并删除，无法恢复。远端邮箱本身不受影响。</p>
                  <div className="mt-2.5 flex gap-2">
                    <button onClick={() => remove(account)} disabled={deleting === account.id} className="rounded-full bg-red-600 px-3 py-1.5 text-[11px] font-semibold text-white disabled:opacity-60">{deleting === account.id ? '删除中…' : '确认删除'}</button>
                    <button onClick={() => { setConfirming(null); setDeleteError('') }} disabled={deleting === account.id} className="rounded-full bg-white px-3 py-1.5 text-[11px] font-semibold text-black/55">取消</button>
                  </div>
                  {deleteError && <p className="mt-2 break-words text-[11px] leading-4 text-red-700" role="alert">{deleteError}</p>}
                </div>
              : <div className="mt-2.5 flex items-center justify-between gap-3">
                  {/* The way out of a refused authorization that does not cost the account its drafts. */}
                  <button onClick={() => onRenewAccount(account)} aria-label={`重新登录 ${account.display_name || account.email}`} className="flex items-center gap-1.5 text-[11px] font-semibold text-pine hover:underline"><LogIn size={13} />重新登录</button>
                  <button onClick={() => { setConfirming(account.id); setDeleteError('') }} aria-label={`删除账户 ${account.display_name || account.email}`} className="flex items-center gap-1.5 text-[11px] font-semibold text-red-600 hover:text-red-700"><Trash2 size={13} />删除账户</button>
                </div>}
          </div>)}
          <button onClick={onAddAccount} className="button-secondary w-full justify-center"><Plus size={15} />连接邮箱</button>
        </SettingsSection>

        <PushTargetsSection accounts={accounts} />
        <APITokensSection accounts={accounts} />
        <OAuthClientSection />
        <BackupSection note={backupNote} onExport={() => open({ name: 'backup' })} onRestore={file => open({ name: 'restore', file })} />
        <SettingsSection icon={<LockKeyhole size={14} />} title="登录">
          <SettingsToggle label="登录时再要一个验证码" hint={signInCode?.enabled ? `已打开，还剩 ${signInCode.recovery_codes_left} 个恢复码。` : '验证码由手机上的验证器 App 给出。'} checked={signInCode?.enabled ?? false} disabled={!signInCode}
            onChange={on => open({ name: on ? 'code-on' : 'code-off' })} />
        </SettingsSection>
        <DiagnosticsSection />
      </div>
      <footer className="flex shrink-0 items-center justify-between gap-3 border-t border-black/5 px-7 py-5"><button onClick={onLogout} className="flex items-center gap-2 text-xs font-semibold text-red-600 hover:text-red-700"><LogOut size={15} />退出登录</button><button onClick={onClose} className="button-primary">完成</button></footer>
    </div>
  </Dialog>
}

const rowActionNames: Record<RowAction, string> = { read: '已读 / 未读', star: '收藏', archive: '归档', trash: '移到废纸篓' }

function BackupSection({ note, onExport, onRestore }: { note: string; onExport: () => void; onRestore: (file: File) => void }) {
  const picker = useRef<HTMLInputElement>(null)
  return <SettingsSection icon={<Archive size={14} />} title="备份">
    <div className="flex items-start justify-between gap-4">
      <span className="min-w-0"><span className="block text-sm font-semibold">导出备份</span><span className="mt-1 block text-xs leading-5 text-black/40">账户、规则、推送和这个浏览器里的设置，装进一个用口令锁住的文件。邮件不在里面，恢复后会重新同步。</span></span>
      <button type="button" onClick={onExport} className="button-secondary shrink-0">导出</button>
    </div>
    <div className="flex items-start justify-between gap-4">
      <span className="min-w-0"><span className="block text-sm font-semibold">从备份恢复</span><span className="mt-1 block text-xs leading-5 text-black/40">换了服务器，或者重装以后用。</span></span>
      <button type="button" onClick={() => picker.current?.click()} className="button-secondary shrink-0">选择文件</button>
      <input ref={picker} type="file" aria-label="备份文件" className="hidden" onChange={event => { const file = event.target.files?.[0]; event.target.value = ''; if (file) onRestore(file) }} />
    </div>
    {note && <p role="status" className="text-xs leading-5 text-emerald-700">{note}</p>}
  </SettingsSection>
}

// The report for when something does not work, so that nobody has to get at the container's log.
function DiagnosticsSection() {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  async function download() {
    setBusy(true); setError('')
    try {
      const now = new Date()
      const pad = (value: number) => String(value).padStart(2, '0')
      downloadBlob(`nexusmail-diagnostics-${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}.txt`, await api.diagnosticsReport())
    } catch (err) {
      setError(err instanceof APIError && err.status === 404 ? '服务器的版本还没有这个功能，请先更新。' : messageOf(err))
    } finally { setBusy(false) }
  }
  return <SettingsSection icon={<FileText size={14} />} title="诊断报告">
    <div className="flex items-start justify-between gap-4">
      <span className="min-w-0"><span className="block text-sm font-semibold">收不到信、发不出去时用</span><span className="mt-1 block text-xs leading-5 text-black/40">一个文本文件，写着版本、每个账户的状态和最近的错误。里面没有邮件、邮箱地址和密码，发给别人之前可以先打开看。</span></span>
      <button type="button" onClick={() => void download()} disabled={busy} className="button-secondary shrink-0">{busy ? '生成中…' : '下载'}</button>
    </div>
    {error && <p className="break-words text-[11px] leading-4 text-red-700" role="alert">{error}</p>}
  </SettingsSection>
}

function SettingsSection({ icon, title, children }: { icon: React.ReactNode; title: string; children: React.ReactNode }) {
  return <section className="border-b border-black/5 py-5 last:border-b-0">
    <h3 className="flex items-center gap-2 text-[10px] font-bold uppercase tracking-[.18em] text-pine/50">{icon}{title}</h3>
    <div className="mt-3 grid gap-2.5">{children}</div>
  </section>
}

// The OAuth client credentials, for the deployment rather than for one account.
// They used to live only in the two environment variables the gateway reads at
// startup, so a self-hoster who had not set them met the failure on the first press
// of 使用网页授权 and had to go edit a file beside the compose file to get past it.
//
// The list degrades to one line when it cannot be read: an older gateway has no
// such route, and a settings panel that reported that as a failure would be
// reporting on a feature the user did not come here for. Silent, and never a
// role="alert" — the environment path is still documented in the line it prints.
function OAuthClientSection() {
  const [items, setItems] = useState<OAuthClientStatus[] | null>(null)

  useEffect(() => {
    let live = true
    void (async () => {
      try {
        const result = await api.oauthClients()
        if (live && Array.isArray(result?.items)) setItems(result.items)
      } catch { /* stays null: the section prints its fallback line */ }
    })()
    return () => { live = false }
  }, [])

  async function reload() {
    try {
      const result = await api.oauthClients()
      if (Array.isArray(result?.items)) setItems(result.items)
    } catch { /* the row the form just wrote is already on screen */ }
  }

  return <SettingsSection icon={<KeyRound size={14} />} title="OAuth 客户端">
    {items === null && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs leading-5 text-black/45">暂时读不到 OAuth 客户端配置。也可以在 docker 部署目录的 .env 里填写各服务商的 Client ID 与 Secret，然后重启网关。</p>}
    {items?.length === 0 && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs text-black/45">没有需要配置的 OAuth 服务商。</p>}
    {items?.map(item => <div key={item.provider} className="rounded-card border border-black/5 bg-paper/60 p-3.5 shadow-lift-1">
      <div className="flex items-center gap-2.5">
        <span className="min-w-0 flex-1 truncate text-sm font-semibold">{providerLabel(item.provider)}</span>
        <span className={`shrink-0 rounded-full px-2 py-0.5 text-[9px] font-bold tracking-wide ${item.configured ? 'bg-emerald-100 text-emerald-800' : 'bg-amber-100 text-amber-800'}`}>
          {item.configured ? (item.source === 'database' ? '已配置 · 页面' : '已配置 · 环境变量') : '未配置'}
        </span>
      </div>
      {item.source === 'database' && item.updated_at && <p className="mt-1.5 text-[11px] text-black/35">最近更新 {formatFullDate(item.updated_at)}</p>}
      <OAuthClientForm status={item} label={providerLabel(item.provider)} onSaved={next => {
        setItems(current => current?.map(entry => entry.provider === next.provider ? next : entry) ?? [next])
        // A clear returns 204, so what stands behind it — an environment variable or
        // nothing — is only knowable from the server. Re-read rather than guess.
        if (!next.configured) void reload()
      }} />
    </div>)}
  </SettingsSection>
}

function SettingsToggle({ label, hint, checked, disabled, onChange }: { label: string; hint: string; checked: boolean; disabled?: boolean; onChange: (value: boolean) => void }) {
  return <div className="flex items-start justify-between gap-4">
    <span className="min-w-0"><span className="block text-sm font-semibold">{label}</span><span className="mt-1 block text-xs leading-5 text-black/40">{hint}</span></span>
    <button type="button" role="switch" aria-checked={checked} aria-label={label} disabled={disabled} onClick={() => onChange(!checked)} className={`relative mt-0.5 h-6 w-11 shrink-0 rounded-full transition disabled:opacity-50 ${checked ? 'bg-pine' : 'bg-black/15'}`}><span className={`absolute top-0.5 h-5 w-5 rounded-full bg-white shadow-lift-2 transition-all ${checked ? 'left-[1.375rem]' : 'left-0.5'}`} /></button>
  </div>
}

// One account's colour picker: the shared palette, a native colour well and a
// free-typed hex field all write the same override. `color` is undefined while the
// account still rides its palette slot, which is what the reset link offers back.
function AccountColorRow({ color, defaultColor, onPick }: { color?: string; defaultColor: string; onPick: (hex: string | null) => void }) {
  const current = color ?? defaultColor
  const [text, setText] = useState(current)
  // The text field is local state, but a pick from the palette or the well must
  // not leave it showing a stale value.
  useEffect(() => setText(current), [current])
  const invalid = text.trim() !== '' && !normalizeHexColor(text)
  return <div className="mt-2.5 border-t border-black/5 pt-2.5">
    <div className="flex items-center justify-between gap-3">
      <span className="text-[10px] font-bold uppercase tracking-[.18em] text-black/40">专属颜色</span>
      {color && <button onClick={() => onPick(null)} className="text-[11px] text-black/40 transition hover:text-black/70">恢复默认</button>}
    </div>
    <div className="mt-2 flex flex-wrap items-center gap-1.5">
      {accountPalette.map(hex => <button key={hex} type="button" onClick={() => onPick(hex)} title={hex} aria-label={`使用颜色 ${hex}`} aria-pressed={current === hex} className={`h-6 w-6 rounded-full border transition hover:scale-110 ${current === hex ? 'border-black/50 shadow-lift-1' : 'border-black/10'}`} style={{ backgroundColor: hex }} />)}
      <input type="color" value={current} onChange={event => onPick(event.target.value)} aria-label="自定义颜色" className="h-6 w-6 cursor-pointer rounded-full border border-black/10 bg-transparent p-0" title="自定义颜色" />
      <input value={text} onChange={event => { setText(event.target.value); const hex = normalizeHexColor(event.target.value); if (hex) onPick(hex) }} placeholder="#RRGGBB" aria-label="输入颜色代码" className={`w-24 rounded-xl border bg-white px-2.5 py-1.5 font-mono text-[11px] outline-none transition ${invalid ? 'border-red-300' : 'border-black/10 focus:border-pine/30'}`} />
      <span className="h-4 w-4 rounded-full border border-black/10" style={{ backgroundColor: normalizeHexColor(text) ? text : current }} aria-hidden />
    </div>
    {invalid && <p className="mt-1.5 text-[11px] text-red-600" role="alert">颜色代码格式应为 #RRGGBB 或 #RGB</p>}
  </div>
}
