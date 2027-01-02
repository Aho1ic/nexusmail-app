import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { AccountDialog } from './components/AccountDialog'
import { providerLabel, providerOptions } from './components/providers'

// Connecting an account is the one form that carries a mailbox credential, and the
// provider choice decides whether a credential is even collected: the OAuth
// providers must never be handed a password field, and the password providers must
// post the password shape their server preset expects. The account handler routes
// by its preset rather than by the submitted auth.type.
//
// The choice is now its own step, so every case starts by picking a service — there
// is no default provider to inherit. The OAuth providers hand off to a popup, and
// what this pins about that is the part a user notices when it breaks: the window
// is opened during the click (a window opened later is a blocked window), a blocked
// window still completes the handshake through a full-page navigation, and the
// outcome is only accepted from our own origin.

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'content-type': 'application/json' } })
}

type Posted = { url: string; method: string; csrf: string | null; body: Record<string, unknown> }

// The dialog also reads the deployment's OAuth client status on mount, which is not
// what any case here is about: this stub answers it as configured — the state every
// working deployment is in — and keeps it out of `posts`, so the recorded calls stay
// the account posts each case is asserting on. The unconfigured half of that
// behaviour lives in oauthclient.test.tsx. Cases about local readiness pass their own
// `clients` to move that one dial without touching the recorded posts.
const configuredClients = ['gmail', 'outlook'].map(provider => ({
  provider, configured: true, source: 'environment', client_id: `${provider}-client-id`,
  redirect_uri: `http://localhost:13737/api/v1/oauth/${provider}/callback`,
  env_client_id_key: 'NEXUSMAIL_OAUTH_CLIENT_ID', env_client_secret_key: 'NEXUSMAIL_OAUTH_CLIENT_SECRET',
}))

const oauthProviders = [
  { label: 'Gmail', backend: 'gmail' },
  { label: 'Outlook', backend: 'outlook' },
  { label: 'Hotmail', backend: 'outlook' },
]

function stubAddAccount(reply: (posted: Posted) => Response, clients: unknown[] = configuredClients) {
  const posts: Posted[] = []
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input) === '/api/v1/oauth/clients') return json({ items: clients })
    const posted: Posted = {
      url: String(input),
      method: (init?.method ?? 'GET').toUpperCase(),
      csrf: new Headers(init?.headers).get('X-CSRF-Token'),
      body: JSON.parse(String(init?.body ?? '{}')),
    }
    posts.push(posted)
    return reply(posted)
  })
  vi.stubGlobal('fetch', fetchMock)
  return posts
}

type PopupStub = { location: { href: string }; closed: boolean; close: () => void }

// A stand-in for the consent window. `closed` is writable so a case can act out the
// user dismissing it, which is the only way that end of the flow reports anything —
// there is no event for a closed popup.
function stubPopup(handle: PopupStub = { location: { href: '' }, closed: false, close: vi.fn() }) {
  const open = vi.fn(() => handle)
  vi.stubGlobal('open', open)
  return { handle, open }
}

// What a popup blocker leaves behind: window.open returns null.
function stubBlockedPopup() {
  const open = vi.fn(() => null)
  vi.stubGlobal('open', open)
  return open
}

function stubLocationHref() {
  const assigned: string[] = []
  vi.stubGlobal('location', {
    get href() { return 'http://localhost/' },
    set href(value: string) { assigned.push(value) },
    origin: 'http://localhost:3000',
    search: '',
  })
  return assigned
}

