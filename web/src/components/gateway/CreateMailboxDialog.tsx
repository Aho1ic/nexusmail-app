import { useId, useState } from 'react'
import { X } from 'lucide-react'
import { Dialog } from '../shared'
import type { TempDomain } from '../../types'

interface CreateMailboxDialogProps {
  domains: TempDomain[]
  onClose: () => void
  onCreate: (input: {
    domain_id?: number
    local_part?: string
    mode?: 'single' | 'wildcard'
    subdomain?: string
    ttl_minutes?: number
    pinned?: boolean
    label?: string
  }) => Promise<void>
}

export function CreateMailboxDialog({ domains, onClose, onCreate }: CreateMailboxDialogProps) {
  const [chosenDomainID, setDomainID] = useState<number | undefined>(undefined)
  const [localPart, setLocalPart] = useState('')
  const [mode, setMode] = useState<'single' | 'wildcard'>('single')
  const [subdomain, setSubdomain] = useState('')
  const [ttlMinutes, setTtlMinutes] = useState(30)
  const [pinned, setPinned] = useState(false)
  const [label, setLabel] = useState('')
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')

  const fieldID = useId()

  const activeDomains = domains.filter(d => d.status !== 'disabled')
  // The selection is derived, not stored: the first usable domain until the user picks
  // one, and the first usable domain again if the pick is disabled or removed while the
  // dialog is open. Seeding it from domains[0] posted a disabled domain whenever that
  // one sorted first — the select could not even show it, so the user saw another.
  const domainID = activeDomains.some(d => d.id === chosenDomainID) ? chosenDomainID : activeDomains[0]?.id
  const selectedDomain = activeDomains.find(d => d.id === domainID)

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    setLoading(true)
    setError('')
    try {
      await onCreate({
        domain_id: domainID,
        local_part: localPart.trim() || undefined,
        mode: selectedDomain?.supports_wildcard ? mode : 'single',
        subdomain: subdomain.trim() || undefined,
        ttl_minutes: pinned ? undefined : ttlMinutes,
        pinned,
        label: label.trim() || undefined,
      })
      onClose()
    } catch (err) {
      setError(err instanceof Error ? err.message : '创建临时邮箱失败')
    } finally {
      setLoading(false)
    }
  }

  return (
    <Dialog label="新建临时邮箱" onClose={onClose} className="max-h-[92vh] w-[min(94vw,28rem)] overflow-y-auto rounded-panel border border-black/10 bg-white p-6 shadow-glass-high">
        <div className="flex items-center justify-between border-b border-black/5 pb-4">
          <h2 className="font-serif text-xl font-bold text-ink">新建临时邮箱</h2>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-black/40 hover:bg-paper hover:text-ink"
            aria-label="关闭"
          >
            <X size={18} />
          </button>
        </div>

        {error && (
          <div role="alert" className="mt-4 rounded-xl bg-red-50 p-3 text-xs text-red-600">
            {error}
          </div>
        )}

        <form onSubmit={handleSubmit} className="mt-4 space-y-4">
          <div>
            <label htmlFor={`${fieldID}-domain`} className="block text-xs font-semibold text-black/60">目标域名</label>
            <select
              id={`${fieldID}-domain`}
              value={domainID ?? ''}
              onChange={e => setDomainID(Number(e.target.value))}
              className="input mt-1"
            >
              {activeDomains.length === 0 && <option value="">暂无可用域名</option>}
              {activeDomains.map(d => (
                <option key={d.id} value={d.id}>
                  {d.domain} ({d.ingress})
                </option>
              ))}
            </select>
          </div>

          <div>
            <label htmlFor={`${fieldID}-local`} className="block text-xs font-semibold text-black/60">
              前缀 (留空则随机生成)
            </label>
            <input
              id={`${fieldID}-local`}
              type="text"
              value={localPart}
              onChange={e => setLocalPart(e.target.value)}
              placeholder="例如：my-temp-mail"
              className="input mt-1"
            />
          </div>

          {selectedDomain?.supports_wildcard && (
            <div>
              <label className="block text-xs font-semibold text-black/60">域名模式</label>
              <div className="mt-1.5 flex gap-4 text-xs font-semibold">
                <label className="flex items-center gap-1.5 cursor-pointer">
                  <input
                    type="radio"
                    name="mode"
                    value="single"
                    checked={mode === 'single'}
                    onChange={() => setMode('single')}
                  />
                  <span>标准单域名</span>
                </label>
                <label className="flex items-center gap-1.5 cursor-pointer">
                  <input
                    type="radio"
                    name="mode"
                    value="wildcard"
                    checked={mode === 'wildcard'}
                    onChange={() => setMode('wildcard')}
                  />
                  <span>通配多级子域</span>
                </label>
              </div>
            </div>
          )}

          {mode === 'wildcard' && selectedDomain?.supports_wildcard && (
            <div>
              <label htmlFor={`${fieldID}-sub`} className="block text-xs font-semibold text-black/60">
                自定义子域 (留空则随机)
              </label>
              <input
                id={`${fieldID}-sub`}
                type="text"
                value={subdomain}
                onChange={e => setSubdomain(e.target.value)}
                placeholder="例如：sub1"
                className="input mt-1"
              />
            </div>
          )}

          <div className="flex items-center gap-3">
            <label className="flex items-center gap-2 text-xs font-semibold cursor-pointer">
              <input
                type="checkbox"
                checked={pinned}
                onChange={e => setPinned(e.target.checked)}
                className="rounded text-pine"
              />
              <span>长期保留 (不设过期时间)</span>
            </label>
          </div>

          {!pinned && (
            <div>
              <label htmlFor={`${fieldID}-ttl`} className="block text-xs font-semibold text-black/60">初始有效期</label>
              <select
                id={`${fieldID}-ttl`}
                value={ttlMinutes}
                onChange={e => setTtlMinutes(Number(e.target.value))}
                className="input mt-1"
              >
                <option value={15}>15 分钟</option>
                <option value={30}>30 分钟 (默认)</option>
                <option value={60}>1 小时</option>
                <option value={120}>2 小时</option>
              </select>
            </div>
          )}

          <div>
            <label htmlFor={`${fieldID}-label`} className="block text-xs font-semibold text-black/60">备注标签 (可选)</label>
            <input
              id={`${fieldID}-label`}
              type="text"
              value={label}
              onChange={e => setLabel(e.target.value)}
              placeholder="例如：测试注册用"
              className="input mt-1"
            />
          </div>

          <div className="flex justify-end gap-3 pt-2">
            <button
              type="button"
              onClick={onClose}
              className="button-secondary"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={loading}
              className="button-primary"
            >
              {loading ? '创建中...' : '确认创建'}
            </button>
          </div>
        </form>
    </Dialog>
  )
}
