import { useEffect, useState } from 'react'
import { BellRing, Check, Copy, KeyRound, LoaderCircle, Plus, Send, Trash2 } from 'lucide-react'
import { APIError, api } from '../lib/api'
import { formatFullDate, messageOf } from '../lib/format'
import type { Account, APIToken, APITokenScope, NewAPIToken, PushFormat, PushTarget, PushTargetInput, PushTargetList } from '../types'

// The self-hosted server's push to the owner's phone and its personal API tokens.
// Both sections read their own data and fall back to one quiet line when the server has no such route,
// the way the OAuth client section does: an older gateway is not a failure of the page.

const formatLabels: Record<PushFormat, string> = { bark: 'Bark', ntfy: 'ntfy', gotify: 'Gotify', json: '通用 JSON' }
const urlPlaceholders: Record<PushFormat, string> = {
  bark: 'https://api.day.app/你的 key',
  ntfy: 'https://ntfy.sh/你的主题',
  gotify: 'https://gotify.example.com',
  json: 'https://hooks.example.com/nexusmail',
}
const formatHints: Record<PushFormat, string> = {
  bark: '粘贴 Bark App 里的服务器地址加 key。',
  ntfy: '主题名就是口令，别用容易猜到的名字。受保护的主题填上访问令牌。',
  gotify: '填服务器地址和应用令牌（Apps 里新建）。',
  json: '收到新邮件时以 POST 发出一段 JSON；令牌会放在 Authorization: Bearer 里。',
}

// Reason codes come from the server (pushnotify.Reason*); the page words them.
export function pushReasonLabel(reason: string) {
  if (reason.startsWith('http_')) {
    const status = reason.slice(5)
    const hint = status === '401' || status === '403' ? '，请检查令牌或 key' : status === '404' ? '，请检查地址' : ''
    return `对方返回 HTTP ${status}${hint}`
  }
  switch (reason) {
    case 'timeout': return '连接超时'
    case 'blocked_address': return '地址指向内网，被拦下了'
    case 'plain_http_public': return '公网地址必须用 https'
    case 'redirect': return '对方要求跳转到别的地址，已拒绝'
    case 'connect_failed': return '连不上对方的服务器'
    case 'stored_secret_unreadable': return '保存的地址读不出来，请重新填写'
    default: return reason || '没送达'
  }
}

function pushErrorMessage(err: unknown) {
  if (err instanceof APIError) {
    if (err.code === 'push_url_insecure') return '公网地址必须用 https。局域网里的服务要用 http 时，需在 .env 打开 NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS 并重启。'
    if (err.code === 'push_target_limit') return '最多 5 个推送目标，删掉一个再添加。'
  }
  return messageOf(err)
}

