import type {
  Account, Attachment, BatchResult, Draft, DraftAttachment, DraftInput, Mailbox, MarkReadResult, Message, MessageDetails,
  MessagePage, MessagePatch, OAuthClientStatus, TempDomain, TempMailbox, TempMailboxesResponse,
  TempMessage, TempMessagePage, GatewayConfig, MailPolicy, PublicShare, PublicShareView, GatewayLog, DomainDNSInfo,
  TranslateDisclosure, SignInCodeStatus, SignInCodeSetup, BackupSummary, BackupPlan, PushTarget, PushTargetInput, PushTargetList, APIToken, APITokenList, NewAPIToken,
} from '../types'
const csrfKey = 'nexusmail.csrf'
const expiryKey = 'nexusmail.session-expires'
const sessionPath = '/api/v1/auth/session'
const sessionInvalidatedEvent = 'nexusmail:session-invalidated'
// Set when logout could not reach the server, or the server could not revoke the
// session: this browser is signed out (locked locally), but the server-side
// session and its cookie still exist. The CSRF token is kept so the revocation
// can be retried; finishPendingLogout() completes it.
const pendingRevokeKey = 'nexusmail.pending-revoke'

// The session cookie carries a fixed 12-hour Expires and is never renewed, so the
// browser drops it at a deadline the server told us at login. The CSRF token has no
// such deadline of its own: kept in localStorage it outlived the cookie, so
// `isAuthenticated()` still said yes long after the cookie was gone and the app
// mounted the mailbox instead of the login screen. The first mutation then reached
// the server with no cookie at all and came back 401 `authentication required`,
// which the user saw as "标记已读失败". Storing the deadline alongside the token is
// what makes the two expire together.
function sessionExpired() {
  const deadline = Number(localStorage.getItem(expiryKey) ?? sessionStorage.getItem(expiryKey) ?? 0)
  // A token stored before the deadline was recorded has none to check against, and
  // must stay usable: its 401, if it is past due, is what clears it.
  return deadline > 0 && Date.now() >= deadline
}

function csrfToken() {
  // Cookies are shared across tabs. Prefer the token from the latest login, with
  // a fallback for tabs opened before shared storage was introduced.
  return localStorage.getItem(csrfKey) ?? sessionStorage.getItem(csrfKey) ?? ''
}

function revokePending() { return localStorage.getItem(pendingRevokeKey) === '1' }

function lockLocally() {
  localStorage.setItem(pendingRevokeKey, '1')
  window.dispatchEvent(new Event(sessionInvalidatedEvent))
}

function clearSession() {
  localStorage.removeItem(pendingRevokeKey)
  sessionStorage.removeItem(csrfKey)
  sessionStorage.removeItem(expiryKey)
  localStorage.removeItem(expiryKey)
  // An empty shared value prevents a legacy tab from reviving its old token.
  localStorage.setItem(csrfKey, '')
  window.dispatchEvent(new Event(sessionInvalidatedEvent))
}

// The invalidation signal is a window event, and App only subscribes from an effect
// after its first render. A 401 that lands in that window - the mount-time feed
// loads all race it - emptied the token with nobody listening, so the mailbox stayed
// on screen with no session and every later action answered with the server's raw
// `authentication required`. Reporting an already-cleared session at subscribe time
// makes the signal impossible to miss, whenever it happened to fire.
export function onSessionInvalidated(listener: () => void) {
  const onStorage = (event: StorageEvent) => {
    if (event.storageArea !== localStorage || (event.key !== csrfKey && event.key !== pendingRevokeKey && event.key !== null)) return
    if (event.key !== pendingRevokeKey) sessionStorage.removeItem(csrfKey)
    if (!isAuthenticated()) listener()
  }
  window.addEventListener(sessionInvalidatedEvent, listener)
  window.addEventListener('storage', onStorage)
  if (!isAuthenticated()) listener()
  return () => {
    window.removeEventListener(sessionInvalidatedEvent, listener)
    window.removeEventListener('storage', onStorage)
  }
}

export class APIError extends Error {
  // details is the error envelope's own details field, when the server sent one (push_delivery_failed carries the
  // reason there).
  constructor(public status: number, public code: string, message: string, public details?: unknown) { super(message) }
}

