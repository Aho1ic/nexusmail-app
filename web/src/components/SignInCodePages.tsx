import { useEffect, useMemo, useState } from 'react'
import { Copy, Download, LoaderCircle } from 'lucide-react'
import { api, APIError } from '../lib/api'
import { messageOf } from '../lib/format'
import { downloadTextFile } from '../lib/messageActions'
import { copyText } from '../lib/notifications'
import { qrCode } from '../lib/qr'
import type { SignInCodeSetup } from '../types'
import { CodeInput, codeComplete, RecoveryInput } from './CodeInput'
import { BackButton, Caution, SettingsPage } from './SettingsPage'

function problemOf(err: unknown, recovery = false) {
  const reason = err instanceof APIError ? err.code : ''
  if (reason === 'sign_in_code_wrong') return recovery ? '恢复码不对，或者已经用过了。' : '验证码不对，看一眼 App 里现在的数字再试。'
  if (reason === 'rate_limited') return '错得太多了，过一会儿再试。'
  return messageOf(err)
}

// The light border the standard asks for, in modules.
const quiet = 4

function QRCode({ text, label }: { text: string; label: string }) {
  const code = useMemo(() => qrCode(text), [text])
  if (!code) return null
  const size = code.length + quiet * 2
  return <svg role="img" aria-label={label} viewBox={`0 0 ${size} ${size}`} shapeRendering="crispEdges" className="h-[190px] w-[190px] shrink-0 rounded-2xl bg-white">
    <path d={code.flatMap((row, y) => row.map((dark, x) => dark ? `M${x + quiet} ${y + quiet}h1v1h-1z` : '')).join('')} fill="#13201b" />
  </svg>
}

// Turning it on: the app reads the secret, and its first code proves that it has it.
export function SignInCodeSetupPage({ onBack, onEnabled }: { onBack: () => void; onEnabled: (recovery: string[]) => void }) {
  const [setup, setSetup] = useState<SignInCodeSetup | null>(null)
  const [round, setRound] = useState(0)
  const [code, setCode] = useState('')
  const [busy, setBusy] = useState(false)
  const [copied, setCopied] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => {
    let live = true
    api.beginSignInCode().then(result => { if (live) setSetup(result) }, err => { if (live) setError(messageOf(err)) })
    return () => { live = false }
  }, [round])
  async function enable(event: React.FormEvent) {
    event.preventDefault()
    setBusy(true); setError('')
    try { onEnabled((await api.enableSignInCode(code)).recovery_codes) }
    catch (err) {
      setCode('')
      if (err instanceof APIError && err.code === 'sign_in_setup_expired') { setSetup(null); setRound(round + 1); setError('这个码放得太久，已经换了新的，请重新扫。') }
      else setError(problemOf(err))
    } finally { setBusy(false) }
  }
  return <form onSubmit={enable} className="contents"><SettingsPage title="打开登录验证码" onBack={onBack}
    footer={<><BackButton onClick={onBack} disabled={busy} /><button disabled={busy || !setup || !codeComplete(code, false)} className="button-primary">{busy && <LoaderCircle className="animate-spin" size={15} />}下一步</button></>}>
    <p className="text-sm leading-6 text-black/60">用验证器 App 扫这个码。系统自带的“密码”也可以。</p>
    <div className="mt-4 flex min-h-[230px] flex-wrap items-center gap-6 rounded-card bg-paper p-5">
      {setup ? <>
        <QRCode text={setup.otpauth_url} label="验证器 App 要扫的码" />
        <div className="min-w-0 flex-1">
          <p className="text-xs text-black/45">扫不了就手动输入</p>
          <code data-testid="secret" className="mt-1 block font-mono text-sm font-semibold leading-6 tracking-wide">{setup.secret.match(/.{1,4}/g)?.join(' ')}</code>
          <button type="button" onClick={() => void copyText(setup.secret).then(setCopied)} className="button-secondary mt-3"><Copy size={13} />{copied ? '已复制' : '复制'}</button>
        </div>
      </> : !error && <LoaderCircle className="mx-auto animate-spin text-black/30" size={20} />}
    </div>
    <p className="field-label normal-case">App 里现在显示的 6 位数字</p>
    <CodeInput value={code} onChange={setCode} label="App 里现在显示的 6 位数字" autoFocus />
    {error && <p role="alert" className="mt-3 text-xs leading-5 text-red-700">{error}</p>}
    <Caution>打开后，脚本要改用 API 令牌，别的浏览器要重新登录。</Caution>
  </SettingsPage></form>
}

