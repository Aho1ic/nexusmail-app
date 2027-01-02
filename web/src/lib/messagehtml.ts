import type { Attachment } from '../types'

// bodyStyles keeps mail readable without overriding the sender's own layout.
// overflow-wrap is break-word rather than anywhere on purpose: anywhere also
// shrinks a cell's min-content width to a single character, which collapsed every
// table-laid-out message into one-glyph-per-line columns that read as mojibake.
// The remaining rules only bound what would otherwise overflow the reading pane.
const bodyStyles = `
  /* The frame scrolls under the wheel like the pane around it; its own bar only
     duplicated the reading pane's chrome, which is hidden for the same reason.
     overflow-y must stay explicitly auto: a srcdoc sandbox frame that never
     establishes a scrollport is the "sometimes the body will not scroll" bug
     when the outer reading pane has no overflow of its own (min-h-full column
     + flex-1 iframe fills the pane exactly). */
  html{-webkit-text-size-adjust:100%;scrollbar-width:none;overflow-y:auto;overflow-x:auto}
  html::-webkit-scrollbar{width:0;height:0;display:none}
  body{margin:0;min-height:100%;font:15px/1.75 system-ui,-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;color:#24332d;overflow-wrap:break-word}
  img{max-width:100%;height:auto}
  a{color:#256b50}
  a:not([href]){color:inherit;text-decoration:none}
  pre{white-space:pre-wrap}
  table{max-width:100%}
  td,th{overflow-wrap:break-word}
  /* Wide fixed-width mail (the 600px newsletter) scrolls in place instead of
     forcing the whole pane sideways or being squeezed out of proportion.
     overflow-y is hidden so the wrapper is not a second vertical scrollport
     nested inside the frame; the wrapper's height is content-sized, so nothing
     is clipped — vertical wheel falls through to the frame document. */
  .nexusmail-scroll{max-width:100%;overflow-x:auto;overflow-y:hidden}
  /* The frame is now much wider than the fixed width most newsletters are built
     for, which would leave a 600px design pinned to the left with the rest of the
     frame empty. Only the outermost table is centred — the wrapper never holds a
     nested one — so no layout inside the sender's design is touched, and a table
     wider than the frame ignores auto margins and still starts at the scroll
     origin. */
  .nexusmail-scroll > table{margin-inline:auto}
  /* Only tables that carry a header row or an explicit border are data tables;
     giving layout tables the same rules would draw grid lines through a design
     that never asked for them. The cell rules key off a class placed on the
     table's own cells rather than a descendant selector, because mail nests
     tables freely and "table.nexusmail-data td" would rule every cell below it. */
  table.nexusmail-data{border-collapse:collapse}
  .nexusmail-cell{border:1px solid #e3e6e1;padding:8px 10px;vertical-align:top}
  th.nexusmail-cell{background:#f4f6f3;text-align:left;font-weight:600}
  /* A blocked image is a placeholder, not content: without a src the browser
     paints its alt text into the flow, and inside the 16-24px boxes mail uses for
     icons that text wraps one glyph per line. Hiding it costs nothing, since the
     alt stays in the DOM for assistive tech and the opt-in button restores the
     real image. */
  img[data-nexusmail-blocked]{visibility:hidden}
  /* What the server leaves of a picture that was only there to be fetched: a mark with no address. */
  img[data-nexusmail-tracker]{display:none}
  /* The history a reply quotes, folded by the server (FoldEarlier). What the fold says is written here and not into the
     page, so that no words come into the mail that nobody sent. */
  details[data-nexusmail-earlier]>summary{display:inline-flex;align-items:center;max-width:100%;min-height:32px;padding:0 14px;margin:16px 0 4px;border-radius:999px;background:#eef2ee;color:#214f3b;font:600 12.5px/20px system-ui,-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;list-style:none;cursor:pointer;user-select:none}
  details[data-nexusmail-earlier]>summary:hover{background:#dce7dc}
  details[data-nexusmail-earlier]>summary::-webkit-details-marker{display:none}
  details[data-nexusmail-earlier][open]>summary{margin-bottom:12px}
  details[data-nexusmail-earlier] blockquote{margin:12px 0!important;padding:2px 0 2px 13px!important;border:0 solid #c3d3c6!important;border-left-width:3px!important;color:#5d6a64}
  /* Craft-style blocked art used to be a silent grey box, which read as broken
     layout rather than a privacy choice. No position:relative on the cell —
     that is unreliable on td and could disturb table layout/height. The hatch
     alone marks the placeholder; the reading-pane banner is the control. */
  [data-nexusmail-remote-style-bg][data-nexusmail-blocked]{
    background-color:#e8ece7;
    background-image:repeating-linear-gradient(135deg,#e0e6df 0 10px,#e8ece7 10px 20px)
  }
`

