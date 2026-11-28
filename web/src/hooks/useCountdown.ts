import { useSyncExternalStore } from 'react'

let serverSkew = 0
let currentSnapshot = Date.now()
const tickerListeners = new Set<() => void>()
let tickerInterval: number | null = null

function updateTicker() {
  currentSnapshot = Date.now() + serverSkew
  tickerListeners.forEach(listener => listener())
}

function startTicker() {
  if (tickerInterval === null && typeof window !== 'undefined') {
    currentSnapshot = Date.now() + serverSkew
    tickerInterval = window.setInterval(updateTicker, 1000)
  }
}

function stopTicker() {
  if (tickerInterval !== null && typeof window !== 'undefined') {
    window.clearInterval(tickerInterval)
    tickerInterval = null
  }
}

if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) {
      stopTicker()
    } else if (tickerListeners.size > 0) {
      startTicker()
      updateTicker()
    }
  })
}

function subscribe(callback: () => void) {
  tickerListeners.add(callback)
  if (tickerListeners.size === 1 && !document.hidden) {
    startTicker()
  }
  return () => {
    tickerListeners.delete(callback)
    if (tickerListeners.size === 0) {
      stopTicker()
    }
  }
}

function getSnapshot() {
  return currentSnapshot
}

export function setServerSkew(serverTime: number) {
  serverSkew = serverTime - Date.now()
  currentSnapshot = Date.now() + serverSkew
  updateTicker()
}

export function useCurrentTime(): number {
  return useSyncExternalStore(subscribe, getSnapshot, () => currentSnapshot)
}

export function useCountdown(expiresAt: number | null | undefined): {
  remainingSeconds: number | null
  isExpired: boolean
  isPinned: boolean
  formatted: string
} {
  const now = useCurrentTime()

  if (expiresAt === null || expiresAt === undefined) {
    return {
      remainingSeconds: null,
      isExpired: false,
      isPinned: true,
      formatted: '∞',
    }
  }

  const remainingMs = expiresAt - now
  const remainingSeconds = Math.max(0, Math.floor(remainingMs / 1000))
  const isExpired = remainingSeconds <= 0

  const minutes = Math.floor(remainingSeconds / 60)
  const seconds = remainingSeconds % 60
  const formatted = `${minutes}:${seconds.toString().padStart(2, '0')}`

  return {
    remainingSeconds,
    isExpired,
    isPinned: false,
    formatted,
  }
}
