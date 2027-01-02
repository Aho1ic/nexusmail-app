import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Login } from './components/Login'
import { SettingsDialog } from './components/SettingsDialog'
import { defaultPreferences } from './lib/preferences'

// Signing in with a code of an authenticator app, and turning that on and off.

const validKey = 'a'.repeat(32)
const recovery = ['7KQM-2XRD', 'P9TC-HW4N', '3VJB-6YFA', 'QX8L-M5GE', 'R2ND-9KTC', 'W6HP-4BVJ', 'F7YA-3QMX', 'T5GE-8LRN']

function json(payload: unknown, status = 200) {
  return status === 204 ? new Response(null, { status }) : new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}
const refuse = (code: string, status: number) => json({ error: { code, message: code } }, status)

type Call = { method: string; path: string; body: Record<string, unknown> | null }

function serve(reply: (call: Call) => Response | undefined) {
  const calls: Call[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const call = { method: init?.method ?? 'GET', path: String(input), body: typeof init?.body === 'string' ? JSON.parse(init.body) : null }
    calls.push(call)
    return reply(call) ?? json({})
  }))
  return calls
}

afterEach(cleanup)
beforeEach(() => { sessionStorage.clear(); localStorage.clear(); vi.unstubAllGlobals() })

describe('the second step of signing in', () => {
  const session = '/api/v1/auth/session'
  async function toSecondStep(answer: (body: Record<string, unknown>) => Response) {
    const calls = serve(call => call.path !== session ? undefined : call.body!.code ? answer(call.body!) : refuse('sign_in_code_required', 401))
    const onAuthenticated = vi.fn()
    render(<Login onAuthenticated={onAuthenticated} />)
    fireEvent.change(screen.getByLabelText('API Key'), { target: { value: validKey } })
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
    const field = await screen.findByLabelText('验证码')
    return { calls, onAuthenticated, field }
  }

  it('asks for the code only after the key, and takes one pasted with a space', async () => {
    const { calls, onAuthenticated, field } = await toSecondStep(() => json({ csrf_token: 'csrf', expires_at: 0 }, 201))
    expect(field).toHaveFocus()
    expect(field).toHaveAttribute('autocomplete', 'one-time-code')
    // Being asked is no mistake of the person's.
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    fireEvent.change(field, { target: { value: '48291' } })
    expect(screen.getByRole('button', { name: '进入 NexusMail' })).toBeDisabled()
    fireEvent.change(field, { target: { value: '482 913' } })
    expect(field).toHaveValue('482913')
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
    await waitFor(() => expect(onAuthenticated).toHaveBeenCalledOnce())
    expect(calls.filter(call => call.path === session).map(call => call.body)).toEqual([{ api_key: validKey }, { api_key: validKey, code: '482913' }])
  })

  it('says what is wrong with a code, and offers the recovery codes', async () => {
    let reason = 'sign_in_code_wrong'
    const { calls, onAuthenticated, field } = await toSecondStep(body => body.code === '7KQM-2XRD' ? json({ csrf_token: 'csrf', expires_at: 0 }, 201) : refuse(reason, reason === 'rate_limited' ? 429 : 401))
    fireEvent.change(field, { target: { value: '111111' } })
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('验证码不对')
    expect(field).toHaveValue('')
    reason = 'rate_limited'
    fireEvent.change(field, { target: { value: '222222' } })
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('过一会儿再试'))
    fireEvent.click(screen.getByRole('button', { name: '手机不在身边，用恢复码' }))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('恢复码'), { target: { value: '7kqm-2xrd' } })
    fireEvent.click(screen.getByRole('button', { name: '进入 NexusMail' }))
    await waitFor(() => expect(onAuthenticated).toHaveBeenCalledOnce())
    expect(calls.at(-1)?.body).toEqual({ api_key: validKey, code: '7KQM-2XRD' })
  })
})

