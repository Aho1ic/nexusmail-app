import { withoutUnseen } from './recipients'

// What an attached file really is, where its name says something else, by the apps' rules (AttachmentDisguise.swift): from
// the name alone. A program that is called like a document ("合同.pdf.exe") and the kinds of script nobody sends but to do
// harm are marked; an installer or an archive that says it is one is what people send each other.

const programs = new Set(['exe', 'scr', 'com', 'bat', 'cmd', 'pif', 'msi', 'js', 'jse', 'vbs', 'vbe', 'wsf', 'wsh', 'hta', 'lnk', 'ps1', 'jar', 'cpl', 'reg', 'scf',
  'iso', 'img', 'app', 'command', 'pkg', 'dmg', 'apk', 'xll'])
const scripts = new Set(['scr', 'pif', 'vbs', 'vbe', 'jse', 'wsf', 'wsh', 'hta', 'lnk', 'cpl', 'scf', 'xll'])
const documents = new Set(['pdf', 'doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx', 'txt', 'csv', 'rtf', 'odt', 'ods', 'ofd', 'wps', 'et', 'dps', 'pages', 'numbers', 'key',
  'jpg', 'jpeg', 'png', 'gif', 'heic', 'webp', 'bmp', 'tif', 'tiff', 'mp3', 'mp4', 'mov', 'wav', 'html', 'htm', 'eml', 'zip', 'rar', '7z'])
const pages = new Set(['html', 'htm', 'shtml', 'xhtml', 'mht', 'mhtml', 'svg'])
const macros = new Set(['docm', 'dotm', 'xlsm', 'xltm', 'xlam', 'pptm', 'potm', 'ppsm', 'ppam'])

// ending: ".exe", as it stands at the end. claims: what it is dressed up as, in capitals.
export type Disguise = { ending: string; claims?: string }

function partsOf(filename: string) {
  // Dots of other scripts and spaces before the last dot are ways to push the real ending out of sight.
  return withoutUnseen(filename).replace(/．/g, '.').split('.').filter(part => part !== '').map(part => part.trim().toLowerCase())
}

export function disguiseOf(filename: string): Disguise | null {
  const parts = partsOf(filename)
  const last = parts.at(-1)
  if (parts.length < 2 || !last || !programs.has(last)) return null
  const word = parts.slice(0, -1).filter(part => part !== '').at(-1)
  const inner = parts.length > 2 && word && documents.has(word) ? word : undefined
  if (!inner && !scripts.has(last)) return null
  return { ending: `.${last}`, ...(inner && { claims: inner.toUpperCase() }) }
}

// A file that is what it says and worth a look before it is opened: a web page, which is how a faked sign-in page comes,
// and an Office file with macros.
export function cautionOf(filename: string): '网页文件' | '带宏' | null {
  const parts = partsOf(filename)
  const last = parts.at(-1)
  if (parts.length < 2 || !last) return null
  return pages.has(last) ? '网页文件' : macros.has(last) ? '带宏' : null
}
