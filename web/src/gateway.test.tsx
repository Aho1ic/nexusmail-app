import { render, screen, fireEvent, renderHook, act, cleanup, waitFor, within } from '@testing-library/react'
import { describe, expect, afterEach, it, vi } from 'vitest'
import { TtlRing } from './components/gateway/TtlRing'
import { TempMailboxCard } from './components/gateway/TempMailboxCard'
import { TempMessageList } from './components/gateway/TempMessageList'
import { ExpiryBanner } from './components/gateway/ExpiryBanner'
import { OtpChip } from './components/OtpChip'
import { useCountdown, setServerSkew } from './hooks/useCountdown'
import { ShareDialog } from './components/gateway/ShareDialog'
import { DomainPoolPanel } from './components/gateway/DomainPoolPanel'
import { PolicyEditor } from './components/gateway/PolicyEditor'
import { CreateMailboxDialog } from './components/gateway/CreateMailboxDialog'
import { AddDomainDialog } from './components/gateway/AddDomainDialog'
import { APIError } from './lib/api'
import type { MailPolicy, TempDomain } from './types'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('TtlRing', () => {
  it('renders infinity symbol when pinned', () => {
    render(<TtlRing remainingSeconds={null} isPinned={true} />)
    expect(screen.getByText('∞')).toBeInTheDocument()
  })

  it('renders minutes and seconds countdown when not pinned', () => {
    render(<TtlRing remainingSeconds={1500} isPinned={false} />)
    expect(screen.getByText('25:00')).toBeInTheDocument()
  })
})

describe('ExpiryBanner', () => {
  it('renders critical warning when under 60 seconds', () => {
    const onExtend = vi.fn()
    render(<ExpiryBanner remainingSeconds={45} isPinned={false} onExtend={onExtend} />)
    expect(screen.getByText(/不足 1 分钟/)).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /立即续期/ }))
    expect(onExtend).toHaveBeenCalled()
  })

  it('renders 5 min warning and stays hidden when above 300s', () => {
    const { container, rerender } = render(
      <ExpiryBanner remainingSeconds={600} isPinned={false} onExtend={vi.fn()} />
    )
    expect(container.firstChild).toBeNull()

    rerender(<ExpiryBanner remainingSeconds={200} isPinned={false} onExtend={vi.fn()} />)
    expect(screen.getByText(/5 分钟内过期/)).toBeInTheDocument()
  })
})

describe('OtpChip', () => {
  it('renders compact code and triggers copy', async () => {
    const onNotice = vi.fn()
    render(<OtpChip code="882211" compact onNotice={onNotice} />)
    expect(screen.getByText('882211')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /882211/ }))
    await vi.waitFor(() => expect(onNotice).toHaveBeenCalled())
  })

  // A page served over plain http has no clipboard, and the older way can be refused too.
  it('selects the code when it cannot be copied', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true })
    document.execCommand = vi.fn(() => false)
    const onNotice = vi.fn()
    render(<OtpChip code="882211" onNotice={onNotice} />)
    fireEvent.click(screen.getByRole('button', { name: /882211/ }))
    await vi.waitFor(() => expect(onNotice).toHaveBeenCalledWith('复制失败，验证码为 882211，已在页面上选中'))
    expect(window.getSelection()?.toString()).toBe('882211')
  })
})

describe('useCountdown hook', () => {
  it('formats pinned as infinity', () => {
    const { result } = renderHook(() => useCountdown(null))
    expect(result.current.isPinned).toBe(true)
    expect(result.current.formatted).toBe('∞')
  })

  it('calculates countdown accurately with server skew', () => {
    // Real Date.now() drifts between the skew set and the hook read, which makes
    // a sub-second boundary flaky; freeze the clock so the math is exact.
    vi.useFakeTimers()
    try {
      const base = 1_700_000_000_000
      vi.setSystemTime(base)
      setServerSkew(base + 5_000) // server clock 5s ahead
      const expiresAt = base + 5_000 + 125_000 // 2m 5s after skewed now
      const { result } = renderHook(() => useCountdown(expiresAt))
      expect(result.current.isPinned).toBe(false)
      expect(result.current.formatted).toBe('2:05')
    } finally {
      vi.useRealTimers()
      setServerSkew(Date.now()) // restore live-clock skew
    }
  })
})