// The base target sends every link to a new tab. Without it a click navigates the
// frame itself, and because the frame is a sandboxed opaque origin nearly every
// destination refuses to load there — the error the user sees instead of the page.
// allow-popups permits the new tab, allow-popups-to-escape-sandbox keeps that tab
// out of the sandbox so the destination behaves normally. Neither grants the frame
// scripting, same-origin access or top-level navigation.
export function messageDocument(body: string) {
  return `<!doctype html><html><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">`
    + `<base target="_blank"><style>${bodyStyles}${foldLabel(body)}</style></head><body>${body}</body></html>`
}

// foldLabel is what the fold in this body says, with the number of letters in it where the server could tell.
function foldLabel(body: string) {
  const found = /<details data-nexusmail-earlier="(\d{0,4})"/.exec(body)
  if (!found) return ''
  const closed = found[1] ? `前面还有 ${found[1]} 封往来` : '前面的往来'
  return `details[data-nexusmail-earlier]>summary::before{content:"⋯  ${closed}"}details[data-nexusmail-earlier][open]>summary::before{content:"⋯  收起往来"}`
}

// countTrackers counts the marks the server left in place of pictures that were only there to be fetched. A sender cannot
// write one: the cleaner drops attributes it does not know, and "<" is escaped in text and in attributes.
export function countTrackers(body: string) { return body.split('<img data-nexusmail-tracker=').length - 1 }

// leaveAddress is the page of this site that shows where a link goes before it is opened (LeavePage). The address stands
// behind "#", so it is never sent to the server.
export function leaveAddress(href: string) { return `${window.location.origin}/leave#${href}` }

// withoutCookies goes on every frame that shows a message. Once pictures are allowed the browser fetches them itself, and
// Chrome would send each picture's server the cookies it holds for it, which name the reader to a company they have an
// account with. In a credentialless frame it has none to send; links still open in an ordinary tab. Safari and Firefox do
// not know the attribute and keep such cookies back by themselves. React has no type for it.
export const withoutCookies = { credentialless: '' } as const

// Inline images cannot be loaded by the frame itself: it is a sandboxed opaque
// origin, so a request it makes carries no session cookie and the attachment
// endpoint — correctly — answers 401. Granting allow-same-origin would fix the
// cookie and destroy the isolation the server-side sanitizer is backed by, so the
// parent document fetches each inline part with its own credentials instead and
// hands the bytes back here already resolved.
export type InlineRef = { contentID: string; url: string }

// maxInlinePartBytes mirrors the server's own inline cap (maxInlineDraftImportBytes)
// and maxInlineTotalBytes bounds the whole message, because the resolved bytes are
// carried as text inside srcDoc: a part costs ~1.37x its size once base64-encoded,
// and without a ceiling one mail could hold tens of megabytes of it in a string.
// Real inline imagery is logos and signature art, far below either bound; anything
// over them falls back to the blocked-image presentation and stays downloadable
// from the attachment list.
const maxInlinePartBytes = 1 << 20
const maxInlineTotalBytes = 4 << 20

