import { useEffect, useRef } from 'react'
import type { Message } from '../types'

// dialogOpen suppresses every shortcut while a modal is up. The handler is bound to
// window and the dialogs render as siblings of the still-mounted mailbox, so with
// focus on a dialog button 'e' archived the message behind an open
// dialog — destructive, and not undoable from this UI — and 'c' mounted a second
// composer over the first.
//
// Modifier keys are ignored so Cmd/Ctrl+C stays copy and Cmd+E never archives.
// contentEditable is treated as text entry for the same reason INPUT is.
// The shortcuts that act on the open message beyond archive, matching the Mac
// reader's commands. Each only fires with a message selected.
export type MessageKeyActions = {
  reply?: () => void
  replyAll?: () => void
  forward?: () => void
  trash?: () => void
  toggleRead?: () => void
  toggleStar?: () => void
}

const messageKeys: Record<string, keyof MessageKeyActions> = { r: 'reply', a: 'replyAll', f: 'forward', '#': 'trash', u: 'toggleRead', s: 'toggleStar' }

export function useKeyboard(enabled: boolean, dialogOpen: boolean, messages: Message[], selected: Message | null, open: (message: Message) => void, compose: () => void, archive: () => void, actions: MessageKeyActions = {}) {
  useEffect(() => {
    if (!enabled || dialogOpen) return
    const handler = (event: KeyboardEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey || event.repeat) return
      const target = event.target as HTMLElement | null
      if (!target) return
      const tag = target.tagName
      if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable) return
      const index = selected ? messages.findIndex(item => item.id === selected.id) : -1
      if (event.key === 'j' && messages[index + 1]) open(messages[index + 1])
      if (event.key === 'k' && messages[Math.max(0, index - 1)]) open(messages[Math.max(0, index - 1)])
      if (event.key === 'c') compose()
      if (event.key === 'e' && selected) archive()
      const action = messageKeys[event.key]
      if (action && selected) actions[action]?.()
    }
    addEventListener('keydown', handler)
    return () => removeEventListener('keydown', handler)
  }, [enabled, dialogOpen, messages, selected, open, compose, archive, actions])
}

// The keys of the list itself. They are the ones every list has, with their modifier, so the setting for single keys does
// not turn them off. In a text field they stay with the text.
export function useListKeys(enabled: boolean, actions: { undo: () => boolean; chooseAll?: () => void; chooseNone?: () => void }) {
  const latest = useRef(actions)
  useEffect(() => { latest.current = actions })
  useEffect(() => {
    if (!enabled) return
    const handler = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement | null
      if (event.defaultPrevented || target && (['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName) || target.isContentEditable)) return
      if (event.key === 'Escape') { latest.current.chooseNone?.(); return }
      if (!(event.metaKey || event.ctrlKey) || event.altKey || event.shiftKey) return
      const key = event.key.toLowerCase()
      if (key === 'z' && latest.current.undo()) event.preventDefault()
      if (key === 'a' && latest.current.chooseAll) { event.preventDefault(); latest.current.chooseAll() }
    }
    addEventListener('keydown', handler)
    return () => removeEventListener('keydown', handler)
  }, [enabled])
}
