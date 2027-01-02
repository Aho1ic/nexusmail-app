import { KeyRound, Link } from 'lucide-react'
import type { TempMessage } from '../types'

// The one link of a message that signs in, confirms an address or sets a password, where the code would stand: it names the
// site it goes to before anything opens. The link that sets a password goes first and says so.
export function SignInLinkBar({ message }: { message: Pick<TempMessage, 'sign_in_link' | 'password_link'> }) {
  const url = webAddress(message.password_link) ?? webAddress(message.sign_in_link)
  if (!url) return null
  const setsPassword = webAddress(message.password_link) !== null
  const Icon = setsPassword ? KeyRound : Link
  const site = url.hostname.replace(/^www\./, '')
  return <div role="group" aria-label={setsPassword ? '重置密码链接' : '登录或验证链接'} className="mt-5 flex h-14 max-w-xl items-center gap-3 rounded-full bg-[#e9f0fb] pl-2.5 pr-2">
    <span className="grid h-[38px] w-[38px] shrink-0 place-items-center rounded-full bg-[#cfdff7] text-[#2a5db0]"><Icon size={17} aria-hidden="true" /></span>
    <span className="shrink-0 text-[13px] font-semibold text-[#1f3f73]">{setsPassword ? '重置密码链接' : '登录或验证链接'}</span>
    <span title={site} className="min-w-0 flex-1 truncate text-xs text-[#54709c]">{site}</span>
    <a href={url.href} target="_blank" rel="noopener noreferrer" referrerPolicy="no-referrer" aria-label={`打开 ${site}`} className="flex h-[38px] shrink-0 items-center rounded-full bg-[#2a5db0] px-[18px] text-xs font-semibold text-white transition hover:bg-[#234f97]">打开</a>
  </div>
}

function webAddress(value?: string): URL | null {
  if (!value) return null
  try {
    const url = new URL(value)
    return url.protocol === 'https:' || url.protocol === 'http:' ? url : null
  } catch { return null }
}
