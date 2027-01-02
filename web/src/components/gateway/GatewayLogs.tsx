import { useState } from 'react'
import { RotateCw, Search, ShieldAlert, Info, AlertTriangle } from 'lucide-react'
import { formatFullDate } from '../../lib/format'
import { LoadError } from './LoadError'
import type { GatewayLog } from '../../types'

interface GatewayLogsProps {
  logs: GatewayLog[]
  loading: boolean
  error?: string
  onRetry?: () => void
  module: string
  query: string
  onModuleChange: (m: string) => void
  onQueryChange: (q: string) => void
  onRefresh: () => void
  // Opens the temporary mail an entry is about.
  onOpenMessage?: (id: number) => void
}

export function GatewayLogs({
  logs,
  loading,
  error = '',
  onRetry,
  module,
  query,
  onModuleChange,
  onQueryChange,
  onRefresh,
  onOpenMessage,
}: GatewayLogsProps) {
  const modules = [
    { id: '', label: '全部模块' },
    { id: 'inbound', label: '入站投递' },
    { id: 'mailbox', label: '邮箱' },
    { id: 'policy', label: '自动化策略' },
    { id: 'domain', label: '域名巡检' },
    { id: 'cleaner', label: '回收清理' },
    { id: 'share', label: '公开分享' },
  ]

  return (
    <div className="flex h-full w-full flex-col overflow-hidden bg-white/70 p-6 backdrop-blur-xl">
      <div className="flex items-center justify-between border-b border-black/5 pb-4">
        <div>
          <h2 className="font-serif text-2xl font-bold text-ink">系统审计日志</h2>
          <p className="mt-1 text-xs text-black/50">
            网关入站流水、策略触发记录与清理调度审计（严格脱敏，不含敏感密钥）。
          </p>
        </div>
        <button
          type="button"
          onClick={onRefresh}
          disabled={loading}
          className="button-secondary"
        >
          <RotateCw size={14} className={loading ? 'animate-spin' : ''} />
          <span>刷新</span>
        </button>
      </div>

      {/* Filter and search bar */}
      <div className="mt-4 flex flex-wrap items-center gap-3">
        <div className="flex gap-1 overflow-x-auto rounded-xl border border-black/10 bg-paper/50 p-1">
          {modules.map(m => (
            <button
              key={m.id}
              type="button"
              onClick={() => onModuleChange(m.id)}
              className={`rounded-lg px-2.5 py-1 text-xs font-semibold transition ${
                module === m.id
                  ? 'bg-white text-ink shadow-sm'
                  : 'text-black/50 hover:text-ink'
              }`}
            >
              {m.label}
            </button>
          ))}
        </div>

        <div className="relative min-w-[200px] flex-1">
          <Search size={14} className="absolute left-3 top-1/2 -translate-y-1/2 text-black/40" />
          <input
            type="text"
            value={query}
            onChange={e => onQueryChange(e.target.value)}
            placeholder="搜索动作、目标或消息..."
            className="input py-1.5 pl-8 text-xs"
          />
        </div>
      </div>

      {error && <LoadError message={error} onRetry={onRetry} className="mt-4" />}

      {/* Logs Table */}
      <div className="mt-4 flex-1 overflow-y-auto rounded-panel border border-black/10 bg-white">
        {logs.length === 0 && !loading && !error && (
          <div className="grid h-48 place-items-center text-xs text-black/40">
            暂无匹配的系统日志
          </div>
        )}

        <table className="w-full text-left text-xs">
          <thead className="border-b border-black/5 bg-paper/30 font-semibold text-black/50">
            <tr>
              <th className="p-3">时间</th>
              <th className="p-3">级别</th>
              <th className="p-3">模块</th>
              <th className="p-3">动作</th>
              <th className="p-3">状态</th>
              <th className="p-3">目标</th>
              <th className="p-3">详情说明</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-black/5 font-mono">
            {logs.map(log => {
              const isError = log.level === 'error'
              const isWarn = log.level === 'warn'

              return (
                <tr key={log.id} className="hover:bg-paper/30">
                  <td className="whitespace-nowrap p-3 text-black/40">
                    {formatFullDate(log.created_at)}
                  </td>
                  <td className="p-3">
                    <span
                      className={`inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[10px] font-bold ${
                        isError
                          ? 'bg-red-50 text-red-700'
                          : isWarn
                          ? 'bg-amber-50 text-amber-700'
                          : 'bg-emerald-50 text-emerald-700'
                      }`}
                    >
                      {isError ? (
                        <ShieldAlert size={11} />
                      ) : isWarn ? (
                        <AlertTriangle size={11} />
                      ) : (
                        <Info size={11} />
                      )}
                      <span>{log.level}</span>
                    </span>
                  </td>
                  <td className="p-3 font-semibold text-ink">{log.module}</td>
                  <td className="p-3 text-black/80">{log.action}</td>
                  <td className="p-3">
                    <span
                      className={`rounded px-1.5 py-0.5 text-[10px] font-semibold ${
                        log.status === 'ok'
                          ? 'text-emerald-700'
                          : log.status === 'failed' || log.status === 'dropped'
                          ? 'text-red-600'
                          : 'text-black/60'
                      }`}
                    >
                      {log.status}
                    </span>
                  </td>
                  <td className="max-w-[150px] truncate p-3 text-black/60">{log.target}</td>
                  <td className="p-3 text-black/80">
                    {log.message}
                    {onOpenMessage && log.ref_type === 'message' && log.ref_id != null && (
                      <button
                        type="button"
                        onClick={() => onOpenMessage(log.ref_id!)}
                        className="ml-2 whitespace-nowrap font-sans font-semibold text-pine hover:underline"
                      >
                        查看邮件
                      </button>
                    )}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </div>
  )
}
