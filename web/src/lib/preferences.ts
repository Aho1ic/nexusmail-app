import { normalizeHexColor } from './accountColors'

export type Preferences = {
  desktopNotifications: boolean
  verificationCodeNotifications: boolean
  autoLoadRemoteImages: boolean
  keyboardShortcuts: boolean
  // Collapse every loaded message from one sender into one stack row.
  stackBySender: boolean
  // Gmail-style consecutive runs only; overrides stackBySender when both are on.
  // Opening a consecutive stack also marks its unread mail read.
  stackConsecutive: boolean
  // account id (as string) -> #rrggbb. Colours are identity chrome, not session
  // state, so they ride with the other preferences in localStorage rather than
  // earning a server round-trip and a contract field.
  accountColors: Record<string, string>
  // account id (as string) -> signature, inserted below the cursor in new mail,
  // replies and forwards from that account. Browser-local like the colours: the
  // Mac keeps its signatures on the device too, and neither leaves for the server.
  signatures: Record<string, string>
  // account id (as string) -> a short tag shown beside the sender in the list and
  // the reading pane, the Mac's 邮箱标签. Empty means no tag.
  accountTags: Record<string, string>
  // Show where a link in a message goes, and open it only then.
  askBeforeLinks: boolean
  // The size of a message's text, in the steps of the apps. Of this browser alone: every screen is another.
  textSize: number
  // Addresses whose pictures are shown without asking.
  pictureSenders: string[]
  // The buttons on a row of the list while the mouse is over it. They stand in the order of rowActionChoices.
  rowActions: RowAction[]
}

export const rowActionChoices = ['read', 'star', 'archive', 'trash'] as const
export type RowAction = typeof rowActionChoices[number]

export const defaultTextSize = 16
export const textSizes = { least: 14, most: 22 }
const mostPictureSenders = 500

export const signatureLimit = 4096
export const tagLimit = 8

const storageKey = 'nexusmail.preferences'

// Defaults preserve the behaviour the app had before settings existed: notify on
// arrival, block remote images until asked, and keep the single-key shortcuts.
export const defaultPreferences: Preferences = {
  desktopNotifications: true,
  verificationCodeNotifications: true,
  autoLoadRemoteImages: false,
  keyboardShortcuts: true,
  stackBySender: false,
  stackConsecutive: false,
  accountColors: {},
  signatures: {},
  accountTags: {},
  askBeforeLinks: true,
  textSize: defaultTextSize,
  pictureSenders: [],
  rowActions: [...rowActionChoices],
}

function coerce(value: unknown, fallback: boolean) {
  return typeof value === 'boolean' ? value : fallback
}

// Stored colour maps come from free-typed hex and older shapes, so every entry is
// re-validated; anything that is not a colour is dropped and the account falls
// back to its palette slot.
function coerceColors(value: unknown): Record<string, string> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {}
  const out: Record<string, string> = {}
  for (const [key, raw] of Object.entries(value as Record<string, unknown>)) {
    const hex = typeof raw === 'string' ? normalizeHexColor(raw) : null
    if (hex) out[key] = hex
  }
  return out
}

// Free text keyed by account id. Anything that is not a string is dropped and the
// value is cut to its limit, so a hand-edited store cannot grow the composer body
// or the list row without bound.
function coerceTexts(value: unknown, limit: number): Record<string, string> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {}
  const out: Record<string, string> = {}
  for (const [key, raw] of Object.entries(value as Record<string, unknown>)) {
    if (typeof raw === 'string' && raw.trim()) out[key] = Array.from(raw).slice(0, limit).join('')
  }
  return out
}

function coerceSize(value: unknown) {
  return typeof value === 'number' && Number.isInteger(value) && value >= textSizes.least && value <= textSizes.most ? value : defaultTextSize
}

// rememberPictures adds an address to those whose pictures are shown, or takes it off. The oldest make way.
export function rememberPictures(senders: string[], address: string, remember: boolean) {
  const others = senders.filter(item => item !== address)
  return remember ? [...others, address].slice(-mostPictureSenders) : others
}

