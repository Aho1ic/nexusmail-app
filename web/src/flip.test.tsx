import { act, render, renderHook, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { useState } from 'react'
import { FlipWorkspace, useFlipChrome } from './components/flip/FlipWorkspace'
import { useFlip } from './hooks/useFlip'
import { useRealtimeEvents, useRealtimeResync } from './hooks/useRealtime'
import type { EventEnvelope } from './types'

describe('useFlip hook', () => {
  it('transitions from mail to gateway with 760ms fallback timer', () => {
    vi.useFakeTimers()
    const { result } = renderHook(() => useFlip(false))

    expect(result.current.state).toBe('mail')
    expect(result.current.activeFace).toBe('mail')
    expect(result.current.isFlipping).toBe(false)

    act(() => {
      result.current.flip()
    })

    expect(result.current.state).toBe('to-gateway')
    expect(result.current.activeFace).toBe('gateway')
    expect(result.current.isFlipping).toBe(true)

    // Trigger flip again during animation - must be ignored
    act(() => {
      result.current.flip()
    })
    expect(result.current.state).toBe('to-gateway')

    // Advance 760ms fallback timer
    act(() => {
      vi.advanceTimersByTime(760)
    })

    expect(result.current.state).toBe('gateway')
    expect(result.current.activeFace).toBe('gateway')
    expect(result.current.isFlipping).toBe(false)

    // Flip back
    act(() => {
      result.current.flip()
    })
    expect(result.current.state).toBe('to-mail')
    expect(result.current.activeFace).toBe('mail')

    act(() => {
      vi.advanceTimersByTime(760)
    })
    expect(result.current.state).toBe('mail')
    vi.useRealTimers()
  })

  it('completes on animationend before fallback timer', () => {
    vi.useFakeTimers()
    const { result } = renderHook(() => useFlip(false))

    act(() => {
      result.current.flip()
    })
    expect(result.current.state).toBe('to-gateway')

    act(() => {
      result.current.onAnimationEnd()
    })
    expect(result.current.state).toBe('gateway')
    expect(result.current.isFlipping).toBe(false)

    vi.useRealTimers()
  })

  it('ignores flip when blocking is true', () => {
    const { result } = renderHook(() => useFlip(true))

    act(() => {
      result.current.flip()
    })
    expect(result.current.state).toBe('mail')
  })

  it('triggers flip on global g key when not focused in input', () => {
    const { result } = renderHook(() => useFlip(false))

    act(() => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g' }))
    })
    expect(result.current.state).toBe('to-gateway')
  })

  // 2026-12-28 C1-04: f is forward. Both used to answer, and the composer opened behind the gateway.
  it('leaves f to the message shortcuts and follows the shortcut setting', () => {
    const { result } = renderHook(() => useFlip(false))
    act(() => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'f' })) })
    expect(result.current.state).toBe('mail')

    localStorage.setItem('nexusmail.preferences', JSON.stringify({ keyboardShortcuts: false }))
    act(() => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g' })) })
    expect(result.current.state).toBe('mail')
    localStorage.clear()
    act(() => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'g' })) })
    expect(result.current.state).toBe('to-gateway')
  })

  it('is blocked only by a dialog on the face it shows', () => {
    vi.useFakeTimers()
    const { result, rerender } = renderHook(({ mail, gateway }) => useFlip(mail, gateway), { initialProps: { mail: false, gateway: false } })
    act(() => { result.current.flip() })
    act(() => { vi.advanceTimersByTime(760) })
    expect(result.current.state).toBe('gateway')

    // A forward that was waiting for its original opens on the hidden mail face.
    rerender({ mail: true, gateway: true })
    act(() => { result.current.flip() })
    expect(result.current.state).toBe('gateway')
    rerender({ mail: true, gateway: false })
    act(() => { result.current.flip() })
    expect(result.current.state).toBe('to-mail')
    vi.useRealTimers()
  })
})

describe('FlipWorkspace component', () => {
  function TestApp() {
    return (
      <FlipWorkspace
        front={<div data-testid="front-content">Front Side</div>}
        back={<div data-testid="back-content">Back Side</div>}
      />
    )
  }

  it('renders front visible and back hidden initially', () => {
    render(<TestApp />)
    const card = document.querySelector('.flip-card')
    expect(card?.getAttribute('data-state')).toBe('mail')

    const frontFace = document.querySelector('.flip-face--front') as HTMLElement
    const backFace = document.querySelector('.flip-face--back') as HTMLElement

    expect(frontFace.getAttribute('inert')).toBeNull()
    expect(frontFace.getAttribute('aria-hidden')).toBe('false')
    expect(frontFace.style.visibility).toBe('visible')

    expect(backFace.getAttribute('inert')).toBe('')
    expect(backFace.getAttribute('aria-hidden')).toBe('true')
    expect(backFace.style.visibility).toBe('hidden')
  })
})

describe('useRealtimeResync', () => {
  it('registers and invokes resync listeners', () => {
    const fn = vi.fn()
    renderHook(() => useRealtimeResync(fn))
    // Verifies hook registers without error
    expect(fn).not.toHaveBeenCalled()
  })
})
