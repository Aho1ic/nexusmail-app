import type { ComposeMode } from './compose'
import type { Attachment, Draft, Message } from '../types'

// One file that goes with the mail, as the list under the subject shows it. Every file the server will send is
// listed, including those stored with a draft opened again: the list used to show only a new forward's files, and
// a reopened draft sent its earlier attachments unseen to whoever it was now addressed to (2026-12-18 R05). Each
// file keeps its own state, so one that failed is not forgotten when the next one succeeds (R06).
export type FileItem = {
  key: number
  name: string
  size?: number
  // stored: already on the server with the draft; chosen: picked here; forward: copied from the original.
  origin: 'stored' | 'chosen' | 'forward'
  // pending: a forward's file waiting for the first save, which gives it a draft to go to.
  state: 'pending' | 'uploading' | 'added' | 'failed'
  id?: number
  file?: File
  source?: Attachment
  // Removed while its upload ran: the stored copy is deleted when the upload answers.
  removed?: boolean
}

// What a composer had on it when the session ended under it: nothing can be stored without a session, and the sign-in
// page takes the place of everything. It is kept in this tab's memory alone, never in Web Storage, until somebody has
// signed in here again.
export type HeldCompose = {
  accountID: number
  to: string; cc: string; bcc: string; subject: string; body: string
  draft: Draft | null
  replyTo: Message | null
  mode: ComposeMode
  sourceMessageID?: number
  files: FileItem[]
}

let held: HeldCompose | null = null

export function holdCompose(value: HeldCompose) {
  // An upload cut off with the session is tried again from the file, which the page still has.
  held = { ...value, files: value.files.filter(item => !item.removed).map(item => item.state === 'uploading' ? { ...item, state: 'failed' as const } : item) }
}

export function heldCompose() { return held }

export function forgetHeldCompose() { held = null }
