import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, isAuthenticated, onSessionInvalidated } from './api'

const csrfKey = 'nexusmail.csrf'
const expiryKey = 'nexusmail.session-expires'

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

function unauthorized() {
  return json({ error: { code: 'unauthorized', message: 'invalid session or CSRF token' } }, 401)
}

describe('API session transport', () => {
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    vi.stubGlobal('fetch', vi.fn())
  })

  it('stores CSRF after login and sends it on mutations', async () => {
    const fetchMock = vi.mocked(fetch)
    fetchMock
      .mockResolvedValueOnce(new Response(JSON.stringify({ csrf_token: 'csrf-value' }), { status: 201, headers: { 'content-type': 'application/json' } }))
      .mockResolvedValueOnce(new Response(JSON.stringify({ items: [] }), { status: 200, headers: { 'content-type': 'application/json' } }))

    await api.login('x'.repeat(32))
    await api.addAccount({ provider: 'qq' })

    const login = fetchMock.mock.calls[0]
    expect(login[0]).toBe('/api/v1/auth/session')
    expect((login[1]?.headers as Headers).get('X-CSRF-Token')).toBeNull()
    const mutation = fetchMock.mock.calls[1]
    expect((mutation[1]?.headers as Headers).get('X-CSRF-Token')).toBe('csrf-value')
    expect(mutation[1]?.credentials).toBe('include')
  })

  it('shares the CSRF token after login without storing the API key', async () => {
    vi.mocked(fetch).mockResolvedValue(json({ csrf_token: 'new-csrf' }, 201))
    await api.login('x'.repeat(32))

    expect(localStorage.getItem(csrfKey)).toBe('new-csrf')
    expect(sessionStorage.getItem(csrfKey)).toBeNull()
    expect(Object.values(localStorage)).not.toContain('x'.repeat(32))
    expect(isAuthenticated()).toBe(true)
  })

  it('uses the shared token instead of an older tab-local token on mark-read', async () => {
    sessionStorage.setItem(csrfKey, 'old-tab-csrf')
    localStorage.setItem(csrfKey, 'current-cookie-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ is_read: true }))

    await api.patchMessage(7, { is_read: true })

    const [, init] = vi.mocked(fetch).mock.calls[0]
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('current-cookie-csrf')
  })

  it('accepts a legacy tab token until a shared session is established', async () => {
    sessionStorage.setItem(csrfKey, 'legacy-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ is_read: true }))

    expect(isAuthenticated()).toBe(true)
    await api.patchMessage(7, { is_read: true })
    expect(new Headers(vi.mocked(fetch).mock.calls[0][1]?.headers).get('X-CSRF-Token')).toBe('legacy-csrf')
  })

  it.each([
    ['read', () => api.accounts()],
    ['mark-read', () => api.patchMessage(7, { is_read: true })],
    ['bulk mark-read', () => api.markAllRead(new URLSearchParams({ folder: 'inbox' }))],
  ])('clears invalid session state on a 401 from %s without replaying the request', async (_, call) => {
    sessionStorage.setItem(csrfKey, 'old-tab-csrf')
    localStorage.setItem(csrfKey, 'expired-csrf')
    vi.mocked(fetch).mockResolvedValue(unauthorized())

    await expect(call()).rejects.toMatchObject({ status: 401, code: 'unauthorized' })

    expect(isAuthenticated()).toBe(false)
    expect(sessionStorage.getItem(csrfKey)).toBeNull()
    expect(localStorage.getItem(csrfKey)).toBeFalsy()
    expect(fetch).toHaveBeenCalledTimes(1)
  })

  it.each([403, 409, 500, 503])('does not discard the session on HTTP %s', async status => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'failed', message: 'request failed' } }, status))

    await expect(api.patchMessage(7, { is_read: true })).rejects.toMatchObject({ status })
    expect(localStorage.getItem(csrfKey)).toBe('current-csrf')
  })

  it('keeps login rejection separate from an existing session', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'invalid_api_key', message: 'invalid API key' } }, 401))

    await expect(api.login('x'.repeat(32))).rejects.toMatchObject({ status: 401 })
    expect(localStorage.getItem(csrfKey)).toBe('current-csrf')
    expect(new Headers(vi.mocked(fetch).mock.calls[0][1]?.headers).get('X-CSRF-Token')).toBeNull()
  })

  it('does not let a late 401 erase a newer login', async () => {
    sessionStorage.setItem(csrfKey, 'old-csrf')
    let rejectOld!: (response: Response) => void
    vi.mocked(fetch)
      .mockReturnValueOnce(new Promise<Response>(resolve => { rejectOld = resolve }))
      .mockResolvedValueOnce(json({ csrf_token: 'new-csrf' }, 201))
    const oldRequest = api.patchMessage(7, { is_read: true })
    const rejected = expect(oldRequest).rejects.toMatchObject({ status: 401 })

    await api.login('x'.repeat(32))
    rejectOld(unauthorized())
    await rejected

    expect(localStorage.getItem(csrfKey)).toBe('new-csrf')
    expect(isAuthenticated()).toBe(true)
    expect(fetch).toHaveBeenCalledTimes(2)
  })

  // S13 of review round 2: a failed logout used to clear everything, so the user
  // was told they were signed out while the server session (and its cookie) lived
  // on, with nothing left to retry the revocation with.
  it('locks locally when logout cannot reach the server, and revokes once it can', async () => {
    sessionStorage.setItem(csrfKey, 'old-tab-csrf')
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockRejectedValue(new TypeError('Failed to fetch'))

    await expect(api.logout()).resolves.toBe('locked')

    expect(isAuthenticated()).toBe(false)
    expect(api.logoutPending()).toBe(true)

    vi.mocked(fetch).mockReset()
    vi.mocked(fetch).mockResolvedValue(new Response(null, { status: 204 }))
    await expect(api.finishPendingLogout()).resolves.toBe('revoked')
    const [path, init] = vi.mocked(fetch).mock.calls[0]
    expect(path).toBe('/api/v1/auth/session')
    expect(init?.method).toBe('DELETE')
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('current-csrf')
    expect(api.logoutPending()).toBe(false)
    expect(localStorage.getItem(csrfKey)).toBeFalsy()
    await expect(api.finishPendingLogout()).resolves.toBe('none')
  })

  it('reports a server that could not revoke the session as locked, not revoked', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'session_revoke_failed', message: 'retry' } }, 503))
    await expect(api.logout()).resolves.toBe('locked')
    expect(isAuthenticated()).toBe(false)
    expect(api.logoutPending()).toBe(true)
  })

  it('treats a session the server no longer has as revoked', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(unauthorized())
    await expect(api.logout()).resolves.toBe('revoked')
    expect(api.logoutPending()).toBe(false)
    expect(isAuthenticated()).toBe(false)
  })

  // Review round 3, S13: the server tells a CSRF mismatch (the session is alive) and a failed check (503) apart from a
  // session that is gone, and the sign-out reports each as what it is.
  it('reports a sign-out the server could not match to the session as unverified', async () => {
    localStorage.setItem(csrfKey, 'stale-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'csrf_mismatch', message: 'mismatch' } }, 403))
    await expect(api.logout()).resolves.toBe('unverified')
    expect(isAuthenticated()).toBe(false)
    // A retry would fail the same way, so none is left pending.
    expect(api.logoutPending()).toBe(false)
  })

  it('reports a session check the server could not make as locked', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'session_check_failed', message: 'retry' } }, 503))
    await expect(api.logout()).resolves.toBe('locked')
    expect(api.logoutPending()).toBe(true)
  })

  it('signs out on a CSRF mismatch from any request, as it does on a 401', async () => {
    localStorage.setItem(csrfKey, 'stale-csrf')
    vi.mocked(fetch).mockResolvedValue(json({ error: { code: 'csrf_mismatch', message: 'mismatch' } }, 403))
    await expect(api.patchMessage(7, { is_read: true })).rejects.toMatchObject({ status: 403, code: 'csrf_mismatch' })
    expect(isAuthenticated()).toBe(false)
  })

  it('a new login clears a pending revocation flag', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockRejectedValue(new TypeError('Failed to fetch'))
    await api.logout()
    vi.mocked(fetch).mockResolvedValue(json({ csrf_token: 'fresh', expires_at: Date.now() + 60_000 }, 201))
    await api.login('x'.repeat(32))
    expect(api.logoutPending()).toBe(false)
    expect(isAuthenticated()).toBe(true)
  })

  it('does not revive a legacy tab after another tab has logged out', async () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    vi.mocked(fetch).mockResolvedValue(new Response(null, { status: 204 }))
    await api.logout()

    sessionStorage.setItem(csrfKey, 'legacy-tab-csrf')
    expect(isAuthenticated()).toBe(false)
  })

  // The reported defect. The cookie carried a fixed Expires and was never renewed,
  // so it was gone 12 hours after login while the CSRF token in localStorage stayed
  // readable forever. `isAuthenticated()` therefore kept saying yes, the mailbox
  // mounted instead of the login screen, and the first mutation came back 401
  // `authentication required` - surfaced to the user as "标记已读失败".
  // The cookie now lives until the session's absolute cap (`expires_at`); an idle
  // session the server has already ended answers 401, which clears the local state.
  it('reports no session once the cookie deadline has passed', async () => {
    vi.mocked(fetch).mockResolvedValue(json({ csrf_token: 'csrf-value', expires_at: Date.now() + 60_000 }, 201))
    await api.login('x'.repeat(32))
    expect(isAuthenticated()).toBe(true)

    localStorage.setItem(expiryKey, String(Date.now() - 1))
    expect(isAuthenticated()).toBe(false)
  })

  it('records the deadline the server set and drops it on logout', async () => {
    const expiresAt = Date.now() + 12 * 60 * 60 * 1000
    vi.mocked(fetch).mockResolvedValue(json({ csrf_token: 'csrf-value', expires_at: expiresAt }, 201))
    await api.login('x'.repeat(32))
    expect(localStorage.getItem(expiryKey)).toBe(String(expiresAt))

    vi.mocked(fetch).mockResolvedValue(new Response(null, { status: 204 }))
    await api.logout()
    expect(localStorage.getItem(expiryKey)).toBeNull()
  })

  it('keeps a token stored before deadlines were recorded usable', () => {
    // Upgrading with a tab already logged in leaves a token and no deadline. It has
    // nothing to check against, so it must stay usable until its own 401 clears it.
    localStorage.setItem(csrfKey, 'pre-upgrade-csrf')
    expect(isAuthenticated()).toBe(true)
  })

  it('clears the deadline along with the token on a 401', async () => {
    localStorage.setItem(csrfKey, 'expired-csrf')
    localStorage.setItem(expiryKey, String(Date.now() + 60_000))
    vi.mocked(fetch).mockResolvedValue(unauthorized())

    await expect(api.accounts()).rejects.toMatchObject({ status: 401 })
    expect(localStorage.getItem(expiryKey)).toBeNull()
  })

  // The signal is a window event and App subscribes from an effect, so a 401 that
  // lands before the subscription emptied the token with nobody listening: the
  // mailbox stayed mounted with no session and every later action answered with the
  // server's raw `authentication required`.
  it('reports a session already cleared before the listener subscribed', async () => {
    localStorage.setItem(csrfKey, 'expired-csrf')
    vi.mocked(fetch).mockResolvedValue(unauthorized())
    await expect(api.accounts()).rejects.toMatchObject({ status: 401 })

    const listener = vi.fn()
    const stop = onSessionInvalidated(listener)
    expect(listener).toHaveBeenCalledTimes(1)
    stop()
  })

  it('stays quiet at subscribe time while the session is live', () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    const listener = vi.fn()
    const stop = onSessionInvalidated(listener)
    expect(listener).not.toHaveBeenCalled()
    stop()
  })

  it('reports a session whose deadline passed before the listener subscribed', () => {
    localStorage.setItem(csrfKey, 'current-csrf')
    localStorage.setItem(expiryKey, String(Date.now() - 1))
    const listener = vi.fn()
    const stop = onSessionInvalidated(listener)
    expect(listener).toHaveBeenCalledTimes(1)
    stop()
  })
})