describe('the sign-in code in the settings', () => {
  const path = '/api/v1/auth/sign-in-code'
  function open(reply: (call: Call) => Response | undefined) {
    const calls = serve(call => reply(call) ?? (call.path === '/api/v1/oauth/clients' ? json({ items: [] }) : undefined))
    const onClose = vi.fn()
    render(<SettingsDialog preferences={defaultPreferences} accounts={[]} onChange={() => undefined} onClose={onClose} onAddAccount={() => undefined}
      onRenewAccount={() => undefined} onDeleted={() => undefined} onRestored={() => undefined} onLogout={() => undefined} />)
    return { calls, onClose }
  }
  const toggle = () => screen.getByRole('switch', { name: '登录时再要一个验证码' })

  it('turns on with a code of the app, and keeps the recovery codes until they are put away', async () => {
    let on = false, setups = 0
    const { onClose } = open(call => {
      if (call.path === `${path}/setup`) { setups++; return json({ secret: `JBSWY3DPEHPK3PX${setups}`, otpauth_url: 'otpauth://totp/NexusMail:x?secret=JBSW' }) }
      if (call.path !== path) return undefined
      if (call.method === 'GET') return json({ enabled: on, recovery_codes_left: on ? 8 : 0 })
      if (call.body!.code === '000000') return refuse('sign_in_setup_expired', 409)
      if (call.body!.code === '111111') return refuse('sign_in_code_wrong', 400)
      on = true
      return json({ recovery_codes: recovery })
    })
    // Without an answer of the server it is not known whether it is on.
    expect(toggle()).toBeDisabled()
    await waitFor(() => expect(toggle()).toBeEnabled())
    fireEvent.click(toggle())
    expect(await screen.findByRole('dialog', { name: '打开登录验证码' })).toBeInTheDocument()
    expect(await screen.findByTestId('secret')).toHaveTextContent('JBSW Y3DP EHPK 3PX1')
    expect(screen.getByRole('img', { name: '验证器 App 要扫的码' })).toBeInTheDocument()
    // What it changes for scripts is said before it is on.
    expect(screen.getByText('打开后，脚本要改用 API 令牌，别的浏览器要重新登录。')).toBeInTheDocument()
    const field = screen.getByLabelText('App 里现在显示的 6 位数字')
    const send = (code: string) => { fireEvent.change(field, { target: { value: code } }); fireEvent.click(screen.getByRole('button', { name: '下一步' })) }
    send('111111')
    expect(await screen.findByRole('alert')).toHaveTextContent('验证码不对')
    send('000000')
    await waitFor(() => expect(screen.getByTestId('secret')).toHaveTextContent('3PX2'))
    expect(screen.getByRole('alert')).toHaveTextContent('请重新扫')
    send('482913')
    const codes = await screen.findByRole('list', { name: '恢复码' })
    expect(within(codes).getAllByRole('listitem').map(item => item.textContent)).toEqual(recovery)
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.getByRole('list', { name: '恢复码' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '我已存好' }))
    await waitFor(() => expect(toggle()).toBeChecked())
    expect(screen.getByText('已打开，还剩 8 个恢复码。')).toBeInTheDocument()
    expect(onClose).not.toHaveBeenCalled()
  })

  it('turns off only with a code, and Escape goes back to the settings first', async () => {
    let on = true
    const { calls, onClose } = open(call => {
      if (call.path !== path) return undefined
      if (call.method === 'GET') return json({ enabled: on, recovery_codes_left: 3 })
      if (call.body!.code !== 'P9TC-HW4N') return refuse('sign_in_code_wrong', 400)
      on = false
      return json(null, 204)
    })
    await waitFor(() => expect(toggle()).toBeChecked())
    fireEvent.click(toggle())
    expect(screen.getByRole('dialog', { name: '关闭登录验证码' })).toBeInTheDocument()
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.getByRole('dialog', { name: '设置' })).toBeInTheDocument()
    expect(onClose).not.toHaveBeenCalled()
    await waitFor(() => expect(toggle()).toBeChecked())
    fireEvent.click(toggle())
    fireEvent.click(screen.getByRole('button', { name: '手机不在身边，用恢复码' }))
    for (const code of ['7KQM-2XRD', 'P9TC-HW4N']) {
      fireEvent.change(screen.getByLabelText('恢复码'), { target: { value: code } })
      fireEvent.click(screen.getByRole('button', { name: '关闭' }))
      if (code === '7KQM-2XRD') expect(await screen.findByRole('alert')).toHaveTextContent('恢复码不对')
    }
    await waitFor(() => expect(toggle()).not.toBeChecked())
    expect(calls.filter(call => call.method === 'DELETE')).toHaveLength(2)
  })
})