// The codes are on this page and nowhere else, so it closes only when the person says so.
export function RecoveryCodesPage({ codes, onDone }: { codes: string[]; onDone: () => void }) {
  const [copied, setCopied] = useState(false)
  const text = codes.join('\n')
  return <SettingsPage title="存好恢复码" onBack={onDone} footer={<><span /><button type="button" onClick={onDone} className="button-primary">我已存好</button></>}>
    <p className="text-sm leading-6 text-black/60">手机丢了，就靠它们登录。每个只能用一次，关掉后不再显示。</p>
    <ul aria-label="恢复码" className="mt-4 grid grid-cols-2 gap-2">{codes.map(code => <li key={code} className="grid h-11 place-items-center rounded-full bg-paper font-mono text-sm font-semibold tracking-wider">{code}</li>)}</ul>
    <div className="mt-4 flex gap-2.5">
      <button type="button" onClick={() => void copyText(text).then(setCopied)} className="button-secondary"><Copy size={13} />{copied ? '已复制' : '复制'}</button>
      <button type="button" onClick={() => downloadTextFile('nexusmail-recovery-codes.txt', `NexusMail 恢复码（${location.host}），每个只能用一次：\n\n${text}\n\n恢复码也丢了的话，在服务器上运行：\ndocker compose exec nexusmail nexusmail login-code off\n`, 'text/plain;charset=utf-8')} className="button-secondary"><Download size={13} />存成文件</button>
    </div>
    <Caution>恢复码也丢了的话，只能在服务器上运行一条命令关掉验证码。</Caution>
  </SettingsPage>
}

// Turning it off takes a code, so that a browser left open is not enough.
export function SignInCodeOffPage({ onBack, onDisabled }: { onBack: () => void; onDisabled: () => void }) {
  const [recovery, setRecovery] = useState(false)
  const [code, setCode] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  async function disable(event: React.FormEvent) {
    event.preventDefault()
    setBusy(true); setError('')
    try { await api.disableSignInCode(code); onDisabled() }
    catch (err) { setCode(''); setError(problemOf(err, recovery)) }
    finally { setBusy(false) }
  }
  return <form onSubmit={disable} className="contents"><SettingsPage title="关闭登录验证码" onBack={onBack}
    footer={<><BackButton onClick={onBack} disabled={busy} /><button disabled={busy || !codeComplete(code, recovery)} className="button-primary">{busy && <LoaderCircle className="animate-spin" size={15} />}关闭</button></>}>
    <p className="mb-5 text-sm leading-6 text-black/60">关闭后，登录只要主 API Key。先输一次{recovery ? '恢复码' : '验证码'}，确认是你本人。</p>
    {recovery ? <RecoveryInput key="recovery" value={code} onChange={setCode} autoFocus /> : <CodeInput key="code" value={code} onChange={setCode} label="验证码" autoFocus />}
    {error && <p role="alert" className="mt-3 text-xs leading-5 text-red-700">{error}</p>}
    <button type="button" onClick={() => { setRecovery(!recovery); setCode(''); setError('') }} className="mt-5 text-xs font-semibold text-pine hover:underline">{recovery ? '改用验证码' : '手机不在身边，用恢复码'}</button>
  </SettingsPage></form>
}