// fetchBlob is for an answer that is a file. With a body it asks for one that is made from it.
async function fetchBlob(path: string, body?: unknown) {
  const csrf = csrfToken()
  const response = await fetch(path, body === undefined ? { credentials: 'include' }
    : { method: 'POST', credentials: 'include', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf }, body: JSON.stringify(body) })
  if (response.status === 401 && csrf === csrfToken()) clearSession()
  if (!response.ok) {
    const payload = (response.headers.get('content-type') ?? '').includes('json') ? await response.json() : null
    throw new APIError(response.status, payload?.error?.code ?? 'request_failed', payload?.error?.message ?? `HTTP ${response.status}`)
  }
  return response.blob()
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  if (init.body && !(init.body instanceof FormData)) headers.set('Content-Type', 'application/json')
  const method = (init.method ?? 'GET').toUpperCase()
  const isLogin = path === sessionPath && method === 'POST'
  const csrf = csrfToken()
  if (!isLogin && !['GET', 'HEAD', 'OPTIONS'].includes(method)) {
    if (csrf) headers.set('X-CSRF-Token', csrf)
  }
  const response = await fetch(path, { ...init, headers, credentials: 'include' })
  const contentType = response.headers.get('content-type') ?? ''
  const payload = contentType.includes('json') ? await response.json() : null
  // A response from before a new login must not invalidate the new session. A CSRF token the server no longer pairs
  // with this cookie cannot be repaired here either, so it also means signing in again; the server answers it 403
  // csrf_mismatch rather than 401, because the session itself is still valid there.
  const signedOut = response.status === 401 || (response.status === 403 && payload?.error?.code === 'csrf_mismatch')
  if (signedOut && !isLogin && csrf === csrfToken()) clearSession()
  if (!response.ok && response.status !== 202) {
    const error = payload?.error
    throw new APIError(response.status, error?.code ?? 'request_failed', error?.message ?? `HTTP ${response.status}`, error?.details)
  }
  return payload as T
}

// The public share page has no session: its requests read no stored token, send no
// cookie, and a refusal never signs the owner out (2026-12-01 R87). A browser that
// blocks Web Storage could not open a share at all while they shared request().
async function publicRequest<T>(path: string): Promise<T> {
  const response = await fetch(path, { credentials: 'omit' })
  const payload = (response.headers.get('content-type') ?? '').includes('json') ? await response.json() : null
  if (!response.ok) throw new APIError(response.status, payload?.error?.code ?? 'request_failed', payload?.error?.message ?? `HTTP ${response.status}`)
  return payload as T
}

const signInCodePath = '/api/v1/auth/sign-in-code'

function backupForm(file: File, passphrase: string) {
  const form = new FormData()
  form.set('file', file)
  form.set('passphrase', passphrase)
  return form
}

