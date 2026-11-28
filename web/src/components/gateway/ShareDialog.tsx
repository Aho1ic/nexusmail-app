import { useId, useState } from 'react'
import { X, Copy, Check } from 'lucide-react'
import { copyText } from '../../lib/notifications'
import { Dialog } from '../shared'

// The copy every "no expiry" choice shows and confirms. A link without an expiry is
// public until its target is deleted or someone revokes it, which is easy to forget
// once the dialog is closed — so it is said before, not discovered after.
export const unlimitedShareWarning = '不限期链接不会自动失效：在目标被删除或你在「公开分享」中手动撤销之前，任何拿到链接的人都能查看。'
export const unlimitedShareConfirm = `${unlimitedShareWarning}\n\n确定使用不限期链接吗？`

interface ShareDialogProps {
  kind: 'temp_message' | 'temp_mailbox'
  targetID: number
  onClose: () => void
  onCreateShare: (kind: 'temp_message' | 'temp_mailbox', targetID: number, ttlHours?: number) => Promise<string>
  onNotice: (text: string) => void
}

export function ShareDialog({ kind, targetID, onClose, onCreateShare, onNotice }: ShareDialogProps) {
  const [ttlHours, setTtlHours] = useState<number>(24)
  const [shareURL, setShareURL] = useState('')
  const [copied, setCopied] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const fieldID = useId()

  async function handleCreate(e: React.FormEvent) {
    e.preventDefault()
    if (ttlHours <= 0 && !window.confirm(unlimitedShareConfirm)) return
    setLoading(true)
    setError('')
    try {
      const url = await onCreateShare(kind, targetID, ttlHours > 0 ? ttlHours : undefined)
      setShareURL(url)
    } catch (err) {
      setError(err instanceof Error ? err.message : '创建分享链接失败')
    } finally {
      setLoading(false)
    }
  }

  async function handleCopy() {
    const ok = await copyText(shareURL)
    if (ok) {
      setCopied(true)
      onNotice('已复制公开分享链接')
      setTimeout(() => setCopied(false), 2000)
    }
  }

  const title = kind === 'temp_message' ? '分享此邮件' : '分享此邮箱'
  return (
    <Dialog label={title} onClose={onClose} className="max-h-[92vh] w-[min(94vw,28rem)] overflow-y-auto rounded-panel border border-black/10 bg-white p-6 shadow-glass-high">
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

        {!shareURL ? (
          <form onSubmit={handleCreate} className="mt-4 space-y-4">
            <p className="text-xs text-black/60">
              生成一个无需登录即可通过浏览器查看的只读外链。受分享的内容在此期间对外公开，请确认不含极度机密信息。
            </p>

            <div>
              <label htmlFor={`${fieldID}-ttl`} className="block text-xs font-semibold text-black/60">有效时长</label>
              <select
                id={`${fieldID}-ttl`}
                value={ttlHours}
                onChange={e => setTtlHours(Number(e.target.value))}
                className="input mt-1"
              >
                <option value={1}>1 小时</option>
                <option value={24}>24 小时 (1 天)</option>
                <option value={168}>7 天</option>
                <option value={0}>随目标存亡 (不限期)</option>
              </select>
              {ttlHours <= 0 && (
                <p role="note" className="mt-2 rounded-xl border border-amber-500/30 bg-amber-500/10 p-2.5 text-xs text-amber-900">
                  {unlimitedShareWarning}
                </p>
              )}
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
                {loading ? '生成中...' : '生成链接'}
              </button>
            </div>
          </form>
        ) : (
          <div className="mt-4 space-y-4">
            <div className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-3 text-xs text-emerald-800">
              分享链接已成功生成。出于安全保护，<strong>完整密钥链接仅在此展示一次</strong>，数据库仅保存其不可逆哈希。
            </div>

            <div>
              <label htmlFor={`${fieldID}-url`} className="block text-xs font-semibold text-black/60">公开访问链接</label>
              <div className="mt-1 flex items-center gap-2">
                <input
                  id={`${fieldID}-url`}
                  type="text"
                  readOnly
                  value={shareURL}
                  className="input flex-1 font-mono text-xs"
                />
                <button
                  type="button"
                  onClick={handleCopy}
                  className="button-secondary px-3 py-2.5"
                  title="复制链接"
                  aria-label="复制链接"
                >
                  {copied ? <Check size={16} className="text-pine" /> : <Copy size={16} />}
                </button>
              </div>
            </div>

            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={onClose}
                className="button-primary"
              >
                完成
              </button>
            </div>
          </div>
        )}
    </Dialog>
  )
}
