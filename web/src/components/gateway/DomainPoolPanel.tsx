import { useState } from 'react'
import { Plus, RotateCw, Globe, CheckCircle2, AlertCircle, XCircle } from 'lucide-react'
import { formatFullDate } from '../../lib/format'
import { LoadError } from './LoadError'
import type { TempDomain } from '../../types'

interface DomainPoolPanelProps {
  domains: TempDomain[]
  loading: boolean
  error?: string
  onRetry?: () => void
  onAddDomain: () => void
  onCheckDomain: (id: number) => void
  onToggleStatus: (id: number, currentStatus: string) => void
  onDeleteDomain: (id: number) => void
}

export function DomainPoolPanel({
  domains,
  loading,
  error = '',
  onRetry,
  onAddDomain,
  onCheckDomain,
  onToggleStatus,
  onDeleteDomain,
}: DomainPoolPanelProps) {
  return (
    <div className="flex h-full w-full flex-col overflow-y-auto bg-white/70 p-6 backdrop-blur-xl">
      <div className="flex items-center justify-between border-b border-black/5 pb-4">
        <div>
          <h2 className="font-serif text-2xl font-bold text-ink">域名池管理</h2>
          <p className="mt-1 text-xs text-black/50">
            配置用于接收临时邮件的自定义域名与 Cloudflare 路由。
          </p>
        </div>
        <button
          type="button"
          onClick={onAddDomain}
          className="button-primary"
        >
          <Plus size={16} />
          <span>添加域名</span>
        </button>
      </div>

      {error && <LoadError message={error} onRetry={onRetry} className="mt-6" />}

      <div className="mt-6 grid gap-4 sm:grid-cols-2">
        {domains.length === 0 && !loading && !error && (
          <div className="col-span-full grid h-40 place-items-center text-xs text-black/40">
            暂未添加域名，点击右上角添加域名以开启 Gateway
          </div>
        )}

        {domains.map(dom => {
          const isActive = dom.status === 'active'
          const isSuspended = dom.status === 'suspended'
          const isDisabled = dom.status === 'disabled'

          return (
            <div
              key={dom.id}
              className="card-lift flex flex-col justify-between rounded-panel border border-black/10 bg-white p-5 shadow-glass"
            >
              <div>
                <div className="flex items-start justify-between gap-3">
                  <div className="flex items-center gap-2">
                    <Globe size={18} className="text-pine" />
                    <span className="font-mono text-base font-bold text-ink">
                      {dom.domain}
                    </span>
                  </div>
                  <span
                    className={`inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-bold ${
                      isActive
                        ? 'bg-emerald-50 text-emerald-700 border border-emerald-200'
                        : isSuspended
                        ? 'bg-amber-50 text-amber-700 border border-amber-200'
                        : isDisabled
                        ? 'bg-black/5 text-black/50'
                        : 'bg-blue-50 text-blue-700 border border-blue-200'
                    }`}
                  >
                    {isActive ? (
                      <CheckCircle2 size={12} />
                    ) : isSuspended ? (
                      <AlertCircle size={12} />
                    ) : isDisabled ? (
                      <XCircle size={12} />
                    ) : null}
                    <span>{dom.status}</span>
                  </span>
                </div>

                <div className="mt-3 space-y-1.5 text-xs text-black/60">
                  <p>入站模式: <span className="font-semibold text-ink">{dom.ingress}</span></p>
                  <p>通配支持: <span className="font-semibold text-ink">{dom.supports_wildcard ? '是 (*)' : '否'}</span></p>
                  <p>Catch-All: <span className="font-semibold text-ink">{dom.catch_all ? '开启' : '关闭'}</span></p>
                  {dom.last_inbound_at && (
                    <p className="text-[11px] text-black/40">
                      最近入站: {formatFullDate(dom.last_inbound_at)}
                    </p>
                  )}
                  {dom.last_error && (
                    <p className="rounded-lg bg-red-50 p-1.5 text-[11px] text-red-600">
                      巡检异常: {dom.last_error}
                    </p>
                  )}
                </div>
              </div>

              <div className="mt-5 flex items-center justify-between border-t border-black/5 pt-3">
                <button
                  type="button"
                  onClick={() => onCheckDomain(dom.id)}
                  className="inline-flex items-center gap-1 text-xs font-semibold text-pine hover:underline"
                >
                  <RotateCw size={12} />
                  <span>立即巡检</span>
                </button>

                <div className="flex gap-2">
                  <button
                    type="button"
                    onClick={() => onToggleStatus(dom.id, dom.status)}
                    className="rounded-lg border border-black/10 px-2.5 py-1 text-xs font-medium hover:bg-paper"
                  >
                    {isDisabled ? '启用' : '停用'}
                  </button>
                  <button
                    type="button"
                    onClick={() => onDeleteDomain(dom.id)}
                    className="rounded-lg border border-black/10 px-2.5 py-1 text-xs font-medium text-coral hover:bg-coral/10"
                  >
                    删除
                  </button>
                </div>
              </div>
            </div>
          )
        })}
      </div>
    </div>
  )
}
