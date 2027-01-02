import { useState } from 'react'
import { Copy } from 'lucide-react'
import { copyText } from './lib/notifications'

// Endings under which others register names, where one is written in two parts ("com.cn", "co.uk").
const twoPartEnding = /^(?:com|net|org|gov|edu|ac|co|ne|or|go|mil)\.[a-z]{2}$/

// siteOf is the end of a host that somebody registered, which says whose it is: "beiyuan-design.cn" of
// "files.beiyuan-design.cn". Without a list of every ending it can show too little of a host, never a foreign part of it.
export function siteOf(host: string) {
  if (/^[\d.]+$/.test(host) || host.includes(':')) return host
  const parts = host.split('.')
  return parts.slice(twoPartEnding.test(parts.slice(-2).join('.')) ? -3 : -2).join('.')
}

export function addressIn(hash: string): URL | null {
  try {
    const url = new URL(hash.replace(/^#/, ''))
    return url.protocol === 'https:' || url.protocol === 'http:' ? url : null
  } catch { return null }
}

// LeavePage shows the whole address of a link, with the part that says whose site it is picked out, and opens it when the
// reader says so. It never goes on by itself.
export function LeavePage({ hash = window.location.hash }: { hash?: string }) {
  const [copied, setCopied] = useState(false)
  const url = addressIn(hash)
  if (!url) return <Card title="这个链接打不开"><p className="mt-3 text-sm leading-6 text-black/55">它不是一个网页地址。关掉这一页，回到邮件就好。</p></Card>
  const site = siteOf(url.hostname)
  const [before, after] = split(url, site)
  return <Card title="要打开这个链接吗？">
    <p data-testid="address" className="mt-4 max-h-[40vh] overflow-y-auto break-all rounded-card bg-paper px-4 py-3.5 font-mono text-[13px] leading-6 text-black/50">{before}<b className="text-ink">{site}</b>{after}</p>
    {url.protocol === 'http:' && <p className="mt-3 text-xs leading-5 text-[#a3561c]">这个网站没有加密，别在上面填密码。</p>}
    <div className="mt-6 flex flex-wrap items-center justify-between gap-2">
      <button type="button" onClick={() => void copyText(url.href).then(setCopied)} className="flex h-10 items-center gap-1.5 rounded-full border border-black/10 px-4 text-xs font-semibold transition hover:bg-paper"><Copy size={14} />{copied ? '已拷贝' : '拷贝'}</button>
      <a href={url.href} rel="noopener noreferrer" referrerPolicy="no-referrer" className="flex h-10 min-w-0 max-w-full items-center rounded-full bg-pine px-5 text-xs font-semibold text-white transition hover:bg-[#183e2e]"><span className="truncate">打开 {site}</span></a>
    </div>
  </Card>
}

// The site stands at the end of the host; the same letters can stand in front of it, in a name given for signing in.
function split(url: URL, site: string): [string, string] {
  const login = url.username || url.password ? `${url.username}${url.password ? `:${url.password}` : ''}@` : ''
  const before = `${url.protocol}//${login}${url.hostname.slice(0, url.hostname.length - site.length)}`
  return [before, url.href.slice(before.length + site.length)]
}

function Card({ title, children }: { title: string; children: React.ReactNode }) {
  return <main className="app-stage fixed inset-0 grid place-items-center overflow-y-auto p-4">
    <div className="w-[min(100%,560px)] rounded-[2.25rem] bg-white px-7 pb-6 pt-8 shadow-lift-4">
      <h1 className="font-serif text-[26px] leading-tight">{title}</h1>
      {children}
    </div>
  </main>
}
