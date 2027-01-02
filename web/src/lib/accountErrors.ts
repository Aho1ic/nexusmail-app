import { APIError } from './api'
import { messageOf } from './format'

// What went wrong while a mailbox was being connected or signed in to again, for the person at the form. The server
// answers with stable codes and English text; the codes a person can act on are written out here, and everything else
// keeps the server's own words.
export type ConnectContext = {
  // What the provider calls the secret it issues (授权码, App 专用密码).
  credential?: string
  // The address being signed in to again.
  email?: string
  // Backend value of the OAuth provider, for the settings its console calls by name.
  provider?: string
}

export function connectErrorText(error: unknown, context: ConnectContext = {}): string {
  if (!(error instanceof APIError)) return messageOf(error)
  switch (error.code) {
    case 'credential_rejected':
      return `邮箱服务商拒绝了这次登录，原来的设置没有改动。请确认填的是新生成的 ${context.credential ?? '授权码'}，并且 IMAP 服务已开启。刚试过几次的话，过一刻钟再试。`
    case 'provider_unavailable':
      return '连不上邮箱服务器，原来的设置没有改动，请稍后再试。'
    case 'account_exists':
      return '这个邮箱已经连接过了。换了授权码或密码的话，请到「设置 → 账户」里点它的「重新登录」。'
    case 'wrong_account': {
      const address = (error.details as { signed_in_as?: unknown } | null | undefined)?.signed_in_as
      return wrongAccountText(typeof address === 'string' ? address : '', context.email)
    }
    default:
      return oauthFailureText(error.code, context.provider) ?? messageOf(error)
  }
}

// oauthFailureText says what to check for a reason the server gives a failed authorization, undefined for one it
// passes on from the provider. Most of them are settings of the deployment's own OAuth application.
export function oauthFailureText(reason: string, provider = ''): string | undefined {
  const google = provider === 'gmail'
  switch (reason) {
    case 'scope_missing':
      return google
        ? 'Google 没有给出邮件权限。请确认项目里启用了 Gmail API，OAuth 同意屏幕里加了 https://mail.google.com/，授权时也勾选了邮件那一项，然后重新授权。'
        : 'Microsoft 没有给出收信权限。请在 Azure 应用的「API 权限」里确认有这三项委托权限：IMAP.AccessAsUser.All、SMTP.Send、offline_access，然后重新授权。'
    case 'no_refresh_token':
      return google
        ? 'Google 没有给出长期授权。请在 Google 账号的「第三方应用和服务」里移除这个应用，然后重新授权。'
        : 'Microsoft 没有给出长期授权。请在 Azure 应用的「API 权限」里加上委托权限 offline_access，然后重新授权。'
    case 'client_rejected':
      return `${google ? 'Google' : 'Microsoft'} 不接受这个 OAuth Client。请检查 Client ID 和 Client Secret 有没有填错、Secret 有没有过期，再到「设置 → OAuth 客户端」里更新。`
    case 'exchange_failed':
      return '授权没有完成。授权链接只能用一次，十分钟内有效，请重新授权。还是不行时，服务器日志里有具体原因。'
  }
}

export function wrongAccountText(signedInAs: string, email = ''): string {
  return `刚才登录的是 ${signedInAs || '另一个账号'}，不是 ${email}。原来的账户没有改动，请换成 ${email} 再试。`
}
