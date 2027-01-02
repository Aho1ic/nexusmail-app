# 邮箱授权方式与接入前提

官方资料核对日期：**2026-10-15**。本文区分服务商能力、NexusMail
接入资格、本版本实现和部署配置；资料核对不等于应用获批或真实邮箱登录成功。

## 各服务商的结论

| 邮箱 | 已查到的官方邮件授权证据 | 当前 NexusMail Web/Go 网关的处理 |
| --- | --- | --- |
| Gmail | [Google 的 IMAP/SMTP XOAUTH2 协议][google-mail]公开了邮件 OAuth 契约，邮件范围为 `https://mail.google.com/`。 | 使用已有官方 OAuth 流程；部署者登记并配置自己的客户端。缺配置、取消、拒绝授权或临时失败均不改用邮箱密码。 |
| Outlook / Hotmail | [Microsoft 的邮件协议 OAuth 文档][microsoft-mail]适用于 Outlook.com 和 Microsoft 365。Hotmail 与 Outlook 使用同一后端服务商。 | 使用已有官方 OAuth 流程；检查应用账户类型、邮件权限及邮箱协议设置。不以应用密码降级。 |
| QQ | [QQ 邮箱授权访问帮助][qq-auth]说明应用授权与撤销；[腾讯 WorkBuddy 连接器][qq-connector]有读取、发送权限，已核对的读取范围仅覆盖最近一个月的收件箱。 | 尚未验证 NexusMail 独立接入资格及完整邮件授权契约；暂用官方客户端授权码。不能把特定连接器的权限视为完整 IMAP/SMTP 接入许可。 |
| 网易 163 | [163 官方帮助][netease-oauth-163]明确提到 Outlook 等邮件客户端的 OAuth2 登录。 | 尚未验证 NexusMail 的登记、邮件范围、协议令牌及续期契约；暂用官方客户端授权码。 |
| 网易 126 | [126 官方帮助][netease-oauth-126]也提供邮件客户端 OAuth2 说明。 | 与 163 相同的资格和契约待验证状态；保留 126 的官方客户端授权码指引。 |
| iCloud | [Apple 官方帮助][apple-auth]说明受支持的应用可通过 Apple Account 授权访问邮件、日历及联系人，并允许撤销。 | 尚未验证 NexusMail 的接入资格、邮件范围及令牌到协议的契约；暂用 Apple 的 App 专用密码。 |
| Yahoo | IMAP/SMTP 接受 XOAUTH2，[Thunderbird][yahoo-thunderbird]就用它登录；但邮件接口只对经 Yahoo 批准的客户端开放。（2026-11-18 核对） | NexusMail 尚未申请；暂用 Yahoo 的[应用专用密码][yahoo-password]。 |
| AOL | 与 Yahoo 同一平台、同一套审批（见同一篇 [Thunderbird 说明][yahoo-thunderbird]）。（2026-11-18 核对） | 尚未申请；暂用 AOL 的[应用专用密码][aol-password]。 |

**六家都有官方授权的正面证据，不代表已经有六套可供 NexusMail 使用的接入接口。**
QQ、163、126、iCloud 的结论是“本应用接入资格及契约未验证”，不是“没有
OAuth”，也不是已证实“仅向合作伙伴开放”。不能借用 Outlook、Foxmail、
WorkBuddy 的客户端身份或未公开接口。

[QQ 互联][qq-identity]、[网易账号 OAuth][netease-identity]和
[Sign in with Apple][apple-identity]提供的身份登录本身不证明获得了邮件读写权限。
企业邮箱接口也不能直接套用于个人邮箱。

## 页面状态：能力不随配置或失败而改变

- `providers.tsx` 的 `officialMailAuthorization` 记录官方证据；
  `auth` 描述本版本实际接入路径，不是服务商所有能力的清单。
- `/api/v1/oauth/clients` 的 `configured: true` 只说明本部署具有可用于构造
  授权请求的 Client ID/Secret，**不代表**客户端通过审核、回跳地址获接受或
  IMAP/SMTP 实测成功。
- `configured: false` 时 Gmail/Outlook/Hotmail 显示 OAuth Client 配置表单，
  不收集邮箱密码。取消、拒绝和临时失败仍保留 OAuth 路径供重试。
- 查询失败、旧网关没有该接口或返回未知状态时，保留原有 OAuth 入口，由实际
  授权端点报告配置问题；不能据此认定服务商没有官方授权。
- 暂用密码的服务商显示本应用的接入限制和官方帮助，不展示没有实现的
  “官方登录”按钮。以后启用其官方集成前，须先确认下面的准入条件。

## 暂用客户端授权码 / App 专用密码