// The tag to draw for an account, trimmed; empty when none was set.
export function accountTag(preferences: Pick<Preferences, 'accountTags'>, accountID: number) {
  return (preferences.accountTags[String(accountID)] ?? '').trim()
}

// localStorage throws in private browsing modes and when storage is blocked, and
// stored values can be stale from an older shape, so every field falls back to
// its default rather than letting the app render with undefined settings.
export function loadPreferences(): Preferences {
  try {
    const raw = localStorage.getItem(storageKey)
    return raw ? readPreferences(JSON.parse(raw)) : defaultPreferences
  } catch { return defaultPreferences }
}

function readPreferences(value: unknown): Preferences {
  const parsed = value as Record<string, unknown> | null
  return {
    desktopNotifications: coerce(parsed?.desktopNotifications, defaultPreferences.desktopNotifications),
    verificationCodeNotifications: coerce(parsed?.verificationCodeNotifications, defaultPreferences.verificationCodeNotifications),
    autoLoadRemoteImages: coerce(parsed?.autoLoadRemoteImages, defaultPreferences.autoLoadRemoteImages),
    keyboardShortcuts: coerce(parsed?.keyboardShortcuts, defaultPreferences.keyboardShortcuts),
    stackBySender: coerce(parsed?.stackBySender, defaultPreferences.stackBySender),
    stackConsecutive: coerce(parsed?.stackConsecutive, defaultPreferences.stackConsecutive),
    accountColors: coerceColors(parsed?.accountColors),
    signatures: coerceTexts(parsed?.signatures, signatureLimit),
    accountTags: coerceTexts(parsed?.accountTags, tagLimit),
    askBeforeLinks: coerce(parsed?.askBeforeLinks, defaultPreferences.askBeforeLinks),
    textSize: coerceSize(parsed?.textSize),
    pictureSenders: Array.isArray(parsed?.pictureSenders) ? parsed.pictureSenders.filter(item => typeof item === 'string').slice(-mostPictureSenders) : [],
    rowActions: Array.isArray(parsed?.rowActions) ? rowActionChoices.filter(action => (parsed.rowActions as unknown[]).includes(action)) : defaultPreferences.rowActions,
  }
}

// restoredPreferences is what a backup adds to this browser's settings. What was changed here stays; only what is still as it
// came is taken from the backup. accounts says which number of the backup is which here. What a browser remembers for the
// number of an account that was only just added belongs to another one, from before.
export function restoredPreferences(current: Preferences, saved: unknown, accounts: { backup_id: number; id: number; added: boolean }[]): Partial<Preferences> {
  const old = readPreferences(saved)
  const patch: Partial<Preferences> = {}
  const take = <K extends keyof Preferences>(key: K) => {
    if (JSON.stringify(current[key]) === JSON.stringify(defaultPreferences[key])) patch[key] = old[key]
  }
  for (const key of ['desktopNotifications', 'verificationCodeNotifications', 'autoLoadRemoteImages', 'keyboardShortcuts', 'stackBySender', 'stackConsecutive', 'askBeforeLinks', 'textSize', 'rowActions'] as const) take(key)
  for (const key of ['accountColors', 'signatures', 'accountTags'] as const) {
    const next = { ...current[key] }
    for (const account of accounts) {
      const mine = String(account.id), theirs = old[key][String(account.backup_id)]
      if (account.added) delete next[mine]
      if (theirs && !next[mine]) next[mine] = theirs
    }
    patch[key] = next
  }
  patch.pictureSenders = [...new Set([...old.pictureSenders, ...current.pictureSenders])].slice(-mostPictureSenders)
  return patch
}

export function savePreferences(value: Preferences) {
  try { localStorage.setItem(storageKey, JSON.stringify(value)) } catch { /* preferences are best-effort */ }
}

export function notificationPermission(): NotificationPermission | 'unsupported' {
  try { return 'Notification' in window ? Notification.permission : 'unsupported' }
  catch { return 'unsupported' }
}

export async function requestNotificationPermission(): Promise<NotificationPermission | 'unsupported'> {
  try {
    if (!('Notification' in window)) return 'unsupported'
    return await Notification.requestPermission()
  } catch { return 'unsupported' }
}