describe('DomainPoolPanel', () => {
  const domains: TempDomain[] = [
    {
      id: 1,
      domain: 'test.com',
      base_domain: 'test.com',
      kind: 'exact',
      ingress: 'direct',
      status: 'active',
      supports_single: true,
      supports_wildcard: false,
      catch_all: true,
      mx_hosts_json: '[]',
      consecutive_failures: 0,
      created_at: Date.now(),
      updated_at: Date.now(),
    },
  ]

  it('renders domain card with status badge and actions', () => {
    const onCheck = vi.fn()
    render(
      <DomainPoolPanel
        domains={domains}
        loading={false}
        onAddDomain={vi.fn()}
        onCheckDomain={onCheck}
        onToggleStatus={vi.fn()}
        onDeleteDomain={vi.fn()}
      />
    )
    expect(screen.getByText('test.com')).toBeInTheDocument()
    expect(screen.getByText('active')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /立即巡检/ }))
    expect(onCheck).toHaveBeenCalledWith(1)
  })
})

describe('ShareDialog', () => {
  it('submits TTL and displays one-time plain URL', async () => {
    const onCreateShare = vi.fn().mockResolvedValue('https://mail.org/s/plain-token-123')
    render(
      <ShareDialog
        kind="temp_message"
        targetID={42}
        onClose={vi.fn()}
        onCreateShare={onCreateShare}
        onNotice={vi.fn()}
      />
    )

    fireEvent.click(screen.getByRole('button', { name: '生成链接' }))
    expect(onCreateShare).toHaveBeenCalledWith('temp_message', 42, 24)

    expect(await screen.findByDisplayValue('https://mail.org/s/plain-token-123')).toBeInTheDocument()
  })

  // A link with no expiry stays public until someone remembers to revoke it, so
  // choosing one is stated and confirmed rather than taken from a dropdown silently.
  it('says what a link without expiry means and asks before creating one', async () => {
    const onCreateShare = vi.fn().mockResolvedValue('https://mail.org/s/forever')
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
    render(<ShareDialog kind="temp_mailbox" targetID={7} onClose={vi.fn()} onCreateShare={onCreateShare} onNotice={vi.fn()} />)

    fireEvent.change(screen.getByLabelText('有效时长'), { target: { value: '0' } })
    expect(screen.getByText(/不会自动失效/)).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '生成链接' }))
    expect(confirm).toHaveBeenCalledTimes(1)
    expect(onCreateShare).not.toHaveBeenCalled()

    confirm.mockReturnValue(true)
    fireEvent.click(screen.getByRole('button', { name: '生成链接' }))
    await waitFor(() => expect(onCreateShare).toHaveBeenCalledWith('temp_mailbox', 7, undefined))
  })
})