这些是可重复使用的专用凭据，**不是**一次性 OAuth 授权码，也不是网页登录密码。
仅在服务商自己的设置页生成；不要把普通邮箱账户密码填写到 NexusMail。
不同服务商的生成长度、分隔符和验证要求不同，本应用不假设统一格式。

| 邮箱 | 官方设置指引 |
| --- | --- |
| QQ | 按[开启 POP3/SMTP/IMAP 服务并获取授权码][qq-password]启用所需服务，完成安全校验并生成客户端授权码。 |
| 163 | 在网页版「设置 → POP3/SMTP/IMAP」启用 IMAP/SMTP，再按[新增授权码][netease-password-163]生成。另见[什么是客户端授权码][netease-password-about]。 |
| 126 | 使用 [126 的新增授权码帮助][netease-password-126]；启用 IMAP/SMTP 的位置与 163 相同。 |
| iCloud | 先启用双重认证，在 Apple Account 按[App 专用密码帮助][apple-password]生成；服务器设置见 [iCloud 邮件协议参数][apple-servers]。 |
| Yahoo | 在 Yahoo 账户的“账户安全”里按[应用密码帮助][yahoo-password]生成；服务器设置见 [Yahoo IMAP 参数][yahoo-servers]。 |
| AOL | 在 AOL 账户的“账户安全”里按[应用密码帮助][aol-password]生成；服务器设置见 [AOL 协议参数][aol-servers]。`verizon.net` 邮箱已迁到 AOL，同样适用。 |

## 其他邮箱：地区性服务商

不在预设里的邮箱走“其他邮箱”：服务器在设备上自动识别，表单再按地址（公司域名按找到的收信服务器）显示这家需要先做的事。说明的原文在 `apple/Packages/NexusFeatures/Sources/NexusFeatures/Accounts/RegionalMailboxGuide.swift`。

| 邮箱 | 添加前要做的事 |
| --- | --- |
| GMX、WEB.DE | 网页版设置里允许 POP3/IMAP（默认关）；开了两步验证用应用专用密码。 |
| Orange | 允许其他邮件软件访问；如要求，用应用密码。 |
| Libero | 用登录密码。 |
| Yandex | 设置里打开 IMAP 和应用密码，用 Yandex ID 生成的应用密码。 |
| Mail.ru | 只接受外部应用密码；2026 年起免费账户可能需要订阅。 |
| Yahoo! JAPAN | 允许 IMAP/POP/SMTP 访问；日本以外使用还要放开海外访问。 |
| NAVER、Daum/Kakao | 开启 IMAP，必须两步验证并用应用密码。 |
| Zoho | 开启 IMAP；服务器与数据中心一致（.com/.eu/.in）；新免费账户可能没有 IMAP。 |
| Fastmail | 只接受应用密码；Basic 套餐没有 IMAP。 |
| 新浪、搜狐、139 | 网页版开启 IMAP/SMTP，用开启时生成的授权码。 |
| 腾讯企业邮、网易企业邮 | 开启 IMAP/SMTP；开了安全登录或客户端授权密码时用专用密码；由企业管理员管理。 |
| Proton Mail | 不支持：只能在电脑上经 Proton Mail Bridge 访问。 |

## 自托管网关部署者：Google / Microsoft 登记清单

此清单针对已有 Go/React 网关，不是原生客户端的配置教程。

1. **使用自己的 Web OAuth 客户端。** Google 登记 Web 应用；Microsoft
   在 Entra 登记具有所需个人/组织账户受众的应用，避免误将 Hotmail 限制为
   单一组织租户。参考 [Microsoft 应用登记][microsoft-register]。
2. **准确登记回调。** 网关使用 `NEXUSMAIL_PUBLIC_URL` 加以下路径；
   以设置页面显示的 `redirect_uri` 为准，须与服务商接受的登记值一致：
   - `/api/v1/oauth/gmail/callback`
   - `/api/v1/oauth/outlook/callback`
   默认本地示例为 `http://localhost:13737/api/v1/oauth/gmail/callback`；
   生产使用自己的最终 HTTPS 地址，并检查服务商的客户端类型/重定向规则。
3. **配置本地凭据。** 可写入 `.env.example` 所列的
   `NEXUSMAIL_GOOGLE_CLIENT_ID` / `NEXUSMAIL_GOOGLE_CLIENT_SECRET`、
   `NEXUSMAIL_MICROSOFT_CLIENT_ID` / `NEXUSMAIL_MICROSOFT_CLIENT_SECRET`
   后重启；也可在“设置 → OAuth”或连接页保存。页面保存值通过
   `PUT /api/v1/oauth/clients/{provider}` 加密落库，即时生效且优先于环境变量；
   清除保存值后回到环境配置。接口不会返回 Secret。