export function PushTargetsSection({ accounts }: { accounts: Account[] }) {
  const [list, setList] = useState<PushTargetList | null>(null)
  const [unavailable, setUnavailable] = useState(false)
  const [adding, setAdding] = useState(false)

  useEffect(() => {
    let live = true
    void (async () => {
      try {
        const result = await api.pushTargets()
        if (!live) return
        if (Array.isArray(result?.items)) setList(result)
        else setUnavailable(true)
      } catch { if (live) setUnavailable(true) }
    })()
    return () => { live = false }
  }, [])

  function replace(next: PushTarget) {
    setList(current => current && { ...current, items: current.items.map(item => item.id === next.id ? next : item) })
  }
  async function reload() {
    try { setList(await api.pushTargets()) } catch { /* the row on screen stays */ }
  }

  return <section className="border-b border-black/5 py-5 last:border-b-0">
    <h3 className="flex items-center gap-2 text-[10px] font-bold uppercase tracking-[.18em] text-pine/50"><BellRing size={14} />推送到手机</h3>
    <div className="mt-3 grid gap-2.5">
      {unavailable && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs leading-5 text-black/45">这个网关版本还不支持推送到手机。</p>}
      {list && list.items.length === 0 && !adding && <p className="text-xs leading-5 text-black/45">网页没开着时，新邮件也能推到 Bark、ntfy、Gotify，或者你自己的接口。默认只说哪个邮箱来了几封，不带正文。</p>}
      {list?.items.map(item => <PushTargetCard key={item.id} item={item} accounts={accounts} linkAvailable={list.link_available}
        onChange={replace} onTested={reload} onDeleted={id => setList(current => current && { ...current, items: current.items.filter(entry => entry.id !== id) })} />)}
      {list && adding && <PushTargetForm allowPrivate={list.allow_private} onCancel={() => setAdding(false)}
        onCreated={item => { setList(current => current && { ...current, items: [...current.items, item] }); setAdding(false) }} />}
      {list && !adding && list.items.length < list.limit && <button type="button" onClick={() => setAdding(true)} className="button-secondary w-full justify-center"><Plus size={15} />添加推送</button>}
      {list && list.items.length >= list.limit && <p className="text-[11px] text-black/35">最多 {list.limit} 个推送目标。</p>}
      {list && !list.allow_private && <p className="text-[11px] leading-4 text-black/35">局域网里的服务（例如自建的 ntfy）要用 http 时，需在 .env 打开 NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS。</p>}
    </div>
  </section>
}

export function Chip({ label, pressed, onClick, disabled }: { label: string; pressed: boolean; onClick: () => void; disabled?: boolean }) {
  return <button type="button" aria-pressed={pressed} disabled={disabled} onClick={onClick}
    className={`inline-flex items-center gap-1 rounded-full px-2.5 py-1 text-[11px] font-semibold transition disabled:opacity-50 ${pressed ? 'bg-pine text-white' : 'border border-dashed border-black/15 text-black/45 hover:text-black/70'}`}>
    {pressed && <Check size={11} />}{label}
  </button>
}

function PushTargetCard({ item, accounts, linkAvailable, onChange, onTested, onDeleted }: {
  item: PushTarget; accounts: Account[]; linkAvailable: boolean
  onChange: (next: PushTarget) => void; onTested: () => void; onDeleted: (id: string) => void
}) {
  const [busy, setBusy] = useState<'save' | 'test' | 'delete' | null>(null)
  const [error, setError] = useState('')
  const [tested, setTested] = useState<'ok' | null>(null)
  const [confirming, setConfirming] = useState(false)
  const paused = !item.enabled && item.failures >= 5

  async function patch(input: PushTargetInput) {
    setBusy('save'); setError(''); setTested(null)
    try { onChange(await api.updatePushTarget(item.id, input)) } catch (err) { setError(pushErrorMessage(err)) } finally { setBusy(null) }
  }
  async function test() {
    setBusy('test'); setError(''); setTested(null)
    try {
      await api.testPushTarget(item.id)
      setTested('ok')
    } catch (err) {
      const reason = err instanceof APIError && err.code === 'push_delivery_failed' ? (err.details as { reason?: string } | undefined)?.reason : undefined
      setError(reason ? `测试没送达：${pushReasonLabel(reason)}` : pushErrorMessage(err))
    } finally { setBusy(null); onTested() }
  }
  async function remove() {
    setBusy('delete'); setError('')
    try { await api.deletePushTarget(item.id); onDeleted(item.id) } catch (err) { setError(pushErrorMessage(err)); setBusy(null) }
  }
  function toggleAccount(id: number) {
    const next = item.account_ids.includes(id) ? item.account_ids.filter(entry => entry !== id) : [...item.account_ids, id]
    void patch({ account_ids: next })
  }
  const dot = paused || item.failures > 0 ? 'bg-amber-500' : item.enabled ? 'bg-emerald-500' : 'bg-black/20'
  const status = paused
    ? `连续 ${item.failures} 次没送达，已暂停：${pushReasonLabel(item.last_error)}`
    : !item.enabled ? '已关闭'
    : item.last_error ? `上次没送达：${pushReasonLabel(item.last_error)}`
    : item.last_delivered_at ? `最近一次：${formatFullDate(item.last_delivered_at)} 送达` : '还没有推送过'

  return <div className="rounded-card border border-black/5 bg-paper/60 p-3.5 shadow-lift-1" data-testid={`push-target-${item.id}`}>
    <div className="flex items-center gap-2.5">
      <span className={`h-2 w-2 shrink-0 rounded-full ${dot}`} />
      <span className="min-w-0 flex-1">
        <span className="block truncate text-sm font-semibold">{item.name}{item.name !== formatLabels[item.format] && <span className="font-normal text-black/40"> · {formatLabels[item.format]}</span>}</span>
        <span className="block truncate text-[11px] text-black/40">{item.url_hint}{item.has_token ? ' · 带令牌' : ''}</span>
      </span>
      <button type="button" onClick={test} disabled={busy !== null || !item.enabled} className="button-secondary shrink-0 px-3 py-1.5 text-[11px]">
        {busy === 'test' ? <LoaderCircle className="animate-spin" size={13} /> : <Send size={13} />}发送测试
      </button>
    </div>
    <div className="mt-2.5 flex flex-wrap gap-1.5" aria-label={`${item.name} 推送的内容`}>
      <Chip label="邮箱名和封数" pressed onClick={() => undefined} disabled />
      <Chip label="发件人" pressed={item.include_sender} disabled={busy !== null} onClick={() => void patch({ include_sender: !item.include_sender })} />
      <Chip label="主题" pressed={item.include_subject} disabled={busy !== null} onClick={() => void patch({ include_subject: !item.include_subject })} />
      <Chip label="验证码" pressed={item.include_code} disabled={busy !== null} onClick={() => void patch({ include_code: !item.include_code })} />
      {linkAvailable && <Chip label="打开网页版的链接" pressed={item.include_link} disabled={busy !== null} onClick={() => void patch({ include_link: !item.include_link })} />}
    </div>
    {item.include_code && <p className="mt-2 text-[11px] leading-4 text-amber-700">验证码会经过这个推送服务的服务器。用公共服务器（如 api.day.app、ntfy.sh）时，对方能看到验证码，建议用自建的。</p>}
    {accounts.length > 1 && <div className="mt-2.5 flex flex-wrap gap-1.5" aria-label={`${item.name} 推送哪些邮箱`}>
      <Chip label="所有邮箱" pressed={item.account_ids.length === 0} disabled={busy !== null} onClick={() => void patch({ account_ids: [] })} />
      {accounts.map(account => <Chip key={account.id} label={account.display_name || account.email} pressed={item.account_ids.includes(account.id)} disabled={busy !== null} onClick={() => toggleAccount(account.id)} />)}
    </div>}
    <p className={`mt-2 text-[11px] ${paused || item.last_error ? 'text-red-700' : 'text-black/35'}`}>{status}</p>
    {tested === 'ok' && <p className="mt-1 text-[11px] text-emerald-700">测试通知已送达。</p>}
    {error && <p className="mt-1 break-words text-[11px] leading-4 text-red-700" role="alert">{error}</p>}
    <div className="mt-2.5 flex flex-wrap items-center gap-3 border-t border-black/5 pt-2.5">
      <button type="button" onClick={() => void patch({ enabled: !item.enabled })} disabled={busy !== null} className="text-[11px] font-semibold text-pine hover:text-pine/70">
        {item.enabled ? '暂时关闭' : paused ? '重新打开' : '打开'}
      </button>
      {confirming
        ? <span className="flex items-center gap-2 text-[11px]">
            <span className="text-red-800">删除“{item.name}”？</span>
            <button type="button" onClick={() => void remove()} disabled={busy !== null} className="font-semibold text-red-600">{busy === 'delete' ? '删除中…' : '确认删除'}</button>
            <button type="button" onClick={() => setConfirming(false)} className="text-black/45">取消</button>
          </span>
        : <button type="button" onClick={() => setConfirming(true)} aria-label={`删除推送 ${item.name}`} className="flex items-center gap-1 text-[11px] font-semibold text-red-600 hover:text-red-700"><Trash2 size={12} />删除</button>}
    </div>
  </div>
}

function PushTargetForm({ allowPrivate, onCreated, onCancel }: { allowPrivate: boolean; onCreated: (item: PushTarget) => void; onCancel: () => void }) {
  const [format, setFormat] = useState<PushFormat>('bark')
  const [name, setName] = useState('')
  const [url, setURL] = useState('')
  const [token, setToken] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const tokenNeeded = format === 'gotify'
  const insecure = url.trim().toLowerCase().startsWith('http://') && !allowPrivate
  const incomplete = url.trim() === '' || (tokenNeeded && token.trim() === '')

  async function create() {
    setBusy(true); setError('')
    try {
      onCreated(await api.createPushTarget({ format, name: name.trim(), url: url.trim(), ...(format !== 'bark' && token.trim() ? { token: token.trim() } : {}) }))
    } catch (err) { setError(pushErrorMessage(err)) } finally { setBusy(false) }
  }

  return <div className="rounded-card border border-black/10 bg-white p-3.5">
    <div className="flex flex-wrap gap-1.5" role="radiogroup" aria-label="推送服务">
      {(Object.keys(formatLabels) as PushFormat[]).map(key => <button key={key} type="button" role="radio" aria-checked={format === key} onClick={() => { setFormat(key); setError('') }}
        className={`rounded-full px-3 py-1 text-[11px] font-semibold transition ${format === key ? 'bg-pine text-white' : 'bg-black/[.04] text-black/55 hover:text-black/80'}`}>{formatLabels[key]}</button>)}
    </div>
    <p className="mt-2 text-[11px] leading-4 text-black/40">{formatHints[format]}</p>
    <label htmlFor="push-url" className="field-label">地址</label>
    <input id="push-url" className="input font-mono text-xs" value={url} onChange={event => setURL(event.target.value)} placeholder={urlPlaceholders[format]} autoComplete="off" spellCheck={false} />
    {insecure && <p className="mt-1.5 text-[11px] leading-4 text-amber-700">公网地址必须用 https。</p>}
    {format !== 'bark' && <>
      <label htmlFor="push-token" className="field-label">{tokenNeeded ? '应用令牌' : '访问令牌（可不填）'}</label>
      <input id="push-token" className="input font-mono text-xs" type="password" value={token} onChange={event => setToken(event.target.value)} autoComplete="off" />
    </>}
    <label htmlFor="push-name" className="field-label">名字（可不填）</label>
    <input id="push-name" className="input text-xs" value={name} maxLength={40} onChange={event => setName(event.target.value)} placeholder="例如“我的 iPhone”" />
    <p className="mt-2.5 text-[11px] leading-4 text-black/40">地址和令牌加密保存，保存后不再显示。默认只推“哪个邮箱来了几封”，发件人、主题、验证码在保存后逐项打开。</p>
    {error && <p className="mt-2 break-words text-[11px] leading-4 text-red-700" role="alert">{error}</p>}
    <div className="mt-3 flex gap-2">
      <button type="button" onClick={() => void create()} disabled={busy || incomplete} className="button-primary">{busy && <LoaderCircle className="animate-spin" size={15} />}保存</button>
      <button type="button" onClick={onCancel} disabled={busy} className="button-secondary">取消</button>
    </div>
  </div>
}

const scopeLabels: Record<APITokenScope, string> = {
  'mail.read': '读邮件', 'mail.attachments': '下载附件', 'mail.organize': '整理', 'mail.drafts': '写草稿', 'temp.read': '读临时邮箱',
}
const scopeHints: Record<APITokenScope, string> = {
  'mail.read': '列出邮箱和邮件，读正文',
  'mail.attachments': '下载邮件附件',
  'mail.organize': '标为已读、星标、归档、移到其他文件夹（不能移到废纸篓和垃圾邮件）',
  'mail.drafts': '写纯文本草稿（不能发出）',
  'temp.read': '读临时邮箱里的信，适合脚本取验证码',
}
function expiryLabel(days: number) { return days === 365 ? '1 年' : `${days} 天` }

// A mailbox a token can be for, by the id the server knows it by.
type TokenMailbox = { id: number; name: string }

export function APITokensSection({ accounts }: { accounts: Account[] }) {
  const [tokens, setTokens] = useState<APIToken[] | null>(null)
  const [scopes, setScopes] = useState<APITokenScope[]>([])
  const [expiryDays, setExpiryDays] = useState<number[]>([])
  const [unavailable, setUnavailable] = useState(false)
  const [revealed, setRevealed] = useState<{ name: string; token: string } | null>(null)
  const [tempMailboxes, setTempMailboxes] = useState<TokenMailbox[]>([])
  const mailboxes = accounts.map(account => ({ id: account.id, name: account.display_name || account.email }))
  const [copied, setCopied] = useState(false)

  useEffect(() => {
    let live = true
    void (async () => {
      try {
        const result = await api.apiTokens()
        if (!live) return
        if (!Array.isArray(result?.items)) { setUnavailable(true); return }
        setTokens(result.items); setScopes(result.scopes ?? []); setExpiryDays(result.expiry_days ?? [])
        // Only to choose from: without them a token is for all, as before.
        const temp = await api.gatewayMailboxes().catch(() => null)
        if (live && Array.isArray(temp?.items)) setTempMailboxes(temp.items.map(({ mailbox }) => ({ id: mailbox.id, name: mailbox.address })))
      } catch { if (live) setUnavailable(true) }
    })()
    return () => { live = false }
  }, [])

  async function copy(token: string) {
    try { await navigator.clipboard.writeText(token); setCopied(true) } catch { setCopied(false) }
  }

  return <section className="border-b border-black/5 py-5 last:border-b-0">
    <h3 className="flex items-center gap-2 text-[10px] font-bold uppercase tracking-[.18em] text-pine/50"><KeyRound size={14} />API 令牌</h3>
    <div className="mt-3 grid gap-2.5">
      {unavailable && <p className="rounded-card bg-black/[.03] px-3.5 py-3 text-xs leading-5 text-black/45">这个网关版本还不支持 API 令牌，脚本只能用总的 API Key。</p>}
      {revealed && <div className="rounded-card border border-emerald-200 bg-emerald-50 p-3.5" role="status">
        <p className="text-xs font-semibold text-emerald-900">令牌“{revealed.name}”已创建，只显示这一次</p>
        <div className="mt-2 flex items-center gap-2">
          <code className="min-w-0 flex-1 truncate rounded-xl border border-emerald-200 bg-white px-2.5 py-1.5 font-mono text-[11px]" data-testid="new-api-token">{revealed.token}</code>
          <button type="button" onClick={() => void copy(revealed.token)} className="button-secondary shrink-0 px-3 py-1.5 text-[11px]"><Copy size={13} />{copied ? '已复制' : '复制'}</button>
        </div>
        <p className="mt-2 text-[11px] leading-4 text-emerald-900/70">请求时带上 <code className="font-mono">Authorization: Bearer 令牌</code>。关掉这个提示后就再也看不到了。</p>
        <button type="button" onClick={() => { setRevealed(null); setCopied(false) }} className="mt-2 text-[11px] font-semibold text-emerald-900">我已保存</button>
      </div>}
      {tokens && tokens.length > 0 && <ul className="grid gap-1.5">
        {tokens.map(token => <APITokenRow key={token.id} token={token} mailboxes={mailboxes} tempMailboxes={tempMailboxes} onDeleted={id => setTokens(current => current?.filter(entry => entry.id !== id) ?? null)} />)}
      </ul>}
      {tokens && <APITokenForm scopes={scopes} expiryDays={expiryDays} mailboxes={mailboxes} tempMailboxes={tempMailboxes} onCreated={(token, item) => {
        setTokens(current => [item, ...(current ?? [])]); setRevealed({ name: item.name, token }); setCopied(false)
      }} />}
    </div>
  </section>
}

// Which mailboxes a token is for, in words; '' for all of them. One that is gone has no name any more, and its number is nobody's.
function tokenMailboxNames(token: APIToken, mailboxes: TokenMailbox[], tempMailboxes: TokenMailbox[]) {
  const named = (ids: number[] | undefined, known: TokenMailbox[], gone: string) => (ids ?? []).map(id => known.find(item => item.id === id)?.name ?? gone)
  const names = [...named(token.account_ids, mailboxes, '已移除的邮箱'), ...named(token.temp_mailbox_ids, tempMailboxes, '已过期的临时邮箱')]
  return names.length > 0 ? `只限 ${[...new Set(names)].join('、')}` : ''
}

function APITokenRow({ token, mailboxes, tempMailboxes, onDeleted }: {
  token: APIToken; mailboxes: TokenMailbox[]; tempMailboxes: TokenMailbox[]; onDeleted: (id: string) => void
}) {
  const [confirming, setConfirming] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  async function remove() {
    setBusy(true); setError('')
    try { await api.deleteAPIToken(token.id); onDeleted(token.id) } catch (err) { setError(messageOf(err)); setBusy(false) }
  }
  const only = tokenMailboxNames(token, mailboxes, tempMailboxes)
  const used = token.last_used_at ? `最近使用 ${formatFullDate(token.last_used_at)}` : '从未使用'
  return <li className="rounded-card border border-black/5 bg-paper/60 px-3.5 py-2.5" data-testid={`api-token-${token.id}`}>
    <div className="flex items-center gap-2.5">
      <span className="min-w-0 flex-1">
        <span className={`block truncate text-sm font-semibold ${token.expired ? 'text-black/40' : ''}`}>{token.name}</span>
        <span className="block truncate text-[11px] text-black/40">{token.scopes.map(scope => scopeLabels[scope] ?? scope).join(' · ')}</span>
        {only && <span className="block truncate text-[11px] text-black/40" title={only}>{only}</span>}
      </span>
      {!confirming && <button type="button" onClick={() => setConfirming(true)} aria-label={`${token.expired ? '删除' : '吊销'}令牌 ${token.name}`} className="shrink-0 text-[11px] font-semibold text-red-600 hover:text-red-700">{token.expired ? '删除' : '吊销'}</button>}
    </div>
    <p className="mt-1 text-[11px] text-black/35">{token.expired ? '已过期' : `${used} · ${formatFullDate(token.expires_at)} 到期`}</p>
    {confirming && <div className="mt-2 flex flex-wrap items-center gap-2 text-[11px]">
      <span className="text-red-800">{token.expired ? '删除这个过期的令牌？' : '吊销后，用它的脚本会马上失效。'}</span>
      <button type="button" onClick={() => void remove()} disabled={busy} className="font-semibold text-red-600">{busy ? '处理中…' : token.expired ? '确认删除' : '确认吊销'}</button>
      <button type="button" onClick={() => setConfirming(false)} disabled={busy} className="text-black/45">取消</button>
    </div>}
    {error && <p className="mt-1 break-words text-[11px] text-red-700" role="alert">{error}</p>}
  </li>
}

// The mailboxes a token is for, all of them until one is chosen.
function TokenMailboxes({ title, all, items, chosen, onChange }: {
  title: string; all: string; items: TokenMailbox[]; chosen: number[]; onChange: (ids: number[]) => void
}) {
  return <>
    <p className="field-label">{title}</p>
    <div className="flex max-h-32 flex-wrap gap-1.5 overflow-y-auto" role="group" aria-label={title}>
      <Chip label={all} pressed={chosen.length === 0} onClick={() => onChange([])} />
      {items.map(item => <Chip key={item.id} label={item.name} pressed={chosen.includes(item.id)}
        onClick={() => onChange(chosen.includes(item.id) ? chosen.filter(id => id !== item.id) : [...chosen, item.id])} />)}
    </div>
  </>
}

function APITokenForm({ scopes, expiryDays, mailboxes, tempMailboxes, onCreated }: {
  scopes: APITokenScope[]; expiryDays: number[]; mailboxes: TokenMailbox[]; tempMailboxes: TokenMailbox[]; onCreated: (token: string, item: APIToken) => void
}) {
  const [name, setName] = useState('')
  const [chosen, setChosen] = useState<APITokenScope[]>(['mail.read'])
  const [accountIDs, setAccountIDs] = useState<number[]>([])
  const [tempIDs, setTempIDs] = useState<number[]>([])
  const [days, setDays] = useState(expiryDays.includes(90) ? 90 : expiryDays[0] ?? 90)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => { if (!expiryDays.includes(days) && expiryDays.length > 0) setDays(expiryDays.includes(90) ? 90 : expiryDays[0]) }, [expiryDays, days])

  const readsMail = chosen.some(scope => scope.startsWith('mail.')), readsTemp = chosen.includes('temp.read')

  function toggle(scope: APITokenScope) {
    setChosen(current => current.includes(scope) ? current.filter(entry => entry !== scope) : [...current, scope])
  }
  async function create() {
    setBusy(true); setError('')
    try {
      const input: NewAPIToken = { name: name.trim(), scopes: chosen, expires_in_days: days }
      // Left out when it is for all: a gateway of before knows no such fields, and refuses what it does not know.
      if (readsMail && accountIDs.length > 0) input.account_ids = accountIDs
      if (readsTemp && tempIDs.length > 0) input.temp_mailbox_ids = tempIDs
      const result = await api.createAPIToken(input)
      onCreated(result.token, result.item)
      setName(''); setAccountIDs([]); setTempIDs([])
    } catch (err) {
      setError(err instanceof APIError && err.code === 'api_token_limit' ? '最多 20 个令牌，先吊销一个不用的。' : messageOf(err))
    } finally { setBusy(false) }
  }

  return <div className="rounded-card border border-black/10 bg-white p-3.5">
    <p className="text-xs font-semibold">新建令牌</p>
    <label htmlFor="api-token-name" className="field-label">名字</label>
    <input id="api-token-name" className="input text-xs" value={name} maxLength={40} onChange={event => setName(event.target.value)} placeholder="例如“取验证码脚本”" />
    <p className="field-label">能做什么</p>
    <div className="grid gap-1.5">
      {scopes.map(scope => <label key={scope} className="flex items-start gap-2 text-xs">
        <input type="checkbox" checked={chosen.includes(scope)} onChange={() => toggle(scope)} className="mt-0.5" />
        <span><span className="font-semibold">{scopeLabels[scope] ?? scope}</span><span className="ml-1.5 text-black/40">{scopeHints[scope]}</span></span>
      </label>)}
    </div>
    {readsMail && mailboxes.length > 1 && <TokenMailboxes title="哪些邮箱" all="所有邮箱" items={mailboxes} chosen={accountIDs} onChange={setAccountIDs} />}
    {readsTemp && tempMailboxes.length > 0 && <TokenMailboxes title="哪些临时邮箱" all="所有临时邮箱" items={tempMailboxes} chosen={tempIDs} onChange={setTempIDs} />}
    <p className="field-label">有效期</p>
    <div className="flex flex-wrap gap-1.5" role="radiogroup" aria-label="有效期">
      {expiryDays.map(value => <button key={value} type="button" role="radio" aria-checked={days === value} onClick={() => setDays(value)}
        className={`rounded-full px-3 py-1 text-[11px] font-semibold transition ${days === value ? 'bg-pine text-white' : 'bg-black/[.04] text-black/55 hover:text-black/80'}`}>{expiryLabel(value)}</button>)}
    </div>
    <p className="mt-2.5 text-[11px] leading-4 text-black/40">令牌不能发信，不能删邮件，不能改设置和账户；这些仍然只能登录网页或用总的 API Key。</p>
    {error && <p className="mt-2 break-words text-[11px] leading-4 text-red-700" role="alert">{error}</p>}
    <button type="button" onClick={() => void create()} disabled={busy || name.trim() === '' || chosen.length === 0} className="button-primary mt-3">
      {busy && <LoaderCircle className="animate-spin" size={15} />}创建令牌
    </button>
  </div>
}
