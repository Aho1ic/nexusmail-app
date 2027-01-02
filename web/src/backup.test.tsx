import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { SettingsDialog } from './components/SettingsDialog'
import { defaultPreferences, restoredPreferences, type Preferences } from './lib/preferences'
import type { BackupPlan } from './types'

// The backup of a server's accounts and settings, and putting one back.

const none = { added: 0, kept: 0, left_out: 0 }
const mailbox = (backup_id: number, name: string, provider: string, added: boolean, sign_in_again = false) => ({ backup_id, id: added ? 0 : backup_id + 10, email: `${backup_id}@example.com`, name, provider, added, sign_in_again })
const plan: BackupPlan = {
  created_at: Date.UTC(2027, 0, 2, 9, 40), has_preferences: true,
  accounts: [mailbox(1, '工作邮箱', 'qq', true), mailbox(2, '个人邮箱', 'gmail', true, true), mailbox(3, '', 'outlook', false)],
  oauth_clients: none, domains: none, policies: { added: 4, kept: 1, left_out: 0 }, push_targets: { added: 2, kept: 0, left_out: 1 },
}

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}
const refuse = (code: string, status = 400) => json({ error: { code, message: code } }, status)

afterEach(cleanup)
beforeEach(() => { sessionStorage.clear(); localStorage.clear(); vi.unstubAllGlobals() })

function open(reply: (path: string, init?: RequestInit) => Response | undefined, preferences: Preferences = defaultPreferences) {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => reply(String(input), init) ?? json({})))
  const onChange = vi.fn(), onRestored = vi.fn()
  render(<SettingsDialog preferences={preferences} accounts={[]} onChange={onChange} onClose={() => undefined} onAddAccount={() => undefined}
    onRenewAccount={() => undefined} onDeleted={() => undefined} onRestored={onRestored} onLogout={() => undefined} />)
  return { onChange, onRestored }
}

describe('exporting a backup', () => {
  it('says what is in it, and asks for a passphrase twice and for the API key', async () => {
    const saved: string[] = [], asked: Record<string, unknown>[] = []
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:backup', revokeObjectURL: () => undefined }))
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download) })
    const preferences = { ...defaultPreferences, signatures: { '1': '此致' } }
    open((path, init) => {
      if (path !== '/api/v1/backup') return undefined
      if (!init?.method) return json({ accounts: 3, oauth_clients: 0, domains: 1, policies: 4, push_targets: 2 })
      asked.push(JSON.parse(String(init.body)))
      return asked.length === 1 ? refuse('invalid_api_key') : new Response('NEXUSMAIL BACKUP 1')
    }, preferences)
    fireEvent.click(screen.getByRole('button', { name: '导出' }))
    await screen.findByText('3 个，含登录凭据')
    expect(within(screen.getByRole('list', { name: '备份里有' })).getAllByRole('listitem').map(item => item.textContent))
      .toEqual(['邮箱账户3 个，含登录凭据', '临时邮箱规则4 条', '推送目标2 个', '临时域名1 个', '签名、颜色、标签这个浏览器里的'])
    const submit = screen.getByRole('button', { name: '导出' })
    const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
    type('主 API Key', 'k'.repeat(32)); type('备份口令', '九个字不够九个字'); type('再输一次', '九个字不够九个字')
    expect(submit).toBeDisabled()
    type('备份口令', 'three short words')
    expect(submit).toBeDisabled()
    expect(screen.getByLabelText('再输一次')).toHaveAttribute('aria-invalid', 'true')
    type('再输一次', 'three short words')
    fireEvent.click(submit)
    expect(await screen.findByRole('alert')).toHaveTextContent('主 API Key 不对')
    fireEvent.click(submit)
    await waitFor(() => expect(saved).toHaveLength(1))
    expect(saved[0]).toMatch(/^nexusmail-\d{8}\.backup$/)
    expect(asked[1]).toEqual({ api_key: 'k'.repeat(32), passphrase: 'three short words', preferences })
    expect(await screen.findByRole('status')).toHaveTextContent(`已存成 ${saved[0]}。`)
    click.mockRestore()
  })
})

