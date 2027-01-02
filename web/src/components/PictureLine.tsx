import { useState } from 'react'
import { CircleQuestionMark, Image, ShieldCheck } from 'lucide-react'

type Props = {
  trackers: number
  // Pictures that would come from the network, trackers not among them.
  hasPictures: boolean
  // Why they are on the page: the reader asked for this message's, or its sender is remembered, or all are loaded.
  showing: 'no' | 'asked' | 'remembered' | 'always'
  // The provider vouches for the sender. Anybody can write an address, so without it none is remembered.
  canRemember: boolean
  isRemembered: boolean
  sender: string
  onShow: () => void
  onRemember: () => void
  onForget: () => void
}

// One line over the message about its pictures, where there is something to say: how many trackers were stopped, and at
// the other end the one thing to do next.
export function PictureLine({ trackers, hasPictures, showing, canRemember, isRemembered, sender, onShow, onRemember, onForget }: Props) {
  const [why, setWhy] = useState(false)
  if (trackers === 0 && (!hasPictures || showing === 'always')) return null
  const button = 'flex h-7 shrink-0 items-center rounded-full px-3.5 text-xs font-semibold transition'
  const quiet = `${button} text-pine/70 hover:bg-white/70 hover:text-pine`
  const end = !hasPictures || showing === 'always' ? null
    : showing === 'no' ? <button type="button" onClick={onShow} className={`${button} bg-pine text-white hover:bg-[#183e2e]`}>显示图片</button>
      : isRemembered && canRemember ? <button type="button" onClick={onForget} className={quiet}>不再自动显示</button>
        : canRemember ? <button type="button" onClick={onRemember} className={`${button} bg-sage text-pine hover:brightness-95`}>以后都显示</button>
          : <button type="button" onClick={() => setWhy(value => !value)} aria-expanded={why} aria-label="为什么不能记住这个发件人" className="grid h-7 w-7 shrink-0 place-items-center rounded-full text-black/40 hover:text-black/70"><CircleQuestionMark size={16} /></button>
  const words = trackers > 0 ? `拦下 ${trackers} 个追踪像素` : showing === 'no' ? '图片没有加载' : isRemembered && canRemember ? `${sender}的图片自动显示` : '图片已显示'
  return <div role="group" aria-label="图片" className="mt-5">
    <div className={`flex h-10 items-center gap-2 rounded-full pl-3.5 pr-1.5 ${trackers > 0 ? 'bg-[#f1f5f0] text-[#256b50]' : 'bg-black/[.035] text-black/55'}`}>
      {trackers > 0 ? <ShieldCheck size={15} className="shrink-0" aria-hidden="true" /> : <Image size={15} className="shrink-0" aria-hidden="true" />}
      <span className="min-w-0 flex-1 truncate text-xs font-semibold" title={trackers > 0 ? '发件人放进信里、用来知道你何时读信的图片。它们不会加载。' : undefined}>{words}</span>
      {end}
    </div>
    {why && !canRemember && showing === 'asked' && <p role="note" className="mt-2 px-3.5 text-xs leading-5 text-black/50">收信的服务商没有说明这封信真是对方发的，所以不能记住这个发件人。想让图片都自动显示，在设置里打开“自动加载远程图片”。</p>}
  </div>
}
