import { useState } from 'react'
import { Plus, Trash2, Play, ScrollText, Shield, X, Pencil } from 'lucide-react'
import { APIError } from '../../lib/api'
import { LoadError } from './LoadError'
import type { Account, MailPolicy, MailPolicyInput, PolicyAction, PolicyActionSecrets, PolicyCondition, TempMessage } from '../../types'

interface PolicyEditorProps {
  policies: MailPolicy[]
  messages: TempMessage[]
  accounts: Account[]
  loading: boolean
  error?: string
  onRetry?: () => void
  onSavePolicy: (input: MailPolicyInput, existing?: MailPolicy) => Promise<void>
  onDeletePolicy: (id: number) => Promise<void>
  onTestPolicy: (policyID: number, messageID: number) => Promise<{ matched: boolean; results: unknown[] }>
  // Shows what the policy did with the mail that matched it.
  onShowLog?: (policy: MailPolicy) => void
  onNotice: (text: string) => void
}

const FIELD_OPTIONS: { id: string; label: string }[] = [
  { id: 'from', label: '发件人' },
  { id: 'from_domain', label: '发件人域名' },
  { id: 'to', label: '收件地址' },
  { id: 'domain', label: '收件域名' },
  { id: 'subject', label: '主题' },
  { id: 'content', label: '正文' },
  { id: 'has_attachments', label: '含附件' },
  { id: 'has_otp', label: '含验证码' },
]

const OPERATOR_OPTIONS: { id: string; label: string }[] = [
  { id: 'contains', label: '包含' },
  { id: 'equals', label: '等于' },
  { id: 'starts_with', label: '开头是' },
  { id: 'ends_with', label: '结尾是' },
  { id: 'regex', label: '正则' },
]

type ActionDraft = {
  id: string
  type: 'webhook' | 'telegram' | 'forward'
  // Preserve unedited config keys (headers, timeout_ms, ...) across saves.
  raw: Record<string, unknown>
  url: string
  method: string
  bodyType: string
  body: string
  sign: boolean
  webhookSecret: string
  chatIDs: string
  message: string
  includeShareLink: boolean
  botToken: string
  accountID: string
  to: string
  mode: string
}

function draftFromAction(action: PolicyAction): ActionDraft {
  const config = (action.config ?? {}) as Record<string, unknown>
  const list = (v: unknown) => (Array.isArray(v) ? v.map(String).join(',') : '')
  return {
    id: action.id,
    type: action.type,
    raw: config,
    url: String(config.url ?? ''),
    method: String(config.method ?? 'POST'),
    bodyType: String(config.body_type ?? 'text'),
    body: String(config.body ?? ''),
    sign: Boolean(config.sign),
    webhookSecret: '',
    chatIDs: Array.isArray(config.chat_ids) ? config.chat_ids.map(String).join(',') : '',
    message: String(config.message ?? ''),
    includeShareLink: Boolean(config.include_share_link),
    botToken: '',
    accountID: config.account_id != null ? String(config.account_id) : '',
    to: list(config.to),
    mode: String(config.mode ?? 'attach_original'),
  }
}

function emptyAction(type: 'webhook' | 'telegram' | 'forward'): ActionDraft {
  return draftFromAction({ id: `act-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`, type, config: {} })
}

type EditorState = {
  editing: MailPolicy | null
  name: string
  enabled: boolean
  conditionMode: 'all' | 'any'
  stopOnMatch: boolean
  conditions: PolicyCondition[]
  actions: ActionDraft[]
}

function editorFromPolicy(policy: MailPolicy): EditorState {
  return {
    editing: policy,
    name: policy.name,
    enabled: policy.enabled,
    conditionMode: policy.condition_mode === 'any' ? 'any' : 'all',
    stopOnMatch: policy.stop_on_match,
    conditions: Array.isArray(policy.conditions_json) ? policy.conditions_json.map(c => ({ ...c })) : [],
    actions: Array.isArray(policy.actions_json) ? policy.actions_json.map(draftFromAction) : [],
  }
}

function emptyEditor(): EditorState {
  return { editing: null, name: '', enabled: true, conditionMode: 'all', stopOnMatch: false, conditions: [], actions: [] }
}