export const api = {
  // code is the second step, when the server answered sign_in_code_required to the key alone.
  async login(apiKey: string, code?: string) {
    const result = await request<{ csrf_token: string; expires_at: number }>(sessionPath, { method: 'POST', body: JSON.stringify(code ? { api_key: apiKey, code } : { api_key: apiKey }) })
    localStorage.setItem(csrfKey, result.csrf_token)
    localStorage.removeItem(pendingRevokeKey)
    // The server already reports when the cookie it just set stops being sent.
    // Keeping it is what lets a returning tab tell a live session from a lapsed one
    // before it makes a request that cannot succeed.
    if (result.expires_at) localStorage.setItem(expiryKey, String(result.expires_at))
    else localStorage.removeItem(expiryKey)
    sessionStorage.removeItem(csrfKey)
    sessionStorage.removeItem(expiryKey)
  },
  // logout ends the session on the server and reports which of two things is
  // now true: 'revoked' (the server deleted it, or it was already gone) or
  // 'locked' (this browser is signed out, but the server-side session survived
  // because the request failed; finishPendingLogout retries it). Either way the
  // app shows the login screen.
  async logout(): Promise<LogoutOutcome> {
    return revokeSession()
  },
  // finishPendingLogout retries a revocation an earlier logout could not
  // complete. 'none' means nothing was pending.
  async finishPendingLogout(): Promise<LogoutOutcome | 'none'> {
    if (!revokePending()) return 'none'
    return revokeSession()
  },
  logoutPending: () => revokePending(),
  accounts: () => request<{ items: Account[] }>('/api/v1/accounts'),
  addAccount: (input: unknown) => request<Account | { authorization_url: string }>('/api/v1/accounts', { method: 'POST', body: JSON.stringify(input) }),
  // A connected account's new credential, or the consent page to open when it signs in with the provider: the
  // password is left out for those. The account keeps its mail and drafts.
  renewAccount: (id: number, password?: string) => request<Account | { authorization_url: string }>(`/api/v1/accounts/${id}/credential`, { method: 'POST', body: password === undefined ? undefined : JSON.stringify({ password }) }),
  deleteAccount: (id: number) => request(`/api/v1/accounts/${id}`, { method: 'DELETE' }),
  mailboxes: (accountID: number) => request<{ items: Mailbox[] }>(`/api/v1/accounts/${accountID}/mailboxes`),
  messages: (params: URLSearchParams) => request<MessagePage>(`/api/v1/messages?${params}`),
  markAllRead: (params: URLSearchParams) => request<MarkReadResult>(`/api/v1/messages/mark-read?${params}`, { method: 'POST' }),
  // The history a reply quotes comes folded; see FoldEarlier on the server.
  message: (id: number) => request<MessageDetails>(`/api/v1/messages/${id}?earlier=fold`),
  // The provider takes the messages one by one, so many are asked for in parts: a proxy gives up on an answer after a
  // minute. leaving: the page is going away, and the browser finishes the one request there is time for without it.
  async patchMessages(ids: number[], patch: MessagePatch, leaving = false): Promise<BatchResult> {
    const most = leaving ? 500 : 50
    const result: BatchResult = { done: [], failed: [] }
    for (let at = 0; at < ids.length; at += most) {
      const part = ids.slice(at, at + most)
      try {
        const answer = await request<BatchResult>('/api/v1/messages/batch', { method: 'POST', body: JSON.stringify({ ids: part, ...patch }), ...(leaving && { keepalive: true }) })
        result.done.push(...answer.done)
        result.failed.push(...answer.failed)
      } catch (err) {
        // What is done is done, whatever became of the rest.
        if (at === 0) throw err
        const code = err instanceof APIError ? err.code : 'unreachable'
        return { done: result.done, failed: [...result.failed, ...ids.slice(at).map(id => ({ id, code }))] }
      }
    }
    return result
  },
  messageSource: (id: number) => fetchBlob(`/api/v1/messages/${id}/raw`),
  diagnosticsReport: () => fetchBlob('/api/v1/diagnostics'),
  signInCode: () => request<SignInCodeStatus>(signInCodePath),
  beginSignInCode: () => request<SignInCodeSetup>(`${signInCodePath}/setup`, { method: 'POST' }),
  // The answer is the only place the recovery codes ever appear.
  enableSignInCode: (code: string) => request<{ recovery_codes: string[] }>(signInCodePath, { method: 'POST', body: JSON.stringify({ code }) }),
  disableSignInCode: (code: string) => request<void>(signInCodePath, { method: 'DELETE', body: JSON.stringify({ code }) }),
  backupSummary: () => request<BackupSummary>('/api/v1/backup'),
  createBackup: (input: { api_key: string; passphrase: string; preferences: unknown }) => fetchBlob('/api/v1/backup', input),
  previewBackup: (file: File, passphrase: string) => request<BackupPlan>('/api/v1/backup/preview', { method: 'POST', body: backupForm(file, passphrase) }),
  restoreBackup: (file: File, passphrase: string) => request<BackupPlan>('/api/v1/backup/restore', { method: 'POST', body: backupForm(file, passphrase) }),
  patchMessage: (id: number, patch: MessagePatch) => request<Message>(`/api/v1/messages/${id}`, { method: 'PATCH', body: JSON.stringify(patch) }),
  // An attachment's bytes, for saving it or re-attaching it to a forward. Kept here so the
  // credentials and the 401 handling stay the one transport's business.
  async attachmentFile(messageID: number, attachment: { id: number; filename: string; content_type: string }) {
    const csrf = csrfToken()
    const response = await fetch(`/api/v1/messages/${messageID}/attachments/${attachment.id}`, { credentials: 'include' })
    if (response.status === 401 && csrf === csrfToken()) clearSession()
    if (!response.ok) throw new APIError(response.status, 'attachment_unavailable', `附件 ${attachment.filename} 读取失败（HTTP ${response.status}）`)
    const blob = await response.blob()
    // A transfer cut short behind a proxy can still end without an error. The header counts what was sent, so it only
    // compares when that was not compressed on the way.
    const size = response.headers.get('content-length')
    if (size !== null && !response.headers.get('content-encoding') && Number(size) !== blob.size) {
      throw new APIError(502, 'attachment_incomplete', `附件 ${attachment.filename} 没有下载完整`)
    }
    return new File([blob], attachment.filename || 'attachment', { type: attachment.content_type || blob.type })
  },
  translateDisclosure: () => request<TranslateDisclosure>('/api/v1/translate/disclosure'),
  // endpointID is the disclosure the user agreed to; the server refuses with
  // 409 translate_consent_required, sending nothing, when it is not the current
  // endpoint's. signal lets the reader cancel when the user leaves the message.
  translateMessage: (id: number, targetLang: string, endpointID: string, signal?: AbortSignal) =>
    request<{ text: string; detected_source_lang?: string }>(`/api/v1/messages/${id}/translate`, { method: 'POST', body: JSON.stringify({ target_lang: targetLang, endpoint_id: endpointID }), signal }),
  drafts: (status = '') => request<{ items: Draft[] }>(`/api/v1/drafts${status ? `?status=${status}` : ''}`),
  draft: (id: number) => request<{ draft: Draft; attachments: DraftAttachment[] }>(`/api/v1/drafts/${id}`),
  createDraft: (input: DraftInput) => request<Draft>('/api/v1/drafts', { method: 'POST', body: JSON.stringify(input) }),
  updateDraft: (id: number, revision: number, input: DraftInput) => request<Draft>(`/api/v1/drafts/${id}`, { method: 'PATCH', headers: { 'If-Match': String(revision) }, body: JSON.stringify(input) }),
  deleteDraft: (id: number) => request(`/api/v1/drafts/${id}`, { method: 'DELETE' }),
  uploadAttachment: (id: number, file: File) => { const body = new FormData(); body.set('file', file); return request<DraftAttachment>(`/api/v1/drafts/${id}/attachments`, { method: 'POST', body }) },
  deleteAttachment: (id: number, attachmentID: number) => request(`/api/v1/drafts/${id}/attachments/${attachmentID}`, { method: 'DELETE' }),
  // revision is the draft as it was looked at: one that has changed since is not sent (409 conflict).
  sendDraft: (id: number, revision: number) => request(`/api/v1/drafts/${id}/send`, { method: 'POST', headers: { 'If-Match': String(revision) } }),
  retryDraft: (id: number) => request(`/api/v1/drafts/${id}/retry`, { method: 'POST' }),
  oauthClients: () => request<{ items: OAuthClientStatus[] }>('/api/v1/oauth/clients'),
  saveOAuthClient: (provider: string, clientID: string, clientSecret: string) =>
    request<OAuthClientStatus>(`/api/v1/oauth/clients/${provider}`, { method: 'PUT', body: JSON.stringify({ client_id: clientID, client_secret: clientSecret }) }),
  clearOAuthClient: (provider: string) => request(`/api/v1/oauth/clients/${provider}`, { method: 'DELETE' }),
  pushTargets: () => request<PushTargetList>('/api/v1/push-targets'),
  createPushTarget: (input: PushTargetInput) => request<PushTarget>('/api/v1/push-targets', { method: 'POST', body: JSON.stringify(input) }),
  updatePushTarget: (id: string, input: PushTargetInput) => request<PushTarget>(`/api/v1/push-targets/${id}`, { method: 'PATCH', body: JSON.stringify(input) }),
  deletePushTarget: (id: string) => request(`/api/v1/push-targets/${id}`, { method: 'DELETE' }),
  testPushTarget: (id: string) => request<{ delivered: boolean }>(`/api/v1/push-targets/${id}/test`, { method: 'POST' }),
  apiTokens: () => request<APITokenList>('/api/v1/api-tokens'),
  // The answer is the only place the token ever appears.
  createAPIToken: (input: NewAPIToken) =>
    request<{ token: string; item: APIToken }>('/api/v1/api-tokens', { method: 'POST', body: JSON.stringify(input) }),
  deleteAPIToken: (id: string) => request(`/api/v1/api-tokens/${id}`, { method: 'DELETE' }),
  // The manual channel: `startOAuth` hands back the same consent URL the popup flow
  // navigates to, plus the state the server will only accept once, and `completeOAuth`
  // trades a pasted code for the account. Both exist because a deployment behind a
  // redirect the browser cannot reach still has to be able to connect a mailbox.
  // accountID names a connected account to sign in to again.
  startOAuth: (provider: string, displayName: string, accountID?: number) =>
    request<{ authorization_url: string; state: string; redirect_uri: string }>(`/api/v1/oauth/${provider}/authorize`, { method: 'POST', body: JSON.stringify({ display_name: displayName, account_id: accountID }) }),
  completeOAuth: (provider: string, state: string, code: string) =>
    request<Account>(`/api/v1/oauth/${provider}/code`, { method: 'POST', body: JSON.stringify({ state, code }) }),
  gatewayConfig: () => request<GatewayConfig>('/api/v1/gateway/config'),
  gatewayMailboxes: () => request<TempMailboxesResponse>('/api/v1/gateway/mailboxes'),
  createGatewayMailbox: (input: { domain_id?: number; local_part?: string; mode?: 'single' | 'wildcard'; subdomain?: string; ttl_minutes?: number; pinned?: boolean; label?: string }) =>
    request<TempMailbox>('/api/v1/gateway/mailboxes', { method: 'POST', body: JSON.stringify(input) }),
  getGatewayMailbox: (id: number) => request<TempMailbox>(`/api/v1/gateway/mailboxes/${id}`),
  patchGatewayMailbox: (id: number, patch: { label?: string; pinned?: boolean; remaining_seconds?: number }) =>
    request<TempMailbox>(`/api/v1/gateway/mailboxes/${id}`, { method: 'PATCH', body: JSON.stringify(patch) }),
  deleteGatewayMailbox: (id: number) => request(`/api/v1/gateway/mailboxes/${id}`, { method: 'DELETE' }),
  extendGatewayMailbox: (id: number, minutes?: number) =>
    request<TempMailbox>(`/api/v1/gateway/mailboxes/${id}/extend`, { method: 'POST', body: JSON.stringify({ minutes }) }),
  gatewayMessages: (params: URLSearchParams) => request<TempMessagePage>(`/api/v1/gateway/messages?${params}`),
  gatewayMessage: (id: number) => request<TempMessage>(`/api/v1/gateway/messages/${id}`),
  patchGatewayMessage: (id: number, isRead: boolean) =>
    request<TempMessage>(`/api/v1/gateway/messages/${id}`, { method: 'PATCH', body: JSON.stringify({ is_read: isRead }) }),
  deleteGatewayMessage: (id: number) => request(`/api/v1/gateway/messages/${id}`, { method: 'DELETE' }),
  gatewayDomains: () => request<TempDomain[]>('/api/v1/gateway/domains'),
  createGatewayDomain: (input: { domain: string; ingress?: string; catch_all?: boolean }) =>
    request<TempDomain>('/api/v1/gateway/domains', { method: 'POST', body: JSON.stringify(input) }),
  patchGatewayDomain: (id: number, patch: { status?: string; catch_all?: boolean }) =>
    request<TempDomain>(`/api/v1/gateway/domains/${id}`, { method: 'PATCH', body: JSON.stringify(patch) }),
  deleteGatewayDomain: (id: number) => request(`/api/v1/gateway/domains/${id}`, { method: 'DELETE' }),
  checkGatewayDomain: (id: number) => request(`/api/v1/gateway/domains/${id}/check`, { method: 'POST' }),
  gatewayDomainDNS: (id: number) => request<DomainDNSInfo>(`/api/v1/gateway/domains/${id}/dns`),
  gatewayPolicies: () => request<MailPolicy[]>('/api/v1/gateway/policies'),
  createGatewayPolicy: (policy: unknown) => request<MailPolicy>('/api/v1/gateway/policies', { method: 'POST', body: JSON.stringify(policy) }),
  patchGatewayPolicy: (id: number, revision: number, policy: unknown) =>
    request<MailPolicy>(`/api/v1/gateway/policies/${id}`, { method: 'PATCH', headers: { 'If-Match': String(revision) }, body: JSON.stringify(policy) }),
  deleteGatewayPolicy: (id: number) => request(`/api/v1/gateway/policies/${id}`, { method: 'DELETE' }),
  reorderGatewayPolicies: (ids: number[]) => request('/api/v1/gateway/policies/reorder', { method: 'POST', body: JSON.stringify({ ids }) }),
  testGatewayPolicy: (id: number, messageID: number) =>
    request<{ matched: boolean; results: unknown[] }>(`/api/v1/gateway/policies/${id}/test`, { method: 'POST', body: JSON.stringify({ message_id: messageID }) }),
  gatewayShares: () => request<PublicShare[]>('/api/v1/gateway/shares'),
  createGatewayShare: (input: { kind: string; target_id: number; ttl_hours?: number }) =>
    request<{ share: PublicShare; share_url: string }>('/api/v1/gateway/shares', { method: 'POST', body: JSON.stringify(input) }),
  patchGatewayShare: (id: number, ttlHours?: number) =>
    request(`/api/v1/gateway/shares/${id}`, { method: 'PATCH', body: JSON.stringify({ ttl_hours: ttlHours }) }),
  deleteGatewayShare: (id: number) => request(`/api/v1/gateway/shares/${id}`, { method: 'DELETE' }),
  rotateGatewayShare: (id: number) => request<{ share_url: string }>(`/api/v1/gateway/shares/${id}/rotate`, { method: 'POST' }),
  gatewayLogs: (params: URLSearchParams) => request<{ items: GatewayLog[]; next_cursor?: string }>(`/api/v1/gateway/logs?${params}`),
  publicShare: (token: string) => publicRequest<PublicShareView>(`/api/v1/public/shares/${token}`),
  publicShareMessages: (token: string, params?: URLSearchParams) =>
    publicRequest<TempMessagePage>(`/api/v1/public/shares/${token}/messages${params ? `?${params}` : ''}`),
  publicShareMessage: (token: string, id: number) => publicRequest<TempMessage>(`/api/v1/public/shares/${token}/messages/${id}`),
}