describe('restoring a backup', () => {
  const choose = () => fireEvent.change(screen.getByLabelText('备份文件'), { target: { files: [new File(['x'], 'nexusmail-20270102.backup')] } })
  const lines = (name: string) => within(screen.getByRole('list', { name })).getAllByRole('listitem').map(item => item.textContent)

  it('shows what it will do before it does it', async () => {
    const sent: { path: string; passphrase: FormDataEntryValue | null }[] = []
    let problem = 'backup_passphrase_wrong'
    const { onChange, onRestored } = open((path, init) => {
      if (!path.startsWith('/api/v1/backup/')) return undefined
      sent.push({ path, passphrase: (init!.body as FormData).get('passphrase') })
      if (problem) return refuse(problem)
      return json(path.endsWith('/preview') ? plan : { ...plan, accounts: plan.accounts.map(item => ({ ...item, id: item.backup_id + 10 })), preferences: { signatures: { '1': '此致' }, accountTags: { '3': '学校' } } })
    })
    choose()
    expect(screen.getByRole('dialog', { name: '从备份恢复' })).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('备份口令'), { target: { value: 'three short words' } })
    fireEvent.click(screen.getByRole('button', { name: '打开' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('口令不对，或者文件坏了。')
    problem = ''
    fireEvent.click(screen.getByRole('button', { name: '打开' }))
    await screen.findByText('会加上')
    expect(lines('会加上')).toEqual(['工作邮箱 · QQ新增', '个人邮箱 · Gmail新增', '4 条规则、2 个推送目标新增', '签名、颜色、标签补上缺的'])
    expect(lines('不会动')).toEqual(['3@example.com · Outlook这里已经有了', '1 条规则这里已经有了'])
    expect(lines('恢复后要你做')).toEqual(['个人邮箱 重新登录一次这里的客户端 ID 不同', '重新添加 1 个推送目标这里放不进来'])
    expect(sent.every(item => item.path.endsWith('/preview'))).toBe(true)
    problem = 'internal_error'
    fireEvent.click(screen.getByRole('button', { name: '恢复' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('再点一次会接着做')
    expect(onRestored).not.toHaveBeenCalled()
    problem = ''
    fireEvent.click(screen.getByRole('button', { name: '恢复' }))
    expect(await screen.findByRole('status')).toHaveTextContent('已恢复：2 个邮箱、4 条规则、2 个推送目标。')
    expect(onRestored).toHaveBeenCalledOnce()
    expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ signatures: { '11': '此致' }, accountTags: { '13': '学校' } }))
    expect(sent.at(-1)).toEqual({ path: '/api/v1/backup/restore', passphrase: 'three short words' })
  })
})

describe('the settings a backup brings along', () => {
  const accounts = [{ backup_id: 2, id: 5, added: true }, { backup_id: 3, id: 1, added: false }]
  it('fills in what is missing and leaves what was set here', () => {
    const current = { ...defaultPreferences, textSize: 20, signatures: { '1': '这里的', '5': '从前那个 5 号的' }, accountColors: { '5': '#111111' }, pictureSenders: ['b@example.com'] }
    const patch = restoredPreferences(current, {
      textSize: 14, askBeforeLinks: false, rowActions: ['trash'], signatures: { '2': '备份里的', '3': '旧的' }, accountTags: { '3': '学校', '9': '没有了' }, pictureSenders: ['a@example.com', 'b@example.com'],
    }, accounts)
    expect(patch).not.toHaveProperty('textSize')
    expect(patch).toMatchObject({ askBeforeLinks: false, rowActions: ['trash'], accountTags: { '1': '学校' }, pictureSenders: ['a@example.com', 'b@example.com'] })
    expect(patch.signatures).toEqual({ '1': '这里的', '5': '备份里的' })
    expect(patch.accountColors).toEqual({})
  })
  it('takes nothing from what is no settings', () => {
    expect({ ...defaultPreferences, ...restoredPreferences(defaultPreferences, 'x', accounts) }).toEqual(defaultPreferences)
    expect({ ...defaultPreferences, ...restoredPreferences(defaultPreferences, { textSize: 900, signatures: [1] }, accounts) }).toEqual(defaultPreferences)
  })
})