4. **Google 邮件权限与发布状态。** 网关请求 `openid`、`email` 和
   `https://mail.google.com/`，仅身份登录或其他 API 权限不足以用于
   IMAP/SMTP。按[受限范围验证要求][google-verification]核对验证、安全评估及
   适用豁免；个人自用与公开发行产品不能混为一谈。
   [外部应用 Testing 状态][google-audience]下涉及邮件范围的授权及刷新令牌
   有七天有效期限制，不能靠改用邮箱密码掩盖登记/发布问题。
5. **Microsoft 邮件范围与协议设置。** 请求 delegated
   `https://outlook.office.com/IMAP.AccessAsUser.All`、
   `https://outlook.office.com/SMTP.Send` 及 `offline_access`；
   当前网关还请求 `openid`、`email`、`profile`。Graph-only token 不能直接
   当作邮件协议 token。按 [Outlook.com 协议设置][microsoft-settings]启用
   IMAP，并核对适用的 SMTP AUTH/组织策略；正确 OAuth 不会自动解除协议禁用。
6. **分别验证授权与邮件访问。** 本地 `configured`、模拟授权成功不能代替
   服务商审核、真实同意授权、刷新/撤销和 IMAP/SMTP 验证。更换客户端前评估
   已有授权影响；授权失效时用「重新登录」恢复（见下文），不要删除账户。

网关保留现有 state/PKCE 流程和浏览器 session/CSRF/Origin 防护。
Refresh Token 使用主密钥加密落库，Access Token 仅在进程内存中缓存。
登记、提交审核、联系服务商以及真实邮箱测试需要另外授权；本次未执行。

### 手动输入的是一次性 OAuth 授权码

“手动输入 OAuth 授权码”保留给弹窗无法返回或在另一浏览器完成同意授权的场景。
用本次生成的链接登录后，复制 `code` 或整条回跳地址回到页面提交。

- 仍使用同一待处理授权的 state 与服务端 PKCE；state 单次使用、十分钟过期，
  网关重启后也不会保留。失败或过期后重新获取链接，不反复提交已消耗的码。
- 回跳地址仍须已登记并获服务商接受。**粘贴不能绕过被服务商拒绝的回调地址**，
  也不能让没有配置的 OAuth Client 工作。
- 已由自动回调完成的授权不能再把同一码当作另一份手动授权提交。
- 授权码、回跳地址查询参数及专用密码均不要放进日志、截图或公开求助内容。

## 原生 iOS/macOS 发布者：后续 N1 的独立清单

本次 W1 只收尾 Web 策略与文档，**不代表原生端已实现完整授权、保存与重连**。
后续原生任务须完成生产入口到邮件引擎的实际接线，并另外验证：

- 为 iOS/macOS 分别登记适用的公共原生客户端、应用标识及官方允许的回调方式；
  参考 [Google 原生 OAuth][google-native]及
  [Microsoft authorization-code + PKCE][microsoft-code]。
- 不把网关的机密 Web Client Secret 打包进原生 App，不把网关配置当作原生
  发布者配置。使用系统授权浏览器、state/PKCE 和严格的回调归属验证。
- 邮件凭据归本地个人邮箱 Profile/账户所有：Refresh Token 存在设备 Keychain，
  Access Token 只驻留内存；不上传官方 B 控制面、Web 网关、分析平台或设备同步。
- 验证实际 IMAP 和仅认证的 SMTP 连接、持久化、重启、刷新轮换、撤销和无损
  重授权。测试替身、未签名模拟器与有签名真机的证据分开记录，不发送测试邮件。

## QQ / 网易 / iCloud 官方接入的准入条件

启用新的官方授权入口前，需要服务商公开文档或正式确认：

1. 独立原生 App 与用户自托管网关各自是否可登记、如何申请及支持的平台。
2. 是否允许所需的文件夹、历史邮件读取和发送，而非仅身份或局部收件箱读取。
3. 客户端类型、回跳、scopes/audience、授权/令牌语义，以及实际
   IMAP/SMTP 认证或替代邮件 API 的公开契约。
4. 续期、撤销、过期、凭据保存、发行审核和使用限制。

未查到这些条件不等于接口绝对不存在；也不能自行推断为合作伙伴专属。
当前没有提交申请、发出支持咨询或借用其他应用凭据。

## 授权失效后重新登录

设置页的账户卡片有「重新登录」。账户、邮件、文件夹和草稿都不动，只换凭据：

- **授权码 / App 专用密码**：填新的，服务端先登录一次收信服务器，成功才保存。服务商拒绝
  （`credential_rejected`）或连不上（`provider_unavailable`）时原来的凭据不变。
- **OAuth**：重新走一遍授权。授权页优先给出这个账户的地址（`login_hint`）；最后登录的是另一个地址时
  不保存，并说明实际登录的是谁。
- 从「连接邮箱」再次授权一个已经连接的 OAuth 地址，等于重新登录。再次添加已连接的授权码邮箱则回
  `account_exists`，不会替换。