export function isAuthenticated() { return Boolean(csrfToken()) && !sessionExpired() && !revokePending() }

// 'unverified': this browser is signed out, but the server could not confirm the sign-out because the session's CSRF
// token no longer matches; retrying cannot fix that, and the server-side session lapses at its idle deadline.
export type LogoutOutcome = 'revoked' | 'locked' | 'unverified'

async function revokeSession(): Promise<LogoutOutcome> {
  const csrf = csrfToken()
  if (!csrf) { clearSession(); return 'revoked' }
  try {
    await request(sessionPath, { method: 'DELETE' })
  } catch (error) {
    // 401: the server has no such session any more, which is what logout wants.
    if (error instanceof APIError && error.status === 401) {
      if (csrf === csrfToken()) clearSession()
      return 'revoked'
    }
    // The session is alive but this browser's CSRF token is not its own: nothing here can revoke it, and a retry
    // would fail the same way (review round 3, S13). The request already signed this browser out.
    if (error instanceof APIError && error.code === 'csrf_mismatch') return 'unverified'
    // Anything else (offline, 503 session_check_failed, session_revoke_failed): locked here, retried later.
    if (csrf === csrfToken()) lockLocally()
    return 'locked'
  }
  if (csrf === csrfToken()) clearSession()
  return 'revoked'
}
