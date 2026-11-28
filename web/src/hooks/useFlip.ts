import { useCallback, useEffect, useRef, useState } from 'react'

export type FlipState = 'mail' | 'to-gateway' | 'gateway' | 'to-mail'
export type Face = 'mail' | 'gateway'

export function useFlip(blocking: boolean) {
  const [state, setState] = useState<FlipState>('mail')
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

  // Global 'f' key shortcut
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (blocking) return
      if (e.key === 'f' || e.key === 'F') {
        if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || e.repeat) return
        const target = e.target as HTMLElement | null
        if (!target) return
        const tag = target.tagName
        if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable) return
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
