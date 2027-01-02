import { useEffect, useState } from 'react'
import { Check, Download, FileText, LoaderCircle, Upload } from 'lucide-react'
import { api, APIError } from '../lib/api'
import { formatFullDate, messageOf } from '../lib/format'
import { downloadBlob } from '../lib/messageActions'
import type { Preferences } from '../lib/preferences'
import type { BackupCount, BackupPlan, BackupSummary } from '../types'
import { providerLabel } from './providers'
import { BackButton, Caution, FactLine, SettingsPage } from './SettingsPage'

const leastPassphrase = 10

function problemOf(err: unknown) {
  const reason = err instanceof APIError ? err.code : ''
  if (reason === 'backup_passphrase_wrong') return '口令不对，或者文件坏了。'
  if (reason === 'backup_unknown_file') return '这不是 NexusMail 的备份文件。'
  if (reason === 'backup_too_new') return '这个备份来自更新的版本，先更新这台服务器再恢复。'
  if (reason === 'backup_secrets_unreadable') return '有的登录凭据用这台服务器的主密钥打不开，所以没法备份。先重新登录那个邮箱。'
  if (reason === 'invalid_api_key') return '主 API Key 不对。'
  if (reason === 'rate_limited') return '错得太多了，过一会儿再试。'
  return messageOf(err)
}

// The same words typed on another system may be made of other characters.
const plain = (passphrase: string) => passphrase.normalize('NFC')

export function BackupPage({ preferences, onBack, onSaved }: { preferences: Preferences; onBack: () => void; onSaved: (name: string) => void }) {
  const [summary, setSummary] = useState<BackupSummary | null>(null)
  const [passphrase, setPassphrase] = useState('')
  const [again, setAgain] = useState('')
  const [key, setKey] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => {
    let live = true
    api.backupSummary().then(result => { if (live) setSummary(result) }, err => { if (live) setError(problemOf(err)) })
    return () => { live = false }
  }, [])
  const long = [...plain(passphrase)].length >= leastPassphrase
  async function save(event: React.FormEvent) {
    event.preventDefault()
    setBusy(true); setError('')
    try {
      const file = await api.createBackup({ api_key: key, passphrase: plain(passphrase), preferences })
      const now = new Date()
      const name = `nexusmail-${now.getFullYear()}${String(now.getMonth() + 1).padStart(2, '0')}${String(now.getDate()).padStart(2, '0')}.backup`
      downloadBlob(name, file)
      onSaved(name)
    } catch (err) { setError(problemOf(err)) } finally { setBusy(false) }
  }
  return <form onSubmit={save} className="contents"><SettingsPage title="导出备份" onBack={onBack}
    footer={<><BackButton onClick={onBack} disabled={busy} /><button disabled={busy || !summary || !long || again !== passphrase || key.length < 32} className="button-primary">{busy ? <LoaderCircle className="animate-spin" size={15} /> : <Download size={15} />}导出</button></>}>
    <ul aria-label="备份里有" className="grid min-h-[168px] content-start gap-1.5">{summary && <>
      <FactLine name="邮箱账户">{summary.accounts} 个，含登录凭据</FactLine>
      {summary.policies > 0 && <FactLine name="临时邮箱规则">{summary.policies} 条</FactLine>}
      {summary.push_targets > 0 && <FactLine name="推送目标">{summary.push_targets} 个</FactLine>}
      {summary.domains > 0 && <FactLine name="临时域名">{summary.domains} 个</FactLine>}
      {summary.oauth_clients > 0 && <FactLine name="OAuth 客户端">{summary.oauth_clients} 个</FactLine>}
      <FactLine name="签名、颜色、标签">这个浏览器里的</FactLine>
    </>}</ul>
    <label htmlFor="backup-passphrase" className="field-label">备份口令</label>
    <input id="backup-passphrase" type="password" autoComplete="new-password" value={passphrase} onChange={event => setPassphrase(event.target.value)} placeholder={`至少 ${leastPassphrase} 个字符`} className="input py-2.5" />
    <label htmlFor="backup-again" className="field-label mt-3.5">再输一次</label>
    <input id="backup-again" type="password" autoComplete="new-password" value={again} onChange={event => setAgain(event.target.value)} aria-invalid={again !== '' && !passphrase.startsWith(again)} className={`input py-2.5 ${again !== '' && !passphrase.startsWith(again) ? 'border-red-300' : ''}`} />
    <label htmlFor="backup-key" className="field-label mt-3.5 normal-case">主 API Key</label>
    <input id="backup-key" type="password" autoComplete="off" value={key} onChange={event => setKey(event.target.value)} placeholder="确认是你本人在导出" className="input py-2.5" />
    {error && <p role="alert" className="mt-3 text-xs leading-5 text-red-700">{error}</p>}
    <Caution>忘了口令就打不开这个文件，谁也找不回来。</Caution>
  </SettingsPage></form>
}