// inlineImageRefs lists the inline parts a body actually references, paired with
// the endpoint each one is served from. Only what the HTML asks for is fetched: a
// message may carry attachments no img names, and those are the user's to download.
export function inlineImageRefs(input: string, attachments: Attachment[], messageID: number): InlineRef[] {
  const document = new DOMParser().parseFromString(input, 'text/html')
  // Content ids are stored with the angle brackets the header carries and written
  // into src without them, so both sides are normalised the same way.
  const parts = new Map(attachments.filter(item => item.content_id).map(item => [item.content_id!.replace(/[<>]/g, ''), item]))
  const refs = new Map<string, string>()
  let budget = maxInlineTotalBytes
  document.querySelectorAll<HTMLImageElement>('img[src^="cid:"]').forEach(element => {
    const contentID = element.getAttribute('src')?.slice(4).replace(/[<>]/g, '') ?? ''
    const part = contentID ? parts.get(contentID) : undefined
    if (!part || refs.has(contentID)) return
    if (part.size_bytes > maxInlinePartBytes || part.size_bytes > budget) return
    budget -= part.size_bytes
    // Deduplicated by content id: one signature logo repeated in a long thread is
    // the same part every time, and is worth exactly one request.
    refs.set(contentID, `/api/v1/messages/${messageID}/attachments/${part.id}`)
  })
  return Array.from(refs, ([contentID, url]) => ({ contentID, url }))
}

// forwardedFiles are the files a forward takes along: all but the pictures the body shows, which the forwarded text has
// nowhere to put. A Content-ID says nothing by itself: Gmail and Outlook give one to ordinary attachments, and Apple Mail
// marks a document it shows in the text as inline.
export function forwardedFiles(body: string | undefined, attachments: Attachment[]): Attachment[] {
  const document = new DOMParser().parseFromString(body ?? '', 'text/html')
  const pictures = new Set(Array.from(document.querySelectorAll('img[src^="cid:"]'), element => element.getAttribute('src')!.slice(4).replace(/[<>]/g, '')))
  return attachments.filter(item => !item.content_id || !pictures.has(item.content_id.replace(/[<>]/g, '')))
}

// remoteImageURL is the address an allowed picture is fetched from, or null for one that stays blocked. A name and password
// in an address are refused, as the apps refuse them (readerImageURL): the sender would choose where the browser signs in.
// One without a scheme names its host all the same.
function remoteImageURL(value: string) {
  let url: URL
  try { url = new URL(value.trim().replace(/^[\\/]{2}/, 'https://')) } catch { return null }
  return (url.protocol === 'https:' || url.protocol === 'http:') && !url.username && !url.password ? url.href : null
}

