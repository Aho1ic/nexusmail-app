import { FormEvent, useEffect, useState } from 'react'
import { LoaderCircle } from 'lucide-react'
import { api, APIError, type LogoutOutcome } from '../lib/api'
import { messageOf } from '../lib/format'
import { CodeInput, codeComplete, RecoveryInput } from './CodeInput'
import { Brand } from './shared'

// What the last sign-out achieved. "Locked" means only this browser is signed
// out: the server could not be reached or could not delete the session, so the
// session (and its cookie) still exist until the revocation is retried.
const logoutNotices: Record<LogoutOutcome, string> = {
  revoked: '已退出，服务器上的会话已撤销。',
  locked: '已在本机锁定，但服务器上的会话尚未撤销。恢复连接后会自动重试；在此之前，该会话的 Cookie 仍然有效。',
  unverified: '已在本机退出，但服务器没能确认这次退出（这个页面的会话校验已过期）。服务器上的会话会在空闲期满后自行失效；要立即撤销所有会话，请轮换 API Key。',
}

export function Login({ onAuthenticated, logoutOutcome = null }: { onAuthenticated: () => void; logoutOutcome?: LogoutOutcome | null }) {
  const [key, setKey] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  // The second step, once the server has asked for it: a code of the app, or a recovery code.
  const [second, setSecond] = useState<'code' | 'recovery' | null>(null)
  const [code, setCode] = useState('')
  const [logout, setLogout] = useState<LogoutOutcome | null>(() => (api.logoutPending() ? 'locked' : logoutOutcome))
  // A pending revocation is retried when the page opens and whenever the browser
  // comes back online, so an offline sign-out still ends the server session.
  useEffect(() => {
    let cancelled = false
    async function retry() {
      const outcome = await api.finishPendingLogout()
      if (!cancelled && outcome !== 'none') setLogout(outcome)
    }
    void retry()
    window.addEventListener('online', retry)
    return () => { cancelled = true; window.removeEventListener('online', retry) }
  }, [])
  async function submit(event: FormEvent) {
    event.preventDefault(); setBusy(true); setError('')
    try {
      // A new login replaces the cookie, after which the old session can no
      // longer be revoked from here; finish any pending revocation first.
      const pending = await api.finishPendingLogout()
      if (pending !== 'none') setLogout(pending)
      await api.login(key, second ? code : undefined)
      if ('Notification' in window && Notification.permission === 'default') void Notification.requestPermission()
      onAuthenticated()
    } catch (err) {
      const reason = err instanceof APIError ? err.code : ''
      if (reason === 'sign_in_code_required') { setSecond('code'); setLogout(null); return }
      if (!second) { setError(messageOf(err)); return }
      setCode('')
      setError(reason === 'sign_in_code_wrong' ? (second === 'code' ? '验证码不对，看一眼 App 里现在的数字再试。' : '恢复码不对，或者已经用过了。')
        : reason === 'rate_limited' ? '错得太多了，过一会儿再试。' : messageOf(err))
    } finally { setBusy(false) }
  }
  return <main className="app-stage relative grid min-h-screen place-items-center overflow-hidden text-ink">
    <div aria-hidden className="pointer-events-none absolute -right-24 -top-32 h-96 w-96 rounded-full bg-sage opacity-80 blur-3xl" />
    <div aria-hidden className="pointer-events-none absolute -bottom-36 -left-24 h-96 w-96 rounded-full bg-coral/25 blur-3xl" />
    <form onSubmit={submit} className="relative w-[min(92vw,420px)] rounded-shell border border-white/60 bg-white/70 p-9 shadow-stage backdrop-blur-2xl">
      <Brand />
      {second ? <>
        <h1 className="mt-10 font-serif text-4xl leading-tight">{second === 'code' ? <>再输一个<br />验证码。</> : <>用一个<br />恢复码。</>}</h1>
        <p className="mb-8 mt-3 text-sm leading-6 text-black/50">{second === 'code' ? <>打开手机上的验证器 App，输入 NexusMail 那一行的 <span className="whitespace-nowrap">6 位数字。</span></> : '打开验证码时存下的那 8 个，每个只能用一次。'}</p>
        {second === 'code' ? <CodeInput key="code" value={code} onChange={setCode} label="验证码" autoFocus large /> : <RecoveryInput key="recovery" value={code} onChange={setCode} autoFocus />}
      </> : <>
      <h1 className="mt-10 font-serif text-4xl leading-tight">欢迎回到你的<br />统一收件箱。</h1>
      <p className="mt-3 text-sm leading-6 text-black/50">输入部署时配置的主 API Key，凭据只用于换取安全的浏览器会话。</p>
      <label htmlFor="api-key" className="mt-8 block text-xs font-semibold uppercase tracking-[.18em] text-black/45">API Key</label>
      <input id="api-key" autoFocus type="password" value={key} onChange={event => setKey(event.target.value)} className="input mt-2" placeholder="至少 32 个字符" />
      </>}
      {/* role="alert" so the reason a sign-in was refused is announced, matching
          MailboxNav, SettingsDialog and AccountDialog. */}
      {logout && <p role="status" data-logout={logout} className={`mt-4 text-sm leading-6 ${logout !== 'revoked' ? 'text-amber-700' : 'text-black/55'}`}>{logoutNotices[logout]}</p>}
      {error && <p role="alert" className="mt-3 text-sm text-red-600">{error}</p>}
      <button disabled={busy || (second ? !codeComplete(code, second === 'recovery') : key.length < 32)} className="button-primary mt-6 w-full">{busy ? <LoaderCircle className="animate-spin" size={18} /> : '进入 NexusMail'}</button>
      {second && <button type="button" onClick={() => { setSecond(second === 'code' ? 'recovery' : 'code'); setCode(''); setError('') }} className="mx-auto mt-5 block text-xs font-semibold text-pine hover:underline">{second === 'code' ? '手机不在身边，用恢复码' : '改用验证码'}</button>}
    </form>
  </main>
}