授权没有完成时，页面按原因说明该检查什么：`scope_missing`（权限没给全）、`no_refresh_token`（没有长期授权）、
`client_rejected`（Client ID 或 Secret 不对、过期）、`exchange_failed`（其余）。自动回调和手动粘贴用同一套，具体原因在服务器日志里。

## Web 端仍未修复的恢复问题

源码审计记录的以下问题仍待独立实现及回归测试：

- **IMAP 刷新令牌快照。** 运行时可能持有旧账户值，即使轮换令牌已写回，
  后续重连仍可能使用旧快照；本次未修复连续轮换恢复。
- **弹窗/全页/手动流程关联。** relay 未绑定到特定窗口/尝试，全页返回没有
  完整结果消费路径；返回后的迟到响应、自动回调与手动兑换竞争仍有边界问题。
- **手动兑换错误契约。** 输入解析失败尚未消耗 state，
  而授权开始后清除客户端配置可能在返回配置错误前消耗 state；页面的链接
  失效判断与实际消耗时机也尚未对齐。
- **发信恢复分类。** 获取 token 失败的发信路径尚未充分区分可重试错误与永久
  失败；本次不改变 SMTP `unknown` 或自动重试策略。
- **Microsoft scope 检查与客户端替换。** 请求包含 IMAP/SMTP 范围，但已有
  返回范围检查尚未完整覆盖 SMTP；替换客户端未绑定授权尝试/账户凭据代次。
  部分既有错误文本的 provider 信息处理也仍需专门检查。

相关实现位于 `internal/provider/oauth/manager.go`、`internal/provider/imap/`、
`internal/service/account/service.go`、`internal/service/send/worker.go`、
`internal/transport/http/handlers_oauth.go`、`web/src/lib/oauthbridge.ts`。

## 证据与验证边界

以上链接均为服务商官方来源，保留 2026-10-15 的资料核对日期。部分 QQ/网易帮助
页的直接访问仅返回动态页面外壳，研究结合了官方索引摘要；这不是逐页完整抓取或
穷尽所有登记渠道。搜索不到文档不是“不支持”的证明。

Web 的 `account.test.tsx`、`oauthclient.test.tsx` 与 `web/e2e/account.spec.ts`
覆盖策略、配置状态、回调兼容性及紧凑布局；使用本地替身，不证明服务商登记、
邮件权限、真实刷新/撤销、原生设备签名或生产邮件收发已经验证。

[google-mail]: https://developers.google.com/workspace/gmail/imap/xoauth2-protocol
[google-native]: https://developers.google.com/identity/protocols/oauth2/native-app
[google-verification]: https://developers.google.com/identity/protocols/oauth2/production-readiness/restricted-scope-verification
[google-audience]: https://support.google.com/cloud/answer/15549945
[microsoft-mail]: https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth
[microsoft-code]: https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-auth-code-flow
[microsoft-register]: https://learn.microsoft.com/en-us/entra/identity-platform/quickstart-register-app
[microsoft-settings]: https://support.microsoft.com/en-us/outlook/pop-imap-and-smtp-settings-for-outlook-com
[qq-auth]: https://help.mail.qq.com/detail/106/1034/
[qq-connector]: https://cloud.tencent.com/document/product/1831/134525
[qq-password]: https://help.mail.qq.com/detail/0/1087
[qq-identity]: https://wiki.connect.qq.com/api%E5%88%97%E8%A1%A8
[netease-oauth-163]: https://help.mail.163.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac2b0e7da41ebeef5ce
[netease-oauth-126]: https://help.mail.126.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac2b0e7da41ebeef5ce
[netease-password-about]: https://help.mail.163.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac2bb9df24628dd9a8f
[netease-password-163]: https://help.mail.163.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089
[netease-password-126]: https://help.mail.126.com/faqDetail.do?code=d7a5dc8471cd0c0e8b4b8f4f8e49998b374173cfe9171305fa1ce630d7f67ac286624f309a1a7089
[netease-identity]: https://reg.163.com/help/help_oauth2.html
[apple-auth]: https://support.apple.com/en-us/121539
[apple-password]: https://support.apple.com/en-us/102654
[apple-servers]: https://support.apple.com/en-us/102525
[apple-identity]: https://developer.apple.com/documentation/signinwithapplerestapi
[yahoo-thunderbird]: https://support.mozilla.org/kb/thunderbird-and-yahoo
[yahoo-password]: https://help.yahoo.com/kb/SLN15241.html
[yahoo-servers]: https://help.yahoo.com/kb/SLN4075.html
[aol-password]: https://help.aol.com/articles/Create-and-manage-app-password
[aol-servers]: https://help.aol.com/articles/how-do-i-use-other-email-applications-to-send-and-receive-my-aol-mail