// prepareMessageHTML stays synchronous and pure. inlineSources holds the parts the
// caller has already resolved; anything missing from it — not yet fetched, or a
// fetch that failed — is presented as a blocked image rather than left with a src
// no browser can load.
// askBeforeLinks sends every link to another site through LeavePage.
export function prepareMessageHTML(input: string, inlineSources: Map<string, string>, loadRemote: boolean, askBeforeLinks = false) {
  const document = new DOMParser().parseFromString(input, 'text/html')
  document.querySelectorAll<HTMLImageElement>('img[src^="cid:"]').forEach(element => {
    const contentID = element.getAttribute('src')?.slice(4).replace(/[<>]/g, '') ?? ''
    // Resolved parts arrive as data: URLs. Not blob: — Chrome partitions object
    // URLs by storage key, so this opaque-origin frame cannot resolve one the
    // parent created (measured: it paints nothing even with blob: allowed by CSP,
    // and paints the moment allow-same-origin is added). Do not "optimise" this.
    const resolved = contentID ? inlineSources.get(contentID) : undefined
    if (resolved) { element.setAttribute('src', resolved); return }
    // An unresolved cid: is the same presentation problem as a blocked remote
    // image: keeping the src paints a broken-image glyph, and inside the 16-24px
    // boxes mail uses for icons its alt text wraps one glyph per line. Strip the
    // src and mark it so the stylesheet suppresses both.
    element.removeAttribute('src')
    element.setAttribute('data-nexusmail-blocked', '')
  })
  document.querySelectorAll<HTMLElement>('[data-nexusmail-remote-src]').forEach(element => {
    const source = remoteImageURL(element.dataset.nexusmailRemoteSrc ?? '')
    if (loadRemote && source) { element.setAttribute('src', source); element.removeAttribute('data-nexusmail-blocked'); return }
    // Marking the element lets the stylesheet suppress the alt text a src-less
    // image would otherwise paint into the message body.
    if (!element.hasAttribute('src')) element.setAttribute('data-nexusmail-blocked', '')
  })
  // CSS background-image is how Craft-style newsletters ship content art. The
  // sanitizer parks those URLs on data-nexusmail-remote-style-bg so the first
  // render does not fetch them; opting in writes them back as live CSS.
  document.querySelectorAll<HTMLElement>('[data-nexusmail-remote-style-bg]').forEach(element => {
    const raw = element.dataset.nexusmailRemoteStyleBg
    if (!raw) return
    const layers = loadRemote ? raw.split('|||').map(remoteImageURL).filter(url => url !== null).map(url => `url(${JSON.stringify(url)})`) : []
    if (layers.length === 0) {
      element.style.backgroundImage = ''
      element.setAttribute('data-nexusmail-blocked', '')
      return
    }
    element.style.backgroundImage = layers.join(', ')
    element.removeAttribute('data-nexusmail-blocked')
  })
  // A link without a scheme ("/unsubscribe", "page.html") was written for the sender's own site, which the mail does not
  // name. This document has no address of its own either, so the browser took NexusMail's and opened that. One that
  // begins with two slashes names its host and lacks only the scheme.
  document.querySelectorAll('a[href],area[href]').forEach(element => {
    const href = element.getAttribute('href')!.trim()
    if (/^(?:[a-z][a-z0-9+.-]*:|#)/i.test(href)) return
    // A browser reads a backslash here as a slash.
    const named = /^[\\/]{2,}([^\\/].*)$/s.exec(href)
    if (named) element.setAttribute('href', `https://${named[1]}`)
    else element.removeAttribute('href')
  })
  if (askBeforeLinks) document.querySelectorAll('a[href],area[href]').forEach(element => {
    let url: URL
    try { url = new URL(element.getAttribute('href')!.trim()) } catch { return }
    if (url.protocol === 'https:' || url.protocol === 'http:') element.setAttribute('href', leaveAddress(url.href))
  })
  annotateTables(document)
  return document.body.innerHTML
}

// annotateTables separates the two jobs mail gives a table. A header row or an
// explicit border means the table holds data and should be ruled; anything else is
// scaffolding for a layout and is left alone. Outermost tables also get a scroll
// wrapper, since a fixed pixel width wider than the pane is the norm in newsletters.
function annotateTables(document: Document) {
  document.querySelectorAll('table').forEach(table => {
    // Both tests must look at the table's own cells only. querySelector('th')
    // searches descendants, so a wrapper holding one data table deep inside was
    // ruled too — in a GitHub notification that marked 7 of 24 tables and drew a
    // border around every layout spacer, which is the grid of empty boxes that
    // made the message look broken.
    const cells = ownCells(table)
    const border = Number(table.getAttribute('border') ?? '0')
    if (cells.some(cell => cell.tagName === 'TH') || border > 0) {
      table.classList.add('nexusmail-data')
      cells.forEach(cell => cell.classList.add('nexusmail-cell'))
    }
    // closest() starts at the element itself, so the ancestor test has to begin
    // one level up; a nested table must not get its own scroll box.
    if (table.parentElement?.closest('table')) return
    const wrapper = document.createElement('div')
    wrapper.className = 'nexusmail-scroll'
    table.replaceWith(wrapper)
    wrapper.append(table)
  })
}

// ownCells returns the cells this table owns, excluding those belonging to a
// nested table.
function ownCells(table: HTMLTableElement) {
  return Array.from(table.querySelectorAll<HTMLTableCellElement>('th,td'))
    .filter(cell => cell.closest('table') === table)
}