function splitList(value: string): string[] {
  return value.split(',').map(s => s.trim()).filter(Boolean)
}

// The server stores Telegram chat ids as []int64: a user or group id, negative for
// groups and channels (-100…). A @username is not one, and neither is a typo, so each
// entry is checked rather than silently dropped by a numeric filter — which used to
// save a policy that notified nobody.
function invalidChatID(value: string): string | undefined {
  return splitList(value).find(entry => !/^-?\d+$/.test(entry) || !Number.isSafeInteger(Number(entry)))
}

// A yes or no field takes true or false; every other one needs something to compare with. Left blank, "contains"
// matched every message there is.
const yesNoFields = ['has_attachments', 'has_otp']

function conditionProblem(condition: PolicyCondition, index: number): string {
  if (condition.value.trim()) return ''
  if (yesNoFields.includes(condition.field)) return `条件 ${index + 1}「${FIELD_OPTIONS.find(f => f.id === condition.field)?.label}」要填 true 或 false`
  return `条件 ${index + 1} 还没有填匹配值。填上要匹配的内容，或者删掉这个条件。`
}

// A policy stored before blank conditions were refused. The server no longer lets such a condition match by itself, so a
// policy with nothing else has stopped doing anything; the others go on by their filled conditions.
function blankConditionNote(policy: MailPolicy): string | null {
  if (!Array.isArray(policy.conditions_json)) return null
  const blank = policy.conditions_json.filter(c => !yesNoFields.includes(c.field) && !(c.value ?? '').trim()).length
  if (!blank) return null
  return blank === policy.conditions_json.length ? '条件没有填匹配值，这条策略不会命中任何来信。' : '有条件没有填匹配值。填上要匹配的内容，或者删掉这个条件。'
}

// The server refuses a new plain-http address on the internet; what was saved before keeps working and is pointed out.
// A name without a dot, .local or .lan and the private ranges stay on the owner's own network.
function hasPlainHTTPWebhook(policy: MailPolicy): boolean {
  if (!Array.isArray(policy.actions_json)) return false
  return policy.actions_json.some(action => {
    if (action.type !== 'webhook') return false
    try {
      const url = new URL(String(action.config?.url ?? ''))
      return url.protocol === 'http:' && !isLocalHost(url.hostname)
    } catch { return false }
  })
}