describe('patchMessages', () => {
  const ids = Array.from({ length: 120 }, (_, index) => index + 1)
  const asked: number[][] = []
  const answer = (limit: number) => vi.fn(async (_: RequestInfo | URL, init?: RequestInit) => {
    const part = (JSON.parse(String(init!.body)) as { ids: number[] }).ids
    asked.push(part)
    if (asked.length > limit) return new Response('{"error":{"code":"provider_unavailable","message":"offline"}}', { status: 503, headers: { 'content-type': 'application/json' } })
    return new Response(JSON.stringify({ done: part, failed: [] }), { headers: { 'content-type': 'application/json' } })
  })
  beforeEach(() => { asked.length = 0 })
  afterEach(() => { vi.unstubAllGlobals() })

  it('asks for many in parts, and for all at once when the page is going away', async () => {
    vi.stubGlobal('fetch', answer(9))
    expect((await api.patchMessages(ids, { archive: true })).done).toEqual(ids)
    expect(asked.map(part => part.length)).toEqual([50, 50, 20])
    asked.length = 0
    await api.patchMessages(ids, { archive: true }, true)
    expect(asked.map(part => part.length)).toEqual([120])
  })

  it('keeps what was done when a later part fails', async () => {
    vi.stubGlobal('fetch', answer(1))
    const result = await api.patchMessages(ids, { archive: true })
    expect(result.done).toHaveLength(50)
    expect(result.failed).toHaveLength(70)
    expect(result.failed[0]).toEqual({ id: 51, code: 'provider_unavailable' })
    asked.length = 0
    vi.stubGlobal('fetch', answer(0))
    await expect(api.patchMessages(ids, { archive: true })).rejects.toThrow('offline')
  })
})