// The three gateway dialogs were hand-rolled overlays: no dialog role, no Escape, no
// focus containment. They now share the Dialog every other modal uses.
describe('gateway dialogs', () => {
  const domain = (id: number, name: string, status: TempDomain['status']): TempDomain => ({
    id, domain: name, base_domain: name, kind: 'exact', ingress: 'direct', status,
    supports_single: true, supports_wildcard: false, catch_all: false, mx_hosts_json: '[]',
    consecutive_failures: 0, created_at: 0, updated_at: 0,
  })

  const dialogs: Record<string, (onClose: () => void) => React.ReactElement> = {
    '新建临时邮箱': onClose => <CreateMailboxDialog domains={[domain(1, 'a.example', 'active')]} onClose={onClose} onCreate={vi.fn()} />,
    '添加入站域名': onClose => <AddDomainDialog onClose={onClose} onAdd={vi.fn()} onFetchDNS={vi.fn()} />,
    '分享此邮箱': onClose => <ShareDialog kind="temp_mailbox" targetID={1} onClose={onClose} onCreateShare={vi.fn()} onNotice={vi.fn()} />,
  }

  for (const [label, renderDialog] of Object.entries(dialogs)) {
    it(`announces ${label} as a modal dialog and closes it on Escape`, () => {
      const onClose = vi.fn()
      render(renderDialog(onClose))
      const dialog = screen.getByRole('dialog', { name: label })
      expect(dialog).toHaveAttribute('aria-modal', 'true')
      fireEvent.keyDown(window, { key: 'Escape' })
      expect(onClose).toHaveBeenCalledTimes(1)
    })
  }

  it('preselects an active domain, never a disabled one, and creates with it', async () => {
    const onCreate = vi.fn(async () => undefined)
    render(<CreateMailboxDialog domains={[domain(1, 'old.example', 'disabled'), domain(2, 'live.example', 'active')]} onClose={vi.fn()} onCreate={onCreate} />)

    const select = screen.getByLabelText('目标域名') as HTMLSelectElement
    expect(select.value).toBe('2')
    fireEvent.click(screen.getByRole('button', { name: '确认创建' }))

    await waitFor(() => expect(onCreate).toHaveBeenCalledTimes(1))
    expect((onCreate.mock.calls[0] as unknown as [{ domain_id?: number }])[0].domain_id).toBe(2)
  })

  it('moves the selection off a domain that is disabled while the dialog is open', async () => {
    const onCreate = vi.fn(async () => undefined)
    const view = render(<CreateMailboxDialog domains={[domain(1, 'first.example', 'active'), domain(2, 'second.example', 'active')]} onClose={vi.fn()} onCreate={onCreate} />)
    expect((screen.getByLabelText('目标域名') as HTMLSelectElement).value).toBe('1')

    view.rerender(<CreateMailboxDialog domains={[domain(1, 'first.example', 'disabled'), domain(2, 'second.example', 'active')]} onClose={vi.fn()} onCreate={onCreate} />)
    expect((screen.getByLabelText('目标域名') as HTMLSelectElement).value).toBe('2')

    fireEvent.click(screen.getByRole('button', { name: '确认创建' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalledTimes(1))
    expect((onCreate.mock.calls[0] as unknown as [{ domain_id?: number }])[0].domain_id).toBe(2)
  })
})

describe('PolicyEditor', () => {
  const savedPolicy: MailPolicy = {
    id: 3, name: '推送验证码', enabled: true, position: 1,
    condition_mode: 'all',
    conditions_json: [{ field: 'has_otp', operator: 'equals', value: 'true' }],
    actions_json: [{ id: 'act-1', type: 'webhook', config: { url: 'https://hook.example' } }],
    stop_on_match: false, revision: 2, secret_configured: true,
    created_at: Date.now(), updated_at: Date.now(),
  }

  it('disables the forward action without a connected account and never backfills secrets', () => {
    render(
      <PolicyEditor
        policies={[savedPolicy]}
        messages={[]}
        accounts={[]}
        loading={false}
        onSavePolicy={vi.fn()}
        onDeletePolicy={vi.fn()}
        onTestPolicy={vi.fn()}
        onNotice={vi.fn()}
      />
    )
    fireEvent.click(screen.getByRole('button', { name: '编辑策略 推送验证码' }))
    expect(screen.getByRole('button', { name: '+ 转发' })).toBeDisabled()
    const secretInput = screen.getByLabelText('动作 1 HMAC 密钥')
    expect(secretInput).toHaveValue('')
    expect(secretInput).toHaveAttribute('placeholder', 'HMAC 密钥 (留空不覆盖)')
    expect(screen.getByDisplayValue('https://hook.example')).toBeInTheDocument()
  })

  it('omits the secrets map when secret fields stay empty on save', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    render(
      <PolicyEditor
        policies={[savedPolicy]}
        messages={[]}
        accounts={[{ id: 1, email: 'mail@example.com', display_name: 'x', provider: 'qq', status: 'connected' }]}
        loading={false}
        onSavePolicy={onSave}
        onDeletePolicy={vi.fn()}
        onTestPolicy={vi.fn()}
        onNotice={vi.fn()}
      />
    )
    fireEvent.click(screen.getByRole('button', { name: '编辑策略 推送验证码' }))
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
    const [input, existing] = onSave.mock.calls[0]
    expect(input.name).toBe('推送验证码')
    expect(input.secrets).toBeUndefined()
    expect(input.actions_json[0].config.url).toBe('https://hook.example')
    expect(existing).toBe(savedPolicy)
  })

  it('blocks saving a forward action without a target account', async () => {
    const onSave = vi.fn()
    render(
      <PolicyEditor
        policies={[]}
        messages={[]}
        accounts={[{ id: 1, email: 'mail@example.com', display_name: 'x', provider: 'qq', status: 'connected' }]}
        loading={false}
        onSavePolicy={onSave}
        onDeletePolicy={vi.fn()}
        onTestPolicy={vi.fn()}
        onNotice={vi.fn()}
      />
    )
    fireEvent.click(screen.getByRole('button', { name: /新建策略/ }))
    fireEvent.change(screen.getByPlaceholderText('例如：收到验证码即推送'), { target: { value: '转发规则' } })
    fireEvent.click(screen.getByRole('button', { name: '+ 转发' }))
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    await vi.waitFor(() =>
      expect(screen.getByRole('alert')).toHaveTextContent('转发动作必须选择已连接的主邮箱账户'),
    )
    expect(onSave).not.toHaveBeenCalled()
  })

  // The server stores chat_ids as []int64. Non-numeric entries used to be dropped by a
  // silent filter, so a typo saved a policy that notified nobody.
  it('refuses a Telegram chat id that is not an integer instead of dropping it', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    render(
      <PolicyEditor policies={[]} messages={[]} accounts={[]} loading={false}
        onSavePolicy={onSave} onDeletePolicy={vi.fn()} onTestPolicy={vi.fn()} onNotice={vi.fn()} />
    )
    fireEvent.click(screen.getByRole('button', { name: /新建策略/ }))
    fireEvent.change(screen.getByPlaceholderText('例如：收到验证码即推送'), { target: { value: '电报提醒' } })
    fireEvent.click(screen.getByRole('button', { name: '+ Telegram' }))
    fireEvent.change(screen.getByLabelText('动作 1 Chat ID'), { target: { value: '-1001234567890, @mychannel' } })
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))

    await vi.waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('@mychannel'))
    expect(screen.getByLabelText('动作 1 Chat ID')).toHaveAttribute('aria-invalid', 'true')
    expect(onSave).not.toHaveBeenCalled()

    fireEvent.change(screen.getByLabelText('动作 1 Chat ID'), { target: { value: '-1001234567890, 42' } })
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
    expect(onSave.mock.calls[0][0].actions_json[0].config.chat_ids).toEqual([-1001234567890, 42])
  })

  // A condition added and never filled in was saved as it was, and "contains nothing" matched every message: a forward
  // action behind it sent all of them on.
  it('refuses a condition without a value', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    render(
      <PolicyEditor policies={[]} messages={[]} accounts={[]} loading={false}
        onSavePolicy={onSave} onDeletePolicy={vi.fn()} onTestPolicy={vi.fn()} onNotice={vi.fn()} />
    )
    fireEvent.click(screen.getByRole('button', { name: /新建策略/ }))
    fireEvent.change(screen.getByPlaceholderText('例如：收到验证码即推送'), { target: { value: '转发账单' } })
    fireEvent.click(screen.getByRole('button', { name: '+ 添加条件' }))
    fireEvent.change(screen.getByLabelText('条件 1 匹配值'), { target: { value: ' ' } })
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('条件 1 还没有填匹配值。填上要匹配的内容，或者删掉这个条件。')
    expect(screen.getByLabelText('条件 1 匹配值')).toHaveAttribute('aria-invalid', 'true')

    fireEvent.change(screen.getByLabelText('条件 1 字段'), { target: { value: 'has_attachments' } })
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('条件 1「含附件」要填 true 或 false')
    expect(onSave).not.toHaveBeenCalled()

    fireEvent.change(screen.getByLabelText('条件 1 匹配值'), { target: { value: 'true' } })
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
  })

  it('explains a refused plain-http webhook and points out a stored one', async () => {
    const onSave = vi.fn().mockRejectedValue(new APIError(400, 'webhook_url_insecure', 'a webhook to a public address must use https'))
    const stored = (id: number, url: string): MailPolicy => ({ ...savedPolicy, id, name: `策略 ${id}`, actions_json: [{ id: 'act-1', type: 'webhook', config: { url } }] })
    render(
      <PolicyEditor policies={[stored(1, 'http://hook.example/x'), stored(2, 'http://192.168.1.20:5678/x'), stored(3, 'http://n8n:5678/x'), stored(4, 'https://hook.example/x')]} messages={[]} accounts={[]} loading={false}
        onSavePolicy={onSave} onDeletePolicy={vi.fn()} onTestPolicy={vi.fn()} onNotice={vi.fn()} />
    )
    // Only the one that crosses the internet: a service in the same network has no certificate to use.
    expect(screen.getAllByText('Webhook 用的是明文 http，验证码和正文会不加密地传出，请改成 https。')).toHaveLength(1)

    fireEvent.click(screen.getByRole('button', { name: '编辑策略 策略 4' }))
    fireEvent.change(screen.getByLabelText('动作 1 URL'), { target: { value: 'http://hook.example/x' } })
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Webhook 发往公网地址必须用 https，否则验证码和正文会明文传出。')
  })

  it('points out a stored policy whose condition was never filled in', () => {
    const blank = { field: 'subject', operator: 'contains', value: '' } as const
    render(
      <PolicyEditor policies={[
        { ...savedPolicy, id: 1, conditions_json: [blank] },
        // The filled one still decides, so this policy goes on working.
        { ...savedPolicy, id: 2, conditions_json: [{ field: 'from_domain', operator: 'equals', value: 'bank.example' }, blank] },
        { ...savedPolicy, id: 3, conditions_json: [{ field: 'has_otp', operator: 'equals', value: '' }] },
      ]} messages={[]} accounts={[]} loading={false}
        onSavePolicy={vi.fn()} onDeletePolicy={vi.fn()} onTestPolicy={vi.fn()} onNotice={vi.fn()} />
    )
    expect(screen.getAllByText('条件没有填匹配值，这条策略不会命中任何来信。')).toHaveLength(1)
    expect(screen.getAllByText('有条件没有填匹配值。填上要匹配的内容，或者删掉这个条件。')).toHaveLength(1)
  })

  it('asks before deleting a policy and reports a failed delete', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
    const onDelete = vi.fn().mockRejectedValue(new Error('策略不存在'))
    const onNotice = vi.fn()
    render(
      <PolicyEditor policies={[savedPolicy]} messages={[]} accounts={[]} loading={false}
        onSavePolicy={vi.fn()} onDeletePolicy={onDelete} onTestPolicy={vi.fn()} onNotice={onNotice} />
    )

    fireEvent.click(screen.getByRole('button', { name: '删除策略 推送验证码' }))
    expect(confirm).toHaveBeenCalledWith(expect.stringContaining('推送验证码'))
    expect(onDelete).not.toHaveBeenCalled()

    confirm.mockReturnValue(true)
    fireEvent.click(screen.getByRole('button', { name: '删除策略 推送验证码' }))
    await vi.waitFor(() => expect(onNotice).toHaveBeenCalledWith(expect.stringContaining('策略不存在')))
    expect(onDelete).toHaveBeenCalledWith(3)
  })

  it('requires an HMAC secret when signing a brand-new webhook', async () => {
    const onSave = vi.fn()
    render(
      <PolicyEditor
        policies={[]}
        messages={[]}
        accounts={[]}
        loading={false}
        onSavePolicy={onSave}
        onDeletePolicy={vi.fn()}
        onTestPolicy={vi.fn()}
        onNotice={vi.fn()}
      />
    )
    fireEvent.click(screen.getByRole('button', { name: /新建策略/ }))
    fireEvent.change(screen.getByPlaceholderText('例如：收到验证码即推送'), { target: { value: '签名推送' } })
    fireEvent.click(screen.getByRole('button', { name: '+ Webhook' }))
    fireEvent.change(screen.getByLabelText('动作 1 URL'), { target: { value: 'https://hook.example' } })
    fireEvent.click(screen.getByText('启用 HMAC-SHA256 签名头 (X-Nexus-Signature)'))
    fireEvent.click(screen.getByRole('button', { name: '创建策略' }))
    await vi.waitFor(() =>
      expect(screen.getByRole('alert')).toHaveTextContent('启用签名必须提供 HMAC 密钥'),
    )
    expect(onSave).not.toHaveBeenCalled()
  })
})
describe('TempMailboxCard', () => {
  const sampleSummary = {
    mailbox: {
      id: 1,
      domain_id: 1,
      local_part: 'test-temp',
      address: 'test-temp@example.com',
      source: 'manual' as const,
      label: '',
      expires_at: Date.now() + 1800000,
      extend_count: 0,
      created_at: Date.now(),
      updated_at: Date.now(),
    },
    message_count: 5,
    unread_count: 2,
  }

  it('renders full address and top-right pin button', () => {
    const onTogglePin = vi.fn()
    render(
      <TempMailboxCard
        summary={sampleSummary}
        onExtend={vi.fn()}
        onTogglePin={onTogglePin}
        onDelete={vi.fn()}
        onShare={vi.fn()}
        onNotice={vi.fn()}
      />
    )
    expect(screen.getByText('test-temp@example.com')).toBeInTheDocument()
    const pinBtn = screen.getByRole('button', { name: '设为长期保留' })
    expect(pinBtn).toBeInTheDocument()
    fireEvent.click(pinBtn)
    expect(onTogglePin).toHaveBeenCalledWith(1, false, expect.any(Number))
  })

  // A pinned mailbox has no expiry. The server now sends that as an explicit null,
  // but it shipped as an omitted field (Go omitempty), and the card only recognised
  // the null form — a pinned mailbox from the server rendered as unpinned and its
  // toggle pinned it again, so unpinning was unreachable. Both forms are pinned.
  const pinnedShapes: [string, typeof sampleSummary.mailbox | Omit<typeof sampleSummary.mailbox, 'expires_at'>][] = [
    ['expires_at: null', { ...sampleSummary.mailbox, expires_at: null as unknown as number }],
    ['expires_at omitted', (({ expires_at: _omitted, ...rest }) => rest)(sampleSummary.mailbox)],
  ]

  for (const [shape, mailbox] of pinnedShapes) {
    it(`renders a pinned mailbox (${shape}) as pinned and unpins it`, () => {
      const onTogglePin = vi.fn()
      render(
        <TempMailboxCard
          summary={{ ...sampleSummary, mailbox }}
          onExtend={vi.fn()}
          onTogglePin={onTogglePin}
          onDelete={vi.fn()}
          onShare={vi.fn()}
          onNotice={vi.fn()}
        />
      )
      expect(screen.getByText('∞')).toBeInTheDocument()
      expect(screen.getByText('长期有效')).toBeInTheDocument()
      expect(screen.queryByRole('button', { name: '点击延长有效时间 30 分钟' })).not.toBeInTheDocument()
      const unpinBtn = screen.getByRole('button', { name: '取消长期保留' })
      fireEvent.click(unpinBtn)
      expect(onTogglePin).toHaveBeenCalledWith(1, true, undefined)
    })
  }
})

