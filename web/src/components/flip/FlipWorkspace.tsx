import React, { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react'
import { useFlip, type Face } from '../../hooks/useFlip'

export type { Face } from '../../hooks/useFlip'

export interface FlipChromeContextValue {
  face: Face
  active: boolean
  flipping: boolean
  flip: () => void
  setBlocking: (blocking: boolean) => void
}

const FlipChromeContext = createContext<FlipChromeContextValue | null>(null)

export function useFlipChrome(): FlipChromeContextValue {
  const ctx = useContext(FlipChromeContext)
  if (!ctx) {
    return {
      face: 'mail',
      active: true,
      flipping: false,
      flip: () => {},
      setBlocking: () => {},
    }
  }
  return ctx
}

interface FlipWorkspaceProps {
  front: ReactNode
  back?: ReactNode
}

export function FlipWorkspace({ front, back }: FlipWorkspaceProps) {
  const [mailBlocked, setMailBlocked] = useState(false)
  const [gatewayBlocked, setGatewayBlocked] = useState(false)
  const [hasFlipped, setHasFlipped] = useState(false)
  const { state, activeFace, isFlipping, flip, onAnimationEnd } = useFlip(mailBlocked, gatewayBlocked)

  const gatewayHeadingRef = useRef<HTMLHeadingElement | null>(null)
  const mailHeadingRef = useRef<HTMLHeadingElement | null>(null)

  // Keep alive after first flip
  useEffect(() => {
    if (state !== 'mail') {
      setHasFlipped(true)
    }
  }, [state])

  // Focus management on stationary state arrival
  useEffect(() => {
    if (state === 'gateway') {
      gatewayHeadingRef.current?.focus()
    } else if (state === 'mail') {
      mailHeadingRef.current?.focus()
    }
  }, [state])

  // Context value for front face
  const frontContextValue: FlipChromeContextValue = {
    face: state === 'to-gateway' ? 'mail' : state === 'to-mail' ? 'gateway' : state,
    active: state === 'mail',
    flipping: isFlipping,
    flip,
    setBlocking: setMailBlocked,
  }

  // Context value for back face
  const backContextValue: FlipChromeContextValue = {
    face: state === 'to-gateway' ? 'mail' : state === 'to-mail' ? 'gateway' : state,
    active: state === 'gateway',
    flipping: isFlipping,
    flip,
    setBlocking: setGatewayBlocked,
  }

  return (
    // A div, not main: MailboxApp's reading pane is the document's one <main>
    // landmark, and shadowing it breaks every consumer that queries it.
    <div
      className="app-stage flip-viewport relative isolate h-screen overflow-hidden p-0 text-ink md:p-2"
    >
      <div aria-hidden className="pointer-events-none absolute -left-16 -top-24 hidden h-[26rem] w-[26rem] rounded-full bg-sage/70 blur-[110px] md:block" />
      <div aria-hidden className="pointer-events-none absolute -bottom-28 -right-20 hidden h-[30rem] w-[30rem] rounded-full bg-coral/20 blur-[120px] md:block" />
      <div aria-hidden className="pointer-events-none absolute -top-32 right-1/4 hidden h-[22rem] w-[22rem] rounded-full bg-pine/10 blur-[130px] lg:block" />

      <div
        className="flip-card"
        data-state={state}
        onAnimationEnd={onAnimationEnd}
      >
        {/* Front Face: MailboxApp */}
        <div
          className="flip-face flip-face--front"
          inert={state === 'gateway' || state === 'to-gateway' ? true : undefined}
          aria-hidden={state === 'gateway' || state === 'to-gateway'}
          style={{
            visibility: state === 'gateway' ? 'hidden' : 'visible',
          }}
        >
          <FlipChromeContext.Provider value={frontContextValue}>
            <div className={`h-full w-full ${isFlipping ? 'is-flipping' : ''}`}>
              <span ref={mailHeadingRef} tabIndex={-1} className="sr-only">
                主邮箱
              </span>
              {front}
            </div>
          </FlipChromeContext.Provider>
        </div>

        {/* Back Face: GatewayWorkspace (mounted on first flip, then kept alive) */}
        <div
          className="flip-face flip-face--back"
          inert={state === 'mail' || state === 'to-mail' ? true : undefined}
          aria-hidden={state === 'mail' || state === 'to-mail'}
          style={{
            visibility: state === 'mail' ? 'hidden' : 'visible',
          }}
        >
          <FlipChromeContext.Provider value={backContextValue}>
            <div className={`h-full w-full ${isFlipping ? 'is-flipping' : ''}`}>
              <span ref={gatewayHeadingRef} tabIndex={-1} className="sr-only">
                临时邮箱网关
              </span>
              {hasFlipped ? back : null}
            </div>
          </FlipChromeContext.Provider>
        </div>
      </div>

    </div>
  )
}