// The picker card carries the brand label and its hint, so it is matched on the
// label prefix rather than an exact name.
function pick(label: string) {
  fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${label}\\b`) }))
}

// On step two the chip row and the picker never coexist, so an exact-name lookup
// resolves to the chip.
function chip(label: string) {
  return screen.getByRole('button', { name: label })
}

// The credential field is labelled with whatever the chosen service calls its
// secret, so the label is a parameter: 授权码 for the Chinese providers, App 专用密码
// for iCloud.
function fill(fields: { name?: string; email?: string; password?: string }, credential = '授权码') {
  if (fields.name !== undefined) fireEvent.change(screen.getByLabelText('显示名称'), { target: { value: fields.name } })
  if (fields.email !== undefined) fireEvent.change(screen.getByLabelText('邮箱地址'), { target: { value: fields.email } })
  if (fields.password !== undefined) fireEvent.change(screen.getByLabelText(credential), { target: { value: fields.password } })
}

function submit() {
  // The submit button's label depends on the path ('继续' / '使用网页授权'), so the
  // form itself is the stable handle.
  const form = document.querySelector('form')
  if (!form) throw new Error('no form rendered')
  fireEvent.submit(form)
}

// The dialog starts listening for the consent window's message in an effect after it
// shows the waiting state; a message posted before that is lost, as it would be in a
// browser. Wait for the state and flush the effect before posting.
async function awaitConsent() {
  await screen.findByRole('button', { name: '等待授权完成…' })
  await act(async () => {})
}

function expectNoMailboxCredential() {
  expect(screen.queryByLabelText('授权码')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('App 专用密码')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('邮箱地址')).not.toBeInTheDocument()
}

describe('account dialog', () => {
  afterEach(() => {
    cleanup()
    vi.useRealTimers()
  })

  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('collects a credential for the password providers and posts auth.type password', async () => {
    const posts = stubAddAccount(() => json({ id: 1, email: 'me@qq.com', display_name: '工作', provider: 'qq', status: 'connecting' }, 201))
    const onCreated = vi.fn()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick('QQ')
    fill({ name: '工作', email: 'me@qq.com', password: 'app-specific-code' })
    submit()

    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(posts).toHaveLength(1)
    expect(posts[0].url).toBe('/api/v1/accounts')
    expect(posts[0].method).toBe('POST')
    expect(posts[0].csrf).toBe('csrf-value')
    expect(posts[0].body).toEqual({
      provider: 'qq', email: 'me@qq.com', display_name: '工作', username: 'me@qq.com',
      // The username defaults to the address: the presets authenticate with the
      // full address, not a local part.
      auth: { type: 'password', password: 'app-specific-code' },
    })
  })

  // Each password service posts its own backend value with auth.type password,
  // matching the server preset. The database CHECKs constrain provider and
  // auth_type independently; they do not validate the pairing.
  it.each([
    { label: '163', backend: '163', email: 'me@163.com', credential: '授权码' },
    { label: '126', backend: '126', email: 'me@126.com', credential: '授权码' },
    { label: 'iCloud', backend: 'icloud', email: 'me@icloud.com', credential: 'App 专用密码' },
    { label: 'Yahoo', backend: 'yahoo', email: 'me@yahoo.com', credential: '应用专用密码' },
    { label: 'AOL', backend: 'aol', email: 'me@aol.com', credential: '应用专用密码' },
  ])('keeps $label on the password path', async ({ label, backend, email, credential }) => {
    const posts = stubAddAccount(() => json({ id: 2 }, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)
    fill({ name: '备用', email, password: 'code' }, credential)
    submit()

    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0].body).toMatchObject({ provider: backend, email, auth: { type: 'password', password: 'code' } })
  })

  // Apple issues an "App 专用密码" and calls it nothing else. A field labelled 授权码
  // sends an iCloud user hunting through Apple ID settings for a thing that is not
  // there, so the label follows the service rather than being one fixed string.
  it('labels the credential field the way the chosen service names it', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('iCloud')
    expect(screen.getByLabelText('App 专用密码')).toBeInTheDocument()
    expect(screen.getByText(/请使用邮箱服务商生成的 App 专用密码/)).toBeInTheDocument()

    fireEvent.click(chip('126'))
    expect(screen.getByLabelText('授权码')).toBeInTheDocument()
    expect(screen.queryByLabelText('App 专用密码')).not.toBeInTheDocument()
  })

  it('never shows a credential field for the OAuth providers', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('Gmail')
    for (const label of ['Gmail', 'Outlook', 'Hotmail']) {
      fireEvent.click(chip(label))
      expect(screen.queryByLabelText('授权码')).not.toBeInTheDocument()
      expect(screen.queryByLabelText('邮箱地址')).not.toBeInTheDocument()
      expect(screen.getByText(/授权窗口/)).toBeInTheDocument()
    }

    // Switching to a password provider restores them, so a mis-click is recoverable
    // without leaving the form.
    fireEvent.click(chip('QQ'))
    expect(screen.getByLabelText('授权码')).toBeInTheDocument()
    expect(screen.queryByText(/授权窗口/)).not.toBeInTheDocument()
  })

  it('opens the consent window during the click and navigates it once the URL arrives', async () => {
    const posts = stubAddAccount(() => json({ authorization_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=abc' }, 202))
    const onCreated = vi.fn()
    const assigned = stubLocationHref()
    const { handle, open } = stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick('Gmail')
    fill({ name: 'Gmail' })
    submit()

    // Opened blank and synchronously: a window opened after the POST resolves is
    // one the browser did not attribute to a gesture, and gets blocked.
    expect(open).toHaveBeenCalledTimes(1)
    expect(open).toHaveBeenCalledWith('', 'nexusmail-oauth', expect.stringContaining('width=520'))
    await waitFor(() => expect(handle.location.href).toBe('https://accounts.google.com/o/oauth2/v2/auth?state=abc'))
    // No credential fields exist on this path, so nothing but the display name is
    // offered to the server.
    expect(posts[0].body).toEqual({ provider: 'gmail', display_name: 'Gmail', auth: { type: 'oauth2' } })
    // The page itself must not move, and the account does not exist yet.
    expect(assigned).toEqual([])
    expect(onCreated).not.toHaveBeenCalled()
    expect(await screen.findByRole('button', { name: '等待授权完成…' })).toBeInTheDocument()
  })

  it('falls back to a full-page navigation when the consent window is blocked', async () => {
    stubAddAccount(() => json({ authorization_url: 'https://login.microsoftonline.com/common/oauth2/v2.0/authorize?state=abc' }, 202))
    const assigned = stubLocationHref()
    stubBlockedPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('Outlook')
    submit()

    // A blocked popup must not strand the user: the handshake still completes, it
    // just costs the open mailbox, which is what this flow used to do every time.
    await waitFor(() => expect(assigned).toEqual(['https://login.microsoftonline.com/common/oauth2/v2.0/authorize?state=abc']))
  })

  it('posts Hotmail as the outlook provider on the OAuth path', async () => {
    const posts = stubAddAccount(() => json({ authorization_url: 'https://login.microsoftonline.com/x' }, 202))
    stubLocationHref()
    stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('Hotmail')
    submit()

    // Hotmail is Outlook: the same Microsoft endpoint and the same preset. It is a
    // separate chip because a user with that address will look for that word, but
    // `outlook` is the only value accounts.provider accepts for it.
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0].body).toMatchObject({ provider: 'outlook', auth: { type: 'oauth2' } })
  })

  it('finishes when the consent window reports success from this origin', async () => {
    stubAddAccount(() => json({ authorization_url: 'https://accounts.google.com/x' }, 202))
    const onCreated = vi.fn()
    const { handle } = stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick('Gmail')
    submit()
    await waitFor(() => expect(handle.location.href).toBe('https://accounts.google.com/x'))
    await awaitConsent()

    // A message from somewhere else must not be able to announce an account that
    // was never created.
    window.dispatchEvent(new MessageEvent('message', { data: { source: 'nexusmail-oauth', status: 'success' }, origin: 'https://evil.example.com' }))
    expect(onCreated).not.toHaveBeenCalled()

    window.dispatchEvent(new MessageEvent('message', { data: { source: 'nexusmail-oauth', status: 'success' }, origin: location.origin }))
    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(handle.close).toHaveBeenCalled()
  })

  it.each(oauthProviders)('keeps $label on OAuth after denied consent and allows a retry', async ({ label, backend }) => {
    const posts = stubAddAccount(() => json({ authorization_url: 'https://consent.example.test/authorize' }, 202))
    const onCreated = vi.fn()
    const { handle } = stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick(label)
    submit()
    await waitFor(() => expect(handle.location.href).toBe('https://consent.example.test/authorize'))
    await awaitConsent()

    window.dispatchEvent(new MessageEvent('message', { data: { source: 'nexusmail-oauth', status: 'error', reason: 'access_denied' }, origin: location.origin }))

    expect(await screen.findByText(/access_denied/)).toBeInTheDocument()
    expect(onCreated).not.toHaveBeenCalled()
    // The wait has to be released, or the dialog is a dead end.
    expect(screen.getByRole('button', { name: '使用网页授权' })).toBeEnabled()
    expectNoMailboxCredential()
    submit()
    await waitFor(() => expect(posts).toHaveLength(2))
    expect(posts.map(post => post.body)).toEqual([
      { provider: backend, display_name: '', auth: { type: 'oauth2' } },
      { provider: backend, display_name: '', auth: { type: 'oauth2' } },
    ])
  })

  // "授权未完成：exchange_failed" left an owner with their own Azure application guessing what it lacked.
  it.each([
    { label: 'Outlook', reason: 'scope_missing', text: 'IMAP.AccessAsUser.All、SMTP.Send、offline_access' },
    { label: 'Hotmail', reason: 'no_refresh_token', text: '加上委托权限 offline_access' },
    { label: 'Gmail', reason: 'scope_missing', text: 'https://mail.google.com/' },
    { label: 'Outlook', reason: 'client_rejected', text: 'Microsoft 不接受这个 OAuth Client' },
    { label: 'Gmail', reason: 'exchange_failed', text: '授权链接只能用一次' },
  ])('says what to check when $label answers $reason', async ({ label, reason, text }) => {
    stubAddAccount(() => json({ authorization_url: 'https://consent.example.test/authorize' }, 202))
    stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)
    submit()
    await awaitConsent()
    window.dispatchEvent(new MessageEvent('message', { data: { source: 'nexusmail-oauth', status: 'error', reason }, origin: location.origin }))
    expect(await screen.findByRole('alert')).toHaveTextContent(text)
  })

  it.each(oauthProviders)('keeps $label on OAuth when the consent window is closed', async ({ label }) => {
    stubAddAccount(() => json({ authorization_url: 'https://consent.example.test/authorize' }, 202))
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const popup = { location: { href: '' }, closed: false, close: vi.fn() }
    stubPopup(popup)
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)
    submit()
    await waitFor(() => expect(popup.location.href).toBe('https://consent.example.test/authorize'))

    // Dismissing the consent window fires nothing, so the dialog has to notice.
    popup.closed = true
    await vi.advanceTimersByTimeAsync(600)
    expect(await screen.findByText('授权窗口已关闭，请重试。')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '使用网页授权' })).toBeEnabled()
    expectNoMailboxCredential()
  })

  it('finishes locally when a password provider returns an account rather than a redirect', async () => {
    stubAddAccount(() => json({ id: 3, provider: 'qq' }, 201))
    const assigned = stubLocationHref()
    const { open } = stubPopup()
    const onCreated = vi.fn()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick('QQ')
    fill({ name: '工作', email: 'me@qq.com', password: 'code' })
    submit()

    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(assigned).toEqual([])
    // The password path never opens a window; one would be a popup the user did
    // not ask for.
    expect(open).not.toHaveBeenCalled()
  })

  it('surfaces the server reason and lets the form be resubmitted', async () => {
    let attempt = 0
    const posts = stubAddAccount(() => {
      attempt += 1
      return attempt === 1
        ? json({ error: { code: 'unauthorized', message: '授权码校验失败' } }, 401)
        : json({ id: 4 }, 201)
    })
    const onCreated = vi.fn()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick('QQ')
    fill({ name: '工作', email: 'me@qq.com', password: 'wrong' })
    submit()

    expect(await screen.findByText('授权码校验失败')).toBeInTheDocument()
    expect(onCreated).not.toHaveBeenCalled()
    // busy has to be released on failure, or the dialog is a dead end.
    expect(screen.getByRole('button', { name: '继续' })).toBeEnabled()

    fill({ password: 'right' })
    submit()
    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(posts).toHaveLength(2)
    expect(posts[1].body).toMatchObject({ auth: { password: 'right' } })
  })

  it('reports a transport failure instead of leaving the dialog silent', async () => {
    stubAddAccount(() => { throw new TypeError('Failed to fetch') })
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('QQ')
    fill({ name: '工作', email: 'me@qq.com', password: 'code' })
    submit()

    expect(await screen.findByText(/Failed to fetch/)).toBeInTheDocument()
  })

  it('requires an address and a credential on the password path', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('QQ')
    // The browser blocks the submit; the fields carry the constraint that says so.
    expect(screen.getByLabelText('邮箱地址')).toBeRequired()
    expect(screen.getByLabelText('授权码')).toBeRequired()
    expect(screen.getByLabelText('授权码')).toHaveAttribute('type', 'password')
    expect(screen.getByLabelText('邮箱地址')).toHaveAttribute('type', 'email')
    // The display name is cosmetic and must not block the connection.
    expect(screen.getByLabelText('显示名称')).not.toBeRequired()
  })

  it('offers every provider on the picker before anything is chosen', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    // The brands are written the way the brands write themselves — the row used to
    // be CSS-uppercased into GMAIL and OUTLOOK.
    for (const label of ['QQ', '163', '126', 'Gmail', 'Outlook', 'Hotmail', 'iCloud', 'Yahoo', 'AOL']) {
      expect(screen.getByRole('button', { name: new RegExp(`^${label}\\b`) })).toBeInTheDocument()
    }
    // No form until a service is chosen: the fields depend on which one it is.
    expect(screen.queryByLabelText('显示名称')).not.toBeInTheDocument()
  })

  it('closes without posting anything', () => {
    const posts = stubAddAccount(() => json({}, 201))
    const onClose = vi.fn()
    render(<AccountDialog onClose={onClose} onCreated={() => undefined} />)

    fireEvent.click(screen.getByRole('button', { name: '关闭' }))
    expect(onClose).toHaveBeenCalledTimes(1)
    expect(posts).toHaveLength(0)
  })

  it('marks the selected provider and leaves only one selected', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('QQ')
    const labels = ['QQ', '163', '126', 'Gmail', 'Outlook', 'Hotmail', 'iCloud', 'Yahoo', 'AOL']
    const selected = () => labels.filter(label => chip(label).getAttribute('aria-pressed') === 'true')

    expect(selected()).toEqual(['QQ'])
    fireEvent.click(chip('Outlook'))
    expect(selected()).toEqual(['Outlook'])
    // Outlook and Hotmail post the same provider but are distinct choices, so
    // selecting one must not light up the other.
    fireEvent.click(chip('Hotmail'))
    expect(selected()).toEqual(['Hotmail'])
  })

  it('returns to the picker and drops the chosen service', () => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('QQ')
    expect(screen.getByLabelText('授权码')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '返回' }))
    expect(screen.queryByLabelText('授权码')).not.toBeInTheDocument()
    expect(screen.getByText('选择邮箱服务商')).toBeInTheDocument()
  })

})

// Signing in again to an account that is already connected. The point is what does not happen: no second account, and
// no deleting the first, which would take its drafts with it.
describe('signing in to an account again', () => {
  afterEach(cleanup)

  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  const qq = { id: 7, email: 'me@qq.com', display_name: '工作', provider: 'qq', status: 'auth_error' }
  const gmail = { id: 8, email: 'me@gmail.com', display_name: '', provider: 'gmail', status: 'auth_error' }

  it('asks only for the new authorization code and sends it to the account', async () => {
    const posts = stubAddAccount(() => json({ ...qq, status: 'connecting' }))
    const onCreated = vi.fn()
    render(<AccountDialog account={qq} onClose={() => undefined} onCreated={onCreated} />)

    // The address and the provider are settled, so there is nothing to pick and nothing to retype.
    expect(screen.getByText('me@qq.com')).toBeInTheDocument()
    expect(screen.queryByLabelText('邮箱地址')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('显示名称')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '163' })).not.toBeInTheDocument()

    fill({ password: 'new-code' })
    submit()
    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({ url: '/api/v1/accounts/7/credential', method: 'POST', body: { password: 'new-code' } })
  })

  it('says a refused code changed nothing and lets another be tried', async () => {
    stubAddAccount(() => json({ error: { code: 'credential_rejected', message: 'the mail provider refused this credential' } }, 400))
    const onCreated = vi.fn()
    render(<AccountDialog account={qq} onClose={() => undefined} onCreated={onCreated} />)

    fill({ password: 'mistyped' })
    submit()
    expect(await screen.findByRole('alert')).toHaveTextContent('邮箱服务商拒绝了这次登录，原来的设置没有改动。请确认填的是新生成的 授权码')
    expect(onCreated).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: '重新登录' })).toBeEnabled()
  })

  it('names the address that signed in when it was the wrong one', async () => {
    const posts = stubAddAccount(() => json({ authorization_url: 'https://accounts.google.com/x' }, 202))
    const onCreated = vi.fn()
    const { handle } = stubPopup()
    render(<AccountDialog account={gmail} onClose={() => undefined} onCreated={onCreated} />)

    submit()
    await waitFor(() => expect(handle.location.href).toBe('https://accounts.google.com/x'))
    expect(posts.map(post => post.url)).toEqual(['/api/v1/accounts/8/credential'])
    await awaitConsent()
    window.dispatchEvent(new MessageEvent('message', { data: { source: 'nexusmail-oauth', status: 'error', reason: 'wrong_account', signedInAs: 'other@example.com' }, origin: location.origin }))

    expect(await screen.findByRole('alert')).toHaveTextContent('刚才登录的是 other@example.com，不是 me@gmail.com。原来的账户没有改动')
    expect(onCreated).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: '使用网页授权' })).toBeEnabled()
  })

  it('finishes from a pasted code for the same account', async () => {
    const posts = stubAddAccount(posted => posted.url.endsWith('/authorize')
      ? json({ authorization_url: 'https://accounts.google.com/x', state: 'state-1', redirect_uri: 'http://localhost/cb' })
      : json({ error: { code: 'wrong_account', message: 'signed in to another address', details: { signed_in_as: 'other@example.com' } } }, 409))
    render(<AccountDialog account={gmail} onClose={() => undefined} onCreated={() => undefined} />)

    fireEvent.click(screen.getByRole('button', { name: '手动输入 OAuth 授权码' }))
    fireEvent.click(screen.getByRole('button', { name: '获取授权链接' }))
    fireEvent.change(await screen.findByLabelText('OAuth 授权码或回跳地址'), { target: { value: 'the-code' } })
    fireEvent.click(screen.getByRole('button', { name: '完成连接' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('刚才登录的是 other@example.com，不是 me@gmail.com。')
    expect(posts[0].body).toEqual({ display_name: '', account_id: 8 })
  })

  it('points a connected address at its own sign-in instead of an internal error', async () => {
    stubAddAccount(() => json({ error: { code: 'account_exists', message: 'this mailbox is already connected' } }, 409))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick('QQ')
    fill({ email: 'me@qq.com', password: 'new-code' })
    submit()
    expect(await screen.findByRole('alert')).toHaveTextContent('这个邮箱已经连接过了。换了授权码或密码的话，请到「设置 → 账户」里点它的「重新登录」。')
  })
})

// Provider capability and this deployment's readiness are independent.
// Official sources/check date: docs/provider-authorization.md.
describe('official-first provider policy', () => {
  afterEach(cleanup)

  beforeEach(() => {
    sessionStorage.clear()
    sessionStorage.setItem('nexusmail.csrf', 'csrf-value')
    vi.unstubAllGlobals()
  })

  it('records official authorization capability for every provider with Hotmail at Outlook parity', () => {
    const byId = Object.fromEntries(providerOptions.map(option => [option.id, option]))

    for (const id of ['gmail', 'outlook', 'hotmail']) {
      expect(byId[id].officialMailAuthorization).toBe('documented_public')
      expect(byId[id].auth).toBe('oauth2')
      expect(byId[id]).not.toHaveProperty('credential')
      expect(byId[id]).not.toHaveProperty('fallback')
    }
    for (const id of ['qq', '163', '126', 'icloud', 'yahoo', 'aol']) {
      expect(byId[id].officialMailAuthorization).toBe('exists_eligibility_unverified')
      expect(byId[id].auth).toBe('password')
    }

    expect(byId.hotmail.backend).toBe(byId.outlook.backend)
    expect(byId.hotmail.officialMailAuthorization).toBe(byId.outlook.officialMailAuthorization)
    expect(byId.outlook.backend).toBe('outlook')
    expect(byId.hotmail.backend).toBe('outlook')
    expect(providerLabel('outlook')).toBe('Outlook')
  })

  it.each([
    { label: 'QQ', backend: 'qq', credential: '授权码', helpUrl: 'https://help.mail.qq.com/detail/0/1087' },
    { label: '163', backend: '163', credential: '授权码', helpUrl: 'https://help.mail.163.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089' },
    { label: '126', backend: '126', credential: '授权码', helpUrl: 'https://help.mail.126.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089' },
    { label: 'iCloud', backend: 'icloud', credential: 'App 专用密码', helpUrl: 'https://support.apple.com/en-us/102654' },
  ])('explains the qualified $label fallback with a dated reason and official help link', ({ label, backend, credential, helpUrl }) => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)

    expect(screen.getByText(/2026-10-15.*NexusMail.*尚未验证/)).toBeInTheDocument()
    const help = screen.getByRole('link', { name: /查看服务商官方帮助/ })
    expect(help).toHaveAttribute('href', helpUrl)
    expect(help).toHaveAttribute('rel', 'noreferrer')
    expect(screen.getByLabelText(credential)).toBeInTheDocument()
    expect(screen.getByText(`请使用邮箱服务商生成的 ${credential}，而非网页登录密码。`)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '使用网页授权' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '继续' })).toBeInTheDocument()
    expect(providerOptions.find(option => option.label === label)?.backend).toBe(backend)
  })

  it.each([
    { label: 'Yahoo', backend: 'yahoo', helpUrl: 'https://help.yahoo.com/kb/SLN15241.html' },
    { label: 'AOL', backend: 'aol', helpUrl: 'https://help.aol.com/articles/Create-and-manage-app-password' },
  ])('explains the $label app password with a dated reason and official help link', ({ label, backend, helpUrl }) => {
    stubAddAccount(() => json({}, 201))
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)

    expect(screen.getByText(/2026-11-18.*NexusMail.*尚未申请/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /查看服务商官方帮助/ })).toHaveAttribute('href', helpUrl)
    expect(screen.getByLabelText('应用专用密码')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '使用网页授权' })).not.toBeInTheDocument()
    expect(providerOptions.find(option => option.label === label)?.backend).toBe(backend)
  })

  it.each([
    { label: 'QQ', backend: 'qq', email: 'me@qq.com', credential: '授权码', password: '1234' },
    { label: '163', backend: '163', email: 'me@163.com', credential: '授权码', password: 'a-much-longer-client-code-1234567890' },
    { label: '126', backend: '126', email: 'me@126.com', credential: '授权码', password: 'code' },
    { label: 'iCloud', backend: 'icloud', email: 'me@icloud.com', credential: 'App 专用密码', password: 'abcd-efgh-ijkl-mnop' },
  ])('posts the $label credential without assuming a shared password length', async ({ label, backend, email, credential, password }) => {
    const posts = stubAddAccount(() => json({ id: 9 }, 201))
    const onCreated = vi.fn()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick(label)
    const field = screen.getByLabelText(credential)
    expect(field).not.toHaveAttribute('minlength')
    expect(field).not.toHaveAttribute('maxlength')
    expect(field).not.toHaveAttribute('pattern')
    fill({ name: '工作', email, password }, credential)
    submit()
    await waitFor(() => expect(onCreated).toHaveBeenCalledTimes(1))
    expect(posts).toHaveLength(1)
    expect(posts[0].body).toEqual({
      provider: backend, display_name: '工作', email, username: email,
      auth: { type: 'password', password },
    })
  })

  it.each(oauthProviders)('offers setup repair but no password downgrade when $label has no client', async ({ label, backend }) => {
    const missing = {
      provider: backend, configured: false, source: 'none' as const, client_id: '',
      redirect_uri: `http://localhost:13737/api/v1/oauth/${backend}/callback`,
      env_client_id_key: 'NEXUSMAIL_GOOGLE_CLIENT_ID', env_client_secret_key: 'NEXUSMAIL_GOOGLE_CLIENT_SECRET',
    }
    const posts = stubAddAccount(() => json({}, 201), [missing])
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    expect(await screen.findByRole('button', { name: new RegExp(`^${label}需先配置 OAuth Client`) })).toBeInTheDocument()
    expect(providerOptions.find(option => option.label === label)?.officialMailAuthorization).toBe('documented_public')

    pick(label)
    expect(screen.getByText(`还不能授权：缺少 ${label} 的 OAuth Client`)).toBeInTheDocument()
    expect(screen.getByLabelText(`${label} Client ID`)).toBeInTheDocument()
    expectNoMailboxCredential()
    expect(screen.queryByRole('button', { name: '使用网页授权' })).not.toBeInTheDocument()
    expect(posts).toHaveLength(0)
  })

  it.each(oauthProviders)('keeps $label OAuth usable when the readiness lookup fails', async ({ label, backend }) => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === '/api/v1/oauth/clients') throw new TypeError('Failed to fetch')
      return json({ authorization_url: 'https://consent.example.test/authorize' }, 202)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { handle } = stubPopup()
    const onCreated = vi.fn()
    render(<AccountDialog onClose={() => undefined} onCreated={onCreated} />)

    pick(label)
    await waitFor(() => expect(screen.getByRole('button', { name: '使用网页授权' })).toBeEnabled())
    expectNoMailboxCredential()
    expect(screen.queryByLabelText(`${label} Client ID`)).not.toBeInTheDocument()
    expect(providerOptions.find(option => option.label === label)?.officialMailAuthorization).toBe('documented_public')

    submit()
    await waitFor(() => expect(handle.location.href).toBe('https://consent.example.test/authorize'))
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/accounts', expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ provider: backend, display_name: '', auth: { type: 'oauth2' } }),
    }))
    expect(screen.getByRole('button', { name: '等待授权完成…' })).toBeInTheDocument()
    expect(onCreated).not.toHaveBeenCalled()
  })

  it.each(oauthProviders)('keeps $label on OAuth after a retryable request failure', async ({ label, backend }) => {
    let attempt = 0
    const posts = stubAddAccount(() => ++attempt === 1
      ? json({ error: { code: 'internal_error', message: '请稍后重试' } }, 503)
      : json({ authorization_url: 'https://consent.example.test/authorize' }, 202))
    const { handle } = stubPopup()
    render(<AccountDialog onClose={() => undefined} onCreated={() => undefined} />)

    pick(label)
    submit()
    expect(await screen.findByRole('alert')).toHaveTextContent('请稍后重试')
    expectNoMailboxCredential()
    expect(screen.getByRole('button', { name: '使用网页授权' })).toBeEnabled()

    submit()
    await waitFor(() => expect(handle.location.href).toBe('https://consent.example.test/authorize'))
    expect(posts).toHaveLength(2)
    expect(posts.map(post => post.body)).toEqual([
      { provider: backend, display_name: '', auth: { type: 'oauth2' } },
      { provider: backend, display_name: '', auth: { type: 'oauth2' } },
    ])
  })
})