describe('TempMessageList', () => {
  it('renders OTP capsule button and copies code without selecting row', async () => {
    const onSelect = vi.fn()
    const onNotice = vi.fn()
    const sampleMessage = {
      id: 10,
      mailbox_id: 1,
      dedupe_key: 'dk1',
      envelope_from: 'auth@ms.com',
      from: '[]',
      sender: 'Microsoft 安全团队',
      recipients: 'test@example.com',
      subject: '您的安全代码',
      snippet: '代码 128525',
      body_text: '安全代码: 128525',
      body_html: '',
      otp_code: '128525',
      attachments_json: '[]',
      has_attachments: false,
      size_bytes: 100,
      ingress: 'webhook' as const,
      is_read: false,
      loop_detected: false,
      received_at: Date.now(),
      created_at: Date.now(),
    }

    render(
      <TempMessageList
        messages={[sampleMessage]}
        selected={null}
        loading={false}
        query=""
        onQueryChange={vi.fn()}
        onRefresh={vi.fn()}
        onSelect={onSelect}
        onNotice={onNotice}
      />
    )

    const otpBtn = screen.getByRole('button', { name: '复制验证码 128525' })
    expect(otpBtn).toBeInTheDocument()
    fireEvent.click(otpBtn)
    await vi.waitFor(() => expect(onNotice).toHaveBeenCalled())
    expect(onSelect).not.toHaveBeenCalled()
  })

  // The rows were clickable divs: unreachable by Tab and invisible to a screen reader
  // as controls. Each row now opens through a real button, and the code chip stays a
  // separate button rather than one nested inside it.
  it('opens a message through a keyboard-reachable button', () => {
    const onSelect = vi.fn()
    const sampleMessage = {
      id: 11, mailbox_id: 1, envelope_from: 'a@b.c', from: '[]', sender: 'Robot', recipients: 'x@y.z',
      subject: '登录提醒', snippet: '有人登录', attachments_json: '[]', has_attachments: false, size_bytes: 1,
      ingress: 'webhook' as const, is_read: true, loop_detected: false, received_at: Date.now(), created_at: Date.now(), otp_code: '654321',
    }
    render(<TempMessageList messages={[sampleMessage]} selected={null} loading={false} query="" onQueryChange={vi.fn()} onRefresh={vi.fn()} onSelect={onSelect} onNotice={vi.fn()} />)

    const open = screen.getByRole('button', { name: '登录提醒' })
    expect(open.tagName).toBe('BUTTON')
    expect(screen.getByRole('heading', { level: 3, name: '登录提醒' })).toContainElement(open)
    expect(open).not.toContainElement(screen.getByRole('button', { name: '复制验证码 654321' }))
    fireEvent.click(open)
    expect(onSelect).toHaveBeenCalledWith(sampleMessage)
  })

  it('shows a load failure with a retry instead of the empty state', () => {
    const onRetry = vi.fn()
    render(<TempMessageList messages={[]} selected={null} loading={false} error="网络错误" onRetry={onRetry} query="" onQueryChange={vi.fn()} onRefresh={vi.fn()} onSelect={vi.fn()} onNotice={vi.fn()} />)

    expect(screen.getByRole('alert')).toHaveTextContent('网络错误')
    expect(screen.queryByText('暂无收到的临时邮件')).not.toBeInTheDocument()
    fireEvent.click(within(screen.getByRole('alert')).getByRole('button', { name: '重试' }))
    expect(onRetry).toHaveBeenCalledTimes(1)
  })
})