// What a plan does, in words: "4 条规则、2 个推送目标".
function others(plan: BackupPlan, of: keyof BackupCount) {
  return ([['policies', '条规则'], ['push_targets', '个推送目标'], ['domains', '个临时域名'], ['oauth_clients', '个 OAuth 客户端']] as const)
    .filter(([kind]) => plan[kind][of] > 0).map(([kind, word]) => `${plan[kind][of]} ${word}`)
}

// summaryOf is the line the settings show after a restore.
export function summaryOf(plan: BackupPlan) {
  const added = plan.accounts.filter(account => account.added).length
  const parts = [...(added > 0 ? [`${added} 个邮箱`] : []), ...others(plan, 'added')]
  return parts.length > 0 ? `已恢复：${parts.join('、')}。` : '备份里的这里都有，没有加新的。'
}

export function RestorePage({ file, onBack, onRestored }: { file: File; onBack: () => void; onRestored: (plan: BackupPlan) => void }) {
  const [passphrase, setPassphrase] = useState('')
  const [plan, setPlan] = useState<BackupPlan | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  async function go(event: React.FormEvent) {
    event.preventDefault()
    setBusy(true); setError('')
    try {
      if (plan) onRestored(await api.restoreBackup(file, plain(passphrase)))
      else setPlan(await api.previewBackup(file, plain(passphrase)))
    } catch (err) { setError(plan ? `${problemOf(err)} 已经加上的不会丢，再点一次会接着做。` : problemOf(err)) } finally { setBusy(false) }
  }
  const name = (account: BackupPlan['accounts'][number]) => `${account.name || account.email} · ${providerLabel(account.provider)}`
  const added = plan?.accounts.filter(account => account.added) ?? [], kept = plan?.accounts.filter(account => !account.added) ?? []
  const addedOthers = plan ? others(plan, 'added') : [], keptOthers = plan ? others(plan, 'kept') : []
  const again = added.filter(account => account.sign_in_again)
  return <form onSubmit={go} className="contents"><SettingsPage title="从备份恢复" onBack={onBack}
    footer={<><BackButton onClick={onBack} disabled={busy} /><button disabled={busy || passphrase === ''} className="button-primary">{busy ? <LoaderCircle className="animate-spin" size={15} /> : plan && <Upload size={15} />}{plan ? '恢复' : '打开'}</button></>}>
    <p className="flex h-11 items-center gap-2.5 rounded-full border border-black/10 px-4 text-[13px]"><FileText size={16} className="shrink-0 text-pine" /><span className="min-w-0 flex-1 truncate font-semibold">{file.name}</span>{plan && <span className="shrink-0 text-xs text-black/40">{formatFullDate(plan.created_at)}</span>}</p>
    {!plan && <>
      <label htmlFor="restore-passphrase" className="field-label">备份口令</label>
      <input id="restore-passphrase" autoFocus type="password" autoComplete="off" value={passphrase} onChange={event => setPassphrase(event.target.value)} placeholder="导出时设的那个" className="input" />
    </>}
    {plan && <>
      <p className="field-label">会加上</p>
      <ul aria-label="会加上" className="grid gap-1.5">
        {added.map(account => <FactLine key={account.backup_id} name={name(account)} tone="added"><Check size={13} />新增</FactLine>)}
        {addedOthers.length > 0 && <FactLine name={addedOthers.join('、')} tone="added"><Check size={13} />新增</FactLine>}
        {plan.has_preferences && <FactLine name="签名、颜色、标签" tone="added"><Check size={13} />补上缺的</FactLine>}
        {added.length + addedOthers.length === 0 && !plan.has_preferences && <FactLine name="没有要加的" tone="kept">这里都有了</FactLine>}
      </ul>
      {kept.length + keptOthers.length > 0 && <><p className="field-label">不会动</p>
        <ul aria-label="不会动" className="grid gap-1.5">
          {kept.map(account => <FactLine key={account.backup_id} name={name(account)} tone="kept">这里已经有了</FactLine>)}
          {keptOthers.length > 0 && <FactLine name={keptOthers.join('、')} tone="kept">这里已经有了</FactLine>}
        </ul></>}
      {again.length + plan.push_targets.left_out > 0 && <><p className="field-label">恢复后要你做</p>
        <ul aria-label="恢复后要你做" className="grid gap-1.5">
          {again.map(account => <FactLine key={account.backup_id} name={`${account.name || account.email} 重新登录一次`} tone="todo">这里的客户端 ID 不同</FactLine>)}
          {plan.push_targets.left_out > 0 && <FactLine name={`重新添加 ${plan.push_targets.left_out} 个推送目标`} tone="todo">这里放不进来</FactLine>}
        </ul></>}
    </>}
    {error && <p role="alert" className="mt-4 text-xs leading-5 text-red-700">{error}</p>}
  </SettingsPage></form>
}
