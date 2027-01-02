import type { ReactNode } from 'react'
import { TriangleAlert } from 'lucide-react'
import type { PhishingSignal } from '../types'

const maximumReasons = 3

// The name alone, which is what tells two places apart: "https://www.icbc.com.cn/verify" is icbc.com.cn.
function hostOf(shown: string): string {
  return shown.replace(/^https?:\/\//i, '').split(/[/?#:]/, 1)[0].replace(/^www\./i, '') || shown
}

// Each says what the message shows and what is really there, so that the reader can check it. The apps word the same
// kinds the same way (PhishingWarning.reason); null for a kind a newer server knows and this page does not.
function reason({ kind, brand = '', shown = '', actual = '' }: PhishingSignal): ReactNode {
  switch (kind) {
    case 'hidden-characters': return '发件人里藏了看不见的字符'
    case 'lookalike-letters': return <>发件域名 <Whole>{shown}</Whole> 用了形近字，其实是 <Whole>{actual}</Whole></>
    case 'near-brand-domain': return <>发件域名 <Whole>{actual}</Whole> 和 {brand} 的很像，但不是它的</>
    case 'brand-display-name': return <>自称 {brand}，其实是 <Whole>{actual}</Whole> 发来的</>
    case 'display-name-address': return <>名字写着 <Whole>{shown}</Whole>，其实是 <Whole>{actual}</Whole> 发来的</>
    case 'link-text-mismatch': return <>链接写着 <Whole>{hostOf(shown)}</Whole>，其实去 <Whole>{actual}</Whole></>
    case 'ip-link': return <>有链接直接去 IP 地址 <Whole>{actual}</Whole></>
    default: return null
  }
}

// An address goes to the next line as a whole: cut at its hyphen, "icbc-verify.top" would read as another one.
function Whole({ children }: { children: string }) {
  return <span className="inline-block max-w-full align-bottom">{children}</span>
}

// Above the body and outside its frame, where the mail's own HTML cannot draw one like it.
export function PhishingWarning({ signals }: { signals?: PhishingSignal[] }) {
  const reasons = (signals ?? [])
    .map(signal => ({ words: reason(signal), danger: signal.level === 'danger' }))
    .filter(entry => entry.words !== null)
    .slice(0, maximumReasons)
  if (reasons.length === 0) return null
  const danger = reasons.some(entry => entry.danger)
  return <div role="alert" className={`mt-6 flex w-fit max-w-full items-start gap-2.5 rounded-[23px] px-[18px] py-3 text-sm font-semibold leading-[22px] ${danger ? 'bg-red-50 text-red-700' : 'bg-amber-50 text-amber-900'}`}>
    <TriangleAlert size={18} className="mt-0.5 shrink-0" aria-hidden="true" />
    <div className="min-w-0 [overflow-wrap:anywhere]">{reasons.map((entry, index) => <p key={index}>{entry.words}</p>)}</div>
  </div>
}