function isLocalHost(host: string): boolean {
  if (host.startsWith('[')) return /^\[(::1|f[cde])/i.test(host)
  return !host.includes('.') || /\.(local|lan|internal|home\.arpa)$/i.test(host) || /^(127|10|192\.168|169\.254|172\.(1[6-9]|2\d|3[01]))\./.test(host)
}

export function PolicyEditor({
  policies,
  messages,
  accounts,
  loading,
  error = '',
  onRetry,
  onSavePolicy,
  onDeletePolicy,
  onTestPolicy,
  onShowLog,
  onNotice,
}: PolicyEditorProps) {
  const [editor, setEditor] = useState<EditorState | null>(null)
  const [testResult, setTestResult] = useState<{ matched: boolean; results: unknown[] } | null>(null)
  const [saving, setSaving] = useState(false)
  const [formError, setFormError] = useState('')

  const connectedAccounts = accounts.filter(a => a.status === 'connected')

  function patch(partial: Partial<EditorState>) {
    setEditor(current => (current ? { ...current, ...partial } : current))
  }

  function patchAction(index: number, partial: Partial<ActionDraft>) {
    setEditor(current =>
      current ? { ...current, actions: current.actions.map((a, i) => (i === index ? { ...a, ...partial } : a)) } : current,
    )
  }

  function validate(state: EditorState): string {
    if (!state.name.trim()) return '策略名称不能为空'
    for (const [index, condition] of state.conditions.entries()) {
      const problem = conditionProblem(condition, index)
      if (problem) return problem
    }
    for (const action of state.actions) {
      if (action.type === 'webhook') {
        if (!action.url.trim()) return 'Webhook 动作必须填写 URL'
        // sign=true with neither a typed secret nor a stored seal would make the
        // backend silently drop the signature header instead of signing.
        if (action.sign && !action.webhookSecret.trim() && !state.editing?.secret_configured) {
          return '启用签名必须提供 HMAC 密钥'
        }
      }
      if (action.type === 'forward') {
        if (!action.accountID) return '转发动作必须选择已连接的主邮箱账户'
        if (!splitList(action.to).length) return '转发动作必须填写至少一个收件地址'
      }
      if (action.type === 'telegram') {
        if (!splitList(action.chatIDs).length) return 'Telegram 动作必须填写 Chat ID'
        const invalid = invalidChatID(action.chatIDs)
        if (invalid !== undefined) return `Telegram Chat ID 必须是整数（群组与频道为负数），无法识别：${invalid}`
      }
    }
    return ''
  }

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    if (!editor) return
    const error = validate(editor)
    setFormError(error)
    if (error) return
    setSaving(true)
    try {
      const actions: PolicyAction[] = editor.actions.map(a => {
        const config: Record<string, unknown> = { ...a.raw }
        if (a.type === 'webhook') {
          config.url = a.url.trim()
          config.method = a.method
          config.body_type = a.bodyType
          config.body = a.body
          config.sign = a.sign
        } else if (a.type === 'telegram') {
          // validate() has already refused anything that is not an integer.
          config.chat_ids = splitList(a.chatIDs).map(Number)
          config.message = a.message
          config.include_share_link = a.includeShareLink
        } else {
          config.account_id = Number(a.accountID)
          config.to = splitList(a.to)
          config.mode = a.mode
        }
        return { id: a.id, type: a.type, config }
      })

      // Secret inputs are never backfilled; an empty field means "keep the
      // stored secret", so the payload omits the secrets map entirely.
      const secrets: Record<string, PolicyActionSecrets> = {}
      for (const a of editor.actions) {
        if (a.type === 'webhook' && a.webhookSecret.trim()) {
          secrets[a.id] = { ...(secrets[a.id] ?? {}), webhook_secret: a.webhookSecret.trim() }
        }
        if (a.type === 'telegram' && a.botToken.trim()) {
          secrets[a.id] = { ...(secrets[a.id] ?? {}), bot_token: a.botToken.trim() }
        }
      }

      const input: MailPolicyInput = {
        name: editor.name.trim(),
        enabled: editor.enabled,
        condition_mode: editor.conditionMode,
        conditions_json: editor.conditions,
        actions_json: actions,
        stop_on_match: editor.stopOnMatch,
      }
      if (Object.keys(secrets).length > 0) input.secrets = secrets

      await onSavePolicy(input, editor.editing ?? undefined)
      setEditor(null)
      setFormError('')
    } catch (err) {
      setFormError(err instanceof APIError && err.code === 'webhook_url_insecure'
        ? 'Webhook 发往公网地址必须用 https，否则验证码和正文会明文传出。局域网里的服务要用 http 时，需在 .env 打开 NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS 并重启。'
        : err instanceof Error ? err.message : '保存策略失败')
    } finally {
      setSaving(false)
    }
  }

  async function handleDelete(policy: MailPolicy) {
    if (!window.confirm(`确定要删除策略「${policy.name}」吗？此操作不可撤销。`)) return
    try {
      await onDeletePolicy(policy.id)
    } catch (err) {
      onNotice(`删除策略失败：${err instanceof Error ? err.message : '未知错误'}`)
    }
  }

  return (
    <div className="flex h-full w-full flex-col overflow-y-auto bg-white/70 p-6 backdrop-blur-xl">
      <div className="flex items-center justify-between border-b border-black/5 pb-4">
        <div>
          <h2 className="font-serif text-2xl font-bold text-ink">自动化策略引擎</h2>
          <p className="mt-1 text-xs text-black/50">
            对进入网关的来信执行条件匹配、Webhook 推送、Telegram 提醒与邮件自动转发。
          </p>
        </div>
        <button
          type="button"
          onClick={() => {
            setEditor(emptyEditor())
            setTestResult(null)
            setFormError('')
          }}
          className="button-primary"
        >
          <Plus size={16} />
          <span>新建策略</span>
        </button>
      </div>

      {editor && (
        <form
          onSubmit={handleSubmit}
          className="mt-5 rounded-panel border border-pine/20 bg-white p-5 shadow-glass-high"
        >
          <div className="flex items-center justify-between border-b border-black/5 pb-3">
            <h3 className="font-serif text-base font-bold text-ink">
              {editor.editing ? `编辑策略：${editor.editing.name}` : '新建自动化策略'}
            </h3>
            <button
              type="button"
              onClick={() => setEditor(null)}
              className="rounded-lg p-1 text-black/40 hover:bg-paper hover:text-ink"
              aria-label="关闭编辑器"
            >
              <X size={16} />
            </button>
          </div>

          {formError && (
            <div role="alert" className="mt-3 rounded-xl bg-red-50 p-3 text-xs text-red-600">
              {formError}
            </div>
          )}

          <div className="mt-4 grid gap-4 md:grid-cols-2">
            <div>
              <label className="block text-xs font-semibold text-black/60">策略名称</label>
              <input
                type="text"
                value={editor.name}
                onChange={e => patch({ name: e.target.value })}
                placeholder="例如：收到验证码即推送"
                className="input mt-1"
              />
            </div>
            <div>
              <label className="block text-xs font-semibold text-black/60">条件组合方式</label>
              <select
                value={editor.conditionMode}
                onChange={e => patch({ conditionMode: e.target.value as 'all' | 'any' })}
                className="input mt-1"
              >
                <option value="all">全部命中 (AND)</option>
                <option value="any">任一命中 (OR)</option>
              </select>
            </div>
          </div>

          <div className="mt-5">
            <div className="flex items-center justify-between">
              <span className="text-xs font-bold uppercase tracking-wider text-black/50">匹配条件</span>
              <button
                type="button"
                onClick={() => patch({ conditions: [...editor.conditions, { field: 'subject', operator: 'contains', value: '' }] })}
                className="text-xs font-semibold text-pine hover:underline"
              >
                + 添加条件
              </button>
            </div>
            {editor.conditions.length === 0 && (
              <p className="mt-2 text-xs text-black/40">无条件时策略对每封来信都命中。</p>
            )}
            <div className="mt-2 space-y-2">
              {editor.conditions.map((c, i) => (
                <div key={i} className="flex items-center gap-2">
                  <select
                    value={c.field}
                    onChange={e =>
                      patch({ conditions: editor.conditions.map((x, j) => (j === i ? { ...x, field: e.target.value } : x)) })
                    }
                    className="input w-40 flex-none py-1.5 text-xs"
                    aria-label={`条件 ${i + 1} 字段`}
                  >
                    {FIELD_OPTIONS.map(f => (
                      <option key={f.id} value={f.id}>{f.label}</option>
                    ))}
                  </select>
                  <select
                    value={c.operator}
                    onChange={e =>
                      patch({ conditions: editor.conditions.map((x, j) => (j === i ? { ...x, operator: e.target.value } : x)) })
                    }
                    className="input w-28 flex-none py-1.5 text-xs"
                    aria-label={`条件 ${i + 1} 操作符`}
                  >
                    {OPERATOR_OPTIONS.map(o => (
                      <option key={o.id} value={o.id}>{o.label}</option>
                    ))}
                  </select>
                  <input
                    type="text"
                    value={c.value}
                    onChange={e =>
                      patch({ conditions: editor.conditions.map((x, j) => (j === i ? { ...x, value: e.target.value } : x)) })
                    }
                    placeholder="匹配值 (布尔字段填 true/false)"
                    className="input flex-1 py-1.5 text-xs aria-[invalid=true]:border-coral/60"
                    aria-label={`条件 ${i + 1} 匹配值`}
                    aria-invalid={formError && !c.value.trim() ? true : undefined}
                  />
                  <button
                    type="button"
                    onClick={() => patch({ conditions: editor.conditions.filter((_, j) => j !== i) })}
                    className="rounded-lg p-1.5 text-coral hover:bg-coral/10"
                    aria-label={`删除条件 ${i + 1}`}
                  >
                    <Trash2 size={14} />
                  </button>
                </div>
              ))}
            </div>
          </div>

          <div className="mt-5">
            <div className="flex items-center justify-between">
              <span className="text-xs font-bold uppercase tracking-wider text-black/50">执行动作</span>
              <div className="flex gap-2 text-xs font-semibold">
                <button type="button" className="text-pine hover:underline" onClick={() => patch({ actions: [...editor.actions, emptyAction('webhook')] })}>
                  + Webhook
                </button>
                <button type="button" className="text-pine hover:underline" onClick={() => patch({ actions: [...editor.actions, emptyAction('telegram')] })}>
                  + Telegram
                </button>
                <button
                  type="button"
                  disabled={connectedAccounts.length === 0}
                  title={connectedAccounts.length === 0 ? '需先在主邮箱连接账户' : undefined}
                  className="text-pine hover:underline disabled:cursor-not-allowed disabled:text-black/30 disabled:no-underline"
                  onClick={() => patch({ actions: [...editor.actions, emptyAction('forward')] })}
                >
                  + 转发
                </button>
              </div>
            </div>
            {connectedAccounts.length === 0 && (
              <p className="mt-2 text-xs text-amber-700">尚无已连接的主邮箱账户，邮件转发动作不可用。</p>
            )}
            <div className="mt-2 space-y-3">
              {editor.actions.map((a, i) => (
                <div key={a.id} className="rounded-card border border-black/10 bg-paper/40 p-3">
                  <div className="flex items-center justify-between">
                    <span className="inline-flex items-center gap-1.5 text-xs font-bold text-ink">
                      <Shield size={13} className="text-pine" />
                      {a.type === 'webhook' ? 'Webhook 推送' : a.type === 'telegram' ? 'Telegram 提醒' : '邮件转发'}
                    </span>
                    <button
                      type="button"
                      onClick={() => patch({ actions: editor.actions.filter((_, j) => j !== i) })}
                      className="rounded-lg p-1 text-coral hover:bg-coral/10"
                      aria-label={`删除动作 ${i + 1}`}
                    >
                      <Trash2 size={13} />
                    </button>
                  </div>

                  {a.type === 'webhook' && (
                    <div className="mt-2 grid gap-2 md:grid-cols-2">
                      <input
                        type="url"
                        value={a.url}
                        onChange={e => patchAction(i, { url: e.target.value })}
                        placeholder="https://example.com/hook"
                        className="input py-1.5 text-xs"
                        aria-label={`动作 ${i + 1} URL`}
                      />
                      <div className="flex gap-2">
                        <select
                          value={a.method}
                          onChange={e => patchAction(i, { method: e.target.value })}
                          className="input w-24 py-1.5 text-xs"
                          aria-label={`动作 ${i + 1} 方法`}
                        >
                          <option value="POST">POST</option>
                          <option value="GET">GET</option>
                        </select>
                        <select
                          value={a.bodyType}
                          onChange={e => patchAction(i, { bodyType: e.target.value })}
                          className="input w-28 py-1.5 text-xs"
                          aria-label={`动作 ${i + 1} 正文类型`}
                        >
                          <option value="none">无正文</option>
                          <option value="json">JSON</option>
                          <option value="form">Form</option>
                          <option value="text">Text</option>
                        </select>
                        <input
                          type="password"
                          autoComplete="new-password"
                          value={a.webhookSecret}
                          onChange={e => patchAction(i, { webhookSecret: e.target.value })}
                          placeholder={editor.editing?.secret_configured ? 'HMAC 密钥 (留空不覆盖)' : 'HMAC 密钥 (可选)'}
                          className="input flex-1 py-1.5 text-xs"
                          aria-label={`动作 ${i + 1} HMAC 密钥`}
                        />
                      </div>
                      {a.bodyType !== 'none' && (
                        <textarea
                          value={a.body}
                          onChange={e => patchAction(i, { body: e.target.value })}
                          placeholder="正文模板，支持 {'{{subject}}'} {'{{otp}}'} 等占位符"
                          rows={2}
                          className="input py-1.5 text-xs md:col-span-2"
                          aria-label={`动作 ${i + 1} 正文模板`}
                        />
                      )}
                      <label className="flex items-center gap-2 text-xs font-semibold text-black/60 md:col-span-2">
                        <input type="checkbox" checked={a.sign} onChange={e => patchAction(i, { sign: e.target.checked })} />
                        <span>启用 HMAC-SHA256 签名头 (X-Nexus-Signature)</span>
                      </label>
                    </div>
                  )}

                  {a.type === 'telegram' && (
                    <div className="mt-2 grid gap-2 md:grid-cols-2">
                      <input
                        type="text"
                        inputMode="numeric"
                        value={a.chatIDs}
                        onChange={e => patchAction(i, { chatIDs: e.target.value })}
                        placeholder="Chat ID（整数，群组为负数），逗号分隔"
                        className="input py-1.5 text-xs aria-[invalid=true]:border-coral/60"
                        aria-label={`动作 ${i + 1} Chat ID`}
                        aria-invalid={formError && invalidChatID(a.chatIDs) !== undefined ? true : undefined}
                      />
                      <input
                        type="password"
                        autoComplete="new-password"
                        value={a.botToken}
                        onChange={e => patchAction(i, { botToken: e.target.value })}
                        placeholder={editor.editing?.secret_configured ? 'Bot Token (留空不覆盖)' : 'Bot Token'}
                        className="input py-1.5 text-xs"
                        aria-label={`动作 ${i + 1} Bot Token`}
                      />
                      <input
                        type="text"
                        value={a.message}
                        onChange={e => patchAction(i, { message: e.target.value })}
                        placeholder="HTML 模板，如 收到 {'{subject}'}"
                        className="input py-1.5 text-xs md:col-span-2"
                        aria-label={`动作 ${i + 1} 消息模板`}
                      />
                      <label className="flex items-center gap-2 text-xs font-semibold text-black/60 md:col-span-2">
                        <input
                          type="checkbox"
                          checked={a.includeShareLink}
                          onChange={e => patchAction(i, { includeShareLink: e.target.checked })}
                        />
                        <span>消息附带一次性分享链接</span>
                      </label>
                    </div>
                  )}

                  {a.type === 'forward' && (
                    <div className="mt-2 grid gap-2 md:grid-cols-2">
                      <select
                        value={a.accountID}
                        onChange={e => patchAction(i, { accountID: e.target.value })}
                        className="input py-1.5 text-xs"
                        aria-label={`动作 ${i + 1} 发信账户`}
                      >
                        <option value="">选择主邮箱账户…</option>
                        {connectedAccounts.map(acc => (
                          <option key={acc.id} value={acc.id}>
                            {acc.email}
                          </option>
                        ))}
                      </select>
                      <input
                        type="text"
                        value={a.to}
                        onChange={e => patchAction(i, { to: e.target.value })}
                        placeholder="转发目标，逗号分隔"
                        className="input py-1.5 text-xs"
                        aria-label={`动作 ${i + 1} 转发目标`}
                      />
                      <select
                        value={a.mode}
                        onChange={e => patchAction(i, { mode: e.target.value })}
                        className="input py-1.5 text-xs md:col-span-2"
                        aria-label={`动作 ${i + 1} 转发模式`}
                      >
                        <option value="attach_original">原信作为附件</option>
                        <option value="inline_text">正文内联</option>
                      </select>
                    </div>
                  )}
                </div>
              ))}
            </div>
          </div>

          <div className="mt-4 flex items-center gap-6">
            <label className="flex items-center gap-2 text-xs font-semibold cursor-pointer">
              <input type="checkbox" checked={editor.enabled} onChange={e => patch({ enabled: e.target.checked })} />
              <span>启用策略</span>
            </label>
            <label className="flex items-center gap-2 text-xs font-semibold cursor-pointer">
              <input type="checkbox" checked={editor.stopOnMatch} onChange={e => patch({ stopOnMatch: e.target.checked })} />
              <span>命中后停止后续策略</span>
            </label>
          </div>

          <div className="mt-4 flex justify-end gap-3">
            <button type="button" onClick={() => setEditor(null)} className="button-secondary">
              取消
            </button>
            <button type="submit" disabled={saving} className="button-primary">
              {saving ? '保存中...' : editor.editing ? '保存修改' : '创建策略'}
            </button>
          </div>
        </form>
      )}

      <div className="mt-6 space-y-4">
        {error && <LoadError message={error} onRetry={onRetry} />}
        {policies.length === 0 && !loading && !editor && !error && (
          <div className="grid h-40 place-items-center text-xs text-black/40">
            暂无自动化策略，点击右上角新建策略
          </div>
        )}

        {policies.map(p => (
          <div key={p.id} className="card-lift rounded-panel border border-black/10 bg-white p-4 shadow-glass">
            <div className="flex items-start justify-between gap-3">
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <h3 className="truncate font-serif text-sm font-bold text-ink">{p.name}</h3>
                  <span
                    className={`rounded-full px-2 py-0.5 text-[10px] font-bold ${
                      p.enabled ? 'bg-sage/70 text-pine' : 'bg-black/5 text-black/40'
                    }`}
                  >
                    {p.enabled ? '已启用' : '已停用'}
                  </span>
                  {p.stop_on_match && (
                    <span className="rounded-full bg-amber-500/15 px-2 py-0.5 text-[10px] font-bold text-amber-800">
                      命中即停
                    </span>
                  )}
                </div>
                <p className="mt-1 text-[11px] text-black/50">
                  {Array.isArray(p.conditions_json) && p.conditions_json.length
                    ? `${p.conditions_json.length} 个条件 (${p.condition_mode === 'any' ? '任一' : '全部'}) · `
                    : '全量匹配 · '}
                  {Array.isArray(p.actions_json) ? p.actions_json.length : 0} 个动作
                  {p.secret_configured ? ' · 已配置密钥' : ''}
                </p>
                {blankConditionNote(p) && <p className="mt-1 text-[11px] text-amber-700">{blankConditionNote(p)}</p>}
                {hasPlainHTTPWebhook(p) && <p className="mt-1 text-[11px] text-amber-700">Webhook 用的是明文 http，验证码和正文会不加密地传出，请改成 https。</p>}
              </div>
              <div className="flex flex-none items-center gap-2">
                {messages.length > 0 && (
                  <button
                    type="button"
                    onClick={async () => {
                      try {
                        const res = await onTestPolicy(p.id, messages[0].id)
                        setTestResult(res)
                        onNotice(res.matched ? '测试成功：条件全部命中' : '测试结果：条件未命中')
                      } catch {
                        onNotice('测试执行失败')
                      }
                    }}
                    className="rounded-xl border border-black/10 bg-white px-3 py-1.5 text-xs font-semibold text-pine shadow-sm hover:bg-paper"
                    title="使用最新邮件运行 dry-run 测试"
                  >
                    <Play size={12} className="inline mr-1" />
                    测试
                  </button>
                )}
                {onShowLog && (
                  <button
                    type="button"
                    onClick={() => onShowLog(p)}
                    className="rounded-xl border border-black/10 bg-white px-3 py-1.5 text-xs font-semibold text-pine shadow-sm hover:bg-paper"
                    title="查看命中的邮件和每个动作的结果"
                    aria-label={`查看策略 ${p.name} 的命中记录`}
                  >
                    <ScrollText size={12} className="inline mr-1" />
                    命中记录
                  </button>
                )}
                <button
                  type="button"
                  onClick={() => {
                    setEditor(editorFromPolicy(p))
                    setTestResult(null)
                    setFormError('')
                  }}
                  className="rounded-xl border border-black/10 bg-white p-2 text-black/60 hover:bg-paper hover:text-ink"
                  title="编辑策略"
                  aria-label={`编辑策略 ${p.name}`}
                >
                  <Pencil size={14} />
                </button>
                <button
                  type="button"
                  onClick={() => void handleDelete(p)}
                  className="rounded-xl border border-black/10 bg-white p-2 text-coral hover:bg-coral/10"
                  title="删除策略"
                  aria-label={`删除策略 ${p.name}`}
                >
                  <Trash2 size={15} />
                </button>
              </div>
            </div>
          </div>
        ))}
      </div>

      {testResult && (
        <div className="mt-6 rounded-panel border border-black/10 bg-white p-4 shadow-glass">
          <div className="flex items-center justify-between pb-2 border-b border-black/5">
            <span className="text-xs font-bold text-ink">Dry-run 测试结果</span>
            <span className={`text-xs font-bold ${testResult.matched ? 'text-emerald-700' : 'text-coral'}`}>
              {testResult.matched ? '策略命中 (MATCHED)' : '策略未命中 (UNMATCHED)'}
            </span>
          </div>
          <pre className="mt-2 max-h-32 overflow-y-auto font-mono text-[11px] text-black/70">
            {JSON.stringify(testResult.results, null, 2)}
          </pre>
        </div>
      )}
    </div>
  )
}
