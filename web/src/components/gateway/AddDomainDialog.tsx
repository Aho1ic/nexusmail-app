import { useId, useState } from 'react'
import { X, Copy, Check } from 'lucide-react'
import { copyText } from '../../lib/notifications'
import { Dialog } from '../shared'
import type { DomainDNSInfo, TempDomain } from '../../types'

interface AddDomainDialogProps {
  onClose: () => void
  onAdd: (input: { domain: string; ingress: string; catch_all: boolean }) => Promise<TempDomain>
  onFetchDNS: (domainID: number) => Promise<DomainDNSInfo>
}

export function AddDomainDialog({ onClose, onAdd, onFetchDNS }: AddDomainDialogProps) {
  const [domainName, setDomainName] = useState('')
  const [ingress, setIngress] = useState('direct')
  const [catchAll, setCatchAll] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')

  const [createdDomain, setCreatedDomain] = useState<TempDomain | null>(null)
  const [dnsInfo, setDnsInfo] = useState<DomainDNSInfo | null>(null)
  const [copiedKey, setCopiedKey] = useState('')
  const fieldID = useId()

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    setLoading(true)
    setError('')
    try {
      const dom = await onAdd({
        domain: domainName.trim(),
        ingress,
        catch_all: catchAll,
      })
      setCreatedDomain(dom)
      const dns = await onFetchDNS(dom.id)
      setDnsInfo(dns)
    } catch (err) {
      setError(err instanceof Error ? err.message : '添加域名失败')
    } finally {
      setLoading(false)
    }
  }

  async function handleCopy(key: string, text: string) {
    const ok = await copyText(text)
    if (ok) {
      setCopiedKey(key)
      setTimeout(() => setCopiedKey(''), 2000)
    }
  }

  const title = createdDomain ? '配置域名 DNS 记录' : '添加入站域名'
  return (
    <Dialog label={title} onClose={onClose} className="max-h-[92vh] w-[min(94vw,32rem)] overflow-y-auto rounded-panel border border-black/10 bg-white p-6 shadow-glass-high">
        <div className="flex items-center justify-between border-b border-black/5 pb-4">
          <h2 className="font-serif text-xl font-bold text-ink">
            {title}
          </h2>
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

        {!createdDomain ? (
          <form onSubmit={handleSubmit} className="mt-4 space-y-4">
            <div>
              <label htmlFor={`${fieldID}-domain`} className="block text-xs font-semibold text-black/60">域名</label>
              <input
                id={`${fieldID}-domain`}
                type="text"
                required
                value={domainName}
                onChange={e => setDomainName(e.target.value)}
                placeholder="例如：temp.example.com 或 *.example.com"
                className="input mt-1"
              />
            </div>

            <div>
              <label htmlFor={`${fieldID}-ingress`} className="block text-xs font-semibold text-black/60">入站协议通道</label>
              <select
                id={`${fieldID}-ingress`}
                value={ingress}
                onChange={e => setIngress(e.target.value)}
                className="input mt-1"
              >
                <option value="direct">Direct 本机直收 (SMTP/LMTP)</option>
                <option value="cloudflare">Cloudflare Email Routing (Worker 签名转发)</option>
              </select>
            </div>

            <div className="flex items-center gap-2">
              <label className="flex items-center gap-2 text-xs font-semibold cursor-pointer">
                <input
                  type="checkbox"
                  checked={catchAll}
                  onChange={e => setCatchAll(e.target.checked)}
                  className="rounded text-pine"
                />
                <span>开启 Catch-All (接收未分配邮箱的任意来信)</span>
              </label>
            </div>

            <div className="flex justify-end gap-3 pt-3">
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
                {loading ? '添加中...' : '下一步：查看 DNS 配置'}
              </button>
            </div>
          </form>
        ) : (
          <div className="mt-4 space-y-4">
            <p className="text-xs text-black/60">
              域名 <strong className="font-mono text-ink">{createdDomain.domain}</strong> 已添加。请在您的域名服务商控制台配置以下 DNS 记录：
            </p>

            {dnsInfo?.dns_records && dnsInfo.dns_records.length > 0 && (
              <div className="space-y-2 rounded-xl border border-black/10 bg-paper/50 p-3">
                {dnsInfo.dns_records.map((r, i) => (
                  <div
                    key={i}
                    className="flex items-center justify-between gap-2 border-b border-black/5 pb-2 last:border-none last:pb-0 font-mono text-xs"
                  >
                    <div>
                      <span className="font-bold text-pine mr-2">{r.type}</span>
                      <span className="text-black/60 mr-2">{r.name}</span>
                      <span className="text-ink">{r.content}</span>
                      {r.priority !== undefined && (
                        <span className="text-black/40 ml-2">({r.priority})</span>
                      )}
                    </div>
                    <button
                      type="button"
                      onClick={() => handleCopy(`dns-${i}`, r.content)}
                      className="rounded p-1 text-black/40 hover:text-ink"
                      title="复制记录值"
                      aria-label={`复制 ${r.type} 记录值`}
                    >
                      {copiedKey === `dns-${i}` ? <Check size={14} className="text-pine" /> : <Copy size={14} />}
                    </button>
                  </div>
                ))}
              </div>
            )}

            {dnsInfo?.cf_worker_snippet && (
              <div>
                <div className="flex items-center justify-between">
                  <span className="text-xs font-semibold text-black/60">Worker 模板代码</span>
                  <button
                    type="button"
                    onClick={() => handleCopy('snippet', dnsInfo.cf_worker_snippet || '')}
                    className="text-xs text-pine hover:underline flex items-center gap-1"
                  >
                    {copiedKey === 'snippet' ? '已复制' : '复制代码'}
                  </button>
                </div>
                <pre className="mt-1.5 max-h-40 overflow-y-auto rounded-xl bg-ink p-3 font-mono text-xs text-paper">
                  {dnsInfo.cf_worker_snippet}
                </pre>
              </div>
            )}

            <div className="flex justify-end pt-3">
              <button
                type="button"
                onClick={onClose}
                className="button-primary"
              >
                完成并关闭
              </button>
            </div>
          </div>
        )}
    </Dialog>
  )
}
