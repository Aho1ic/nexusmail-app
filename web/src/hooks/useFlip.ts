import { useCallback, useEffect, useRef, useState } from 'react'
import { loadPreferences } from '../lib/preferences'

export type FlipState = 'mail' | 'to-gateway' | 'gateway' | 'to-mail'
export type Face = 'mail' | 'gateway'

// A dialog blocks the flip only on the face it is on. One opened on the mail face while
// the flip was under way (a forward waits for its original) kept the gateway face from
// turning back: the button and the key did nothing (2026-12-28 C1-04).
export function useFlip(mailBlocked: boolean, gatewayBlocked = mailBlocked) {
  const [state, setState] = useState<FlipState>('mail')
  const blocking = state === 'gateway' || state === 'to-gateway' ? gatewayBlocked : mailBlocked
  const timerRef = useRef<number | null>(null)

  const clearFallback = useCallback(() => {
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current)
      timerRef.current = null
    }
  }, [])

  const flip = useCallback(() => {
    if (blocking) return
    setState(current => {
      if (current === 'mail') {
        return 'to-gateway'
      }
      if (current === 'gateway') {
        return 'to-mail'
      }
      return current // ignore triggers during transition
    })
  }, [blocking])

  // Handle transition completion and 760ms fallback timer
  useEffect(() => {
    if (state === 'to-gateway') {
      clearFallback()
      timerRef.current = window.setTimeout(() => {
        setState('gateway')
      }, 760)
    } else if (state === 'to-mail') {
      clearFallback()
      timerRef.current = window.setTimeout(() => {
        setState('mail')
      }, 760)
    } else {
      clearFallback()
    }
    return clearFallback
  }, [state, clearFallback])

  const onAnimationEnd = useCallback(() => {
    setState(current => {
      if (current === 'to-gateway') {
        clearFallback()
        return 'gateway'
      }
      if (current === 'to-mail') {
        clearFallback()
        return 'mail'
      }
      return current
    })
  }, [clearFallback])

  // The 'g' key turns the page over. It used to be 'f', which the open message's shortcuts
  // use for forward: both answered, and the composer opened behind the gateway. It is one of
  // the single-key shortcuts, so the setting that turns those off turns it off too; read when
  // the key is pressed, because the setting lives in the face, below this hook.
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (blocking) return
      if (e.key === 'g' || e.key === 'G') {
        if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || e.repeat) return
        const target = e.target as HTMLElement | null
        if (!target) return
        const tag = target.tagName
        if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable) return
        if (!loadPreferences().keyboardShortcuts) return
        e.preventDefault()
        flip()
      }
    }
    window.addEventListener('keydown', handleKeyDown)
    return () => window.removeEventListener('keydown', handleKeyDown)
  }, [blocking, flip])

  const activeFace: Face = (state === 'gateway' || state === 'to-gateway') ? 'gateway' : 'mail'
  const isFlipping = state === 'to-gateway' || state === 'to-mail'

  return {
    state,
    activeFace,
    isFlipping,
    flip,
    onAnimationEnd,
  }
}
