<p align="center"><img src="https://nexusmail.cn/img/icon.png" width="96" height="96" alt="NexusMail"></p>

<h1 align="center">NexusMail</h1>

<p align="center">所有邮箱，一个收件箱。iPhone · iPad · Mac 原生客户端，以及可以自己部署的 Docker 版。</p>

<p align="center"><a href="https://nexusmail.cn">官网</a> · <a href="https://nexusmail.cn/tf">TestFlight 公测</a> · <a href="#english">English</a></p>

## 中文

NexusMail 有两种用法：

- **iPhone / iPad / Mac App**：SwiftUI 原生，TestFlight 免费公测，打开 <https://nexusmail.cn/tf> 就能加入（iOS 18、macOS 15 起）。
- **Docker 版**：一个完整的自托管邮件服务，网页客户端加 API，源码就在这个仓库，克隆就能跑。

### App 的亮点

| | |
| --- | --- |
| **验证码接力** | 像短信验证码在 Apple 设备间接力一样：邮件里的验证码，iPhone 键盘上方、Mac 输入框下方都会自动出现；通知里也能一键复制 |
| **App 退出也有推送** | 基于 Apple 推送（APNs），不用一直开着 App；后台提醒按邮箱单独开启，推送里不带邮件内容 |
| **iCloud 同步** | 打开同步后，同一个 Apple 账户下的设备自动同步邮箱、授权码、设置和临时邮箱，走 iCloud 钥匙串端到端加密 |
| **官方临时邮箱** | 一键生成临时地址，灵动岛显示倒计时和验证码，到期自动清除 |
| **图片不自动加载** | 远程图片和追踪像素默认拦下，发件人拿不到你的 IP 和打开时间 |
| **收件箱清零** | 撤销发送、稍后发送、稍后提醒、待回复、跟进提醒；AI 翻译和摘要默认在本机 |

收信、发信都是你的设备直连邮箱服务商，邮件不经过 NexusMail 的服务器。App 界面层的代码不在这个仓库，但 App 里和你的邮箱、隐私有关的代码都在（见下文“App 的部分在哪里”），你可以自己核实它做了什么。

### Docker 版

一个 Go 进程把 QQ、163、126、Gmail、Outlook、iCloud、Yahoo、AOL 的邮箱汇总到一起：

- 网页客户端：统一收件箱、阅读、写信、搜索
- IMAP 实时同步、全文搜索、远端草稿、SMTP 发信队列
- REST / WebSocket API（契约在 [`api/`](api/)）
- 内置临时邮箱网关，收信可以用 Cloudflare Email Worker 或 LMTP
- 邮箱凭据用主密钥 AES-256-GCM 加密后才入库，主密钥本身不入库

#### 运行

```sh
git clone https://github.com/Aho1ic/nexusmail-app.git && cd nexusmail-app
cp .env.example .env
openssl rand -base64 32        # 填进 .env 的 NEXUSMAIL_MASTER_KEY
# 再把 NEXUSMAIL_API_KEY 设成至少 32 个字符的随机串
docker compose up --build
```

打开 `http://localhost:13737`，输入 API Key 登录。

不想自己构建，可以用现成的镜像（`linux/amd64` 和 `linux/arm64`）：在 `.env` 里加上 `NEXUSMAIL_IMAGE=ghcr.io/aho1ic/nexusmail-app:latest`，最后一步换成

```sh
docker compose pull && docker compose up -d --no-build
```

镜像由这个仓库的 [GitHub Actions](.github/workflows/release-image.yml) 在 `VERSION` 变化时从源码构建。要固定版本，把 `latest` 换成版本号。

#### 配置要点

- Gmail、Outlook 用 OAuth 授权：需要你在服务商控制台注册自己的 OAuth 客户端，填进 `.env` 或页面里的“设置 → OAuth”。QQ、163、126、iCloud 用服务商生成的客户端授权码或 App 专用密码，不是网页登录密码。详见 [邮箱授权说明](docs/provider-authorization.md)。
- 生产环境要把 `NEXUSMAIL_PUBLIC_URL` 改成最终的 HTTPS 地址。所有密钥都支持 `_FILE` 变体（例如 `NEXUSMAIL_MASTER_KEY_FILE`）。前面有反向代理时，把代理地址填进 `NEXUSMAIL_TRUSTED_PROXIES`；直接暴露端口时留空。
- 临时邮箱网关的收信可以用 Cloudflare Email Worker（[`deploy/cloudflare/`](deploy/cloudflare/README.md)）或 LMTP，变量见 `.env.example`。
- 数据都在 `/data` 卷里，请纳入加密备份。

### App 的部分在哪里

| 目录 | 内容 |
| --- | --- |
| `mobilebridge/` | App 通过 gomobile 调用的 Go 邮件引擎（IMAP、SMTP、OAuth） |
| `apple/Packages/NexusMailEngine` | App 调用上面这个引擎的那一层 |
| `apple/Packages/NexusNetworking` | 发往官方服务器的全部请求 |
| `apple/Packages/NexusPersistence` | 本机数据库 |
| `apple/Packages/NexusSync` | 跨设备同步 |
| `apple/Packages/NexusDiagnostics` | 统计数据白名单和日志脱敏 |
| `apple/**/PrivacyInfo.xcprivacy`、`*.entitlements` | 每个 App 和扩展的隐私清单与系统权限 |
| `audit/` | 界面层的摘录：钥匙串里的凭据、同步、推送 |
| `api/` | 自托管服务端和官方服务的接口契约（OpenAPI） |

**这里没有 iPhone / Mac App 的界面代码，也没有 NexusMail 官方服务（官方账号、订阅、官方临时邮箱、后台提醒、AI）的代码。** App 界面层中处理凭据的几个文件，作为只读摘录放在 [`audit/`](audit/README.md)。

```sh
go test -tags sqlite_fts5 ./...                       # 服务端和邮件引擎（Go 1.26，需要 CGO）
cd web && npm ci && npm test                          # 网页客户端（Node 22–24）
TARGETS=macos bash scripts/build-apple-mailcore.sh    # 用 gomobile 编出引擎的 XCFramework（macOS、Xcode）
swift test --package-path apple/Packages/NexusNetworking   # 每个 Swift 包都可以这样单独测试
```

iOS 没有可复现构建，所以这份源码不能证明 App Store 上的安装包就是从它编出来的。它能回答的是：App 用你的凭据做什么、往哪里发数据。

### 许可证

[FSL-1.1-ALv2](LICENSE.md)（Functional Source License）：你可以阅读、审计、修改、自己部署和使用（包括自托管服务端）；唯一禁止的是用它做与 NexusMail 竞争的产品或服务。每个版本发布满两年后自动转为 Apache-2.0。这是“源码公开”，不是 OSI 认可的开源许可证。“NexusMail”名称和图标不在授权范围内。

### 反馈

- 问题和建议：提 issue。App 界面上的问题也可以提，修复在内部完成。**不要贴邮件内容、邮箱地址或任何令牌。**
- 安全问题：不要提公开 issue，请看 [SECURITY.md](SECURITY.md)。
- 贡献代码：见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## English

All your mailboxes in one inbox. Native apps for iPhone, iPad and Mac, and a Docker edition you can run yourself.

- **iPhone / iPad / Mac apps**: native SwiftUI, in a free TestFlight beta at <https://nexusmail.cn/tf> (iOS 18 and macOS 15 or later).
- **Docker edition**: a complete self-hosted mail service, a web client plus an API. The source is this repository; clone it and run it.

### What the apps do

| | |
| --- | --- |
| **Code relay** | Like text-message codes on Apple devices: a code from your mail shows up above the iPhone keyboard and under the field on your Mac, and copies from the alert in one tap |
| **Alerts with the app closed** | Built on Apple Push (APNs). Background alerts are turned on per mailbox, and pushes carry no mail content |
| **iCloud sync** | Turn on sync and every device on your Apple Account gets your mailboxes, passwords, settings and temporary addresses, through iCloud Keychain, end-to-end encrypted |
| **Official temporary mail** | A temporary address in one tap, with the countdown and the code in the Dynamic Island; cleared when it expires |
| **Images stay off** | Remote images and tracking pixels are blocked by default, so senders never learn your IP or when you read their mail |
| **Inbox zero** | Undo send, send later, snooze, to-reply and follow-ups; AI translation and summaries run on device first |

Your devices talk to your mail provider directly; mail never passes through NexusMail's servers. The apps' interface code is not here, but every part that touches your mailbox and your privacy is (see "Where the app parts are"), so you can check what it does.

### The Docker edition

One Go process that brings QQ, 163, 126, Gmail, Outlook, iCloud, Yahoo and AOL mailboxes together:

- A web client: unified inbox, reading, writing, search
- Live IMAP sync, full-text search, remote drafts, an SMTP outbox
- A REST / WebSocket API (contracts in [`api/`](api/))
- A built-in temporary-mail gateway that receives through a Cloudflare Email Worker or LMTP
- Mailbox credentials are stored AES-256-GCM-encrypted under the master key, which is never stored

#### Run it

```sh
git clone https://github.com/Aho1ic/nexusmail-app.git && cd nexusmail-app
cp .env.example .env
openssl rand -base64 32        # put this in .env as NEXUSMAIL_MASTER_KEY
# and set NEXUSMAIL_API_KEY to a random string of at least 32 characters
docker compose up --build
```

Open `http://localhost:13737` and sign in with the API key.

To skip the build, use the published image (`linux/amd64` and `linux/arm64`): add `NEXUSMAIL_IMAGE=ghcr.io/aho1ic/nexusmail-app:latest` to `.env`, and make the last step

```sh
docker compose pull && docker compose up -d --no-build
```

This repository's [GitHub Actions](.github/workflows/release-image.yml) builds it from this source whenever `VERSION` changes. Replace `latest` with a version number to pin one.

#### Configuration

- Gmail and Outlook use OAuth: register your own OAuth client with the provider and put it in `.env` or under Settings → OAuth. QQ, 163, 126 and iCloud use the provider's client authorization code or app-specific password, not the web password. See [provider authorization](docs/provider-authorization.md).
- In production set `NEXUSMAIL_PUBLIC_URL` to the final HTTPS address. Every secret has a `_FILE` variant (e.g. `NEXUSMAIL_MASTER_KEY_FILE`). Behind a reverse proxy, list it in `NEXUSMAIL_TRUSTED_PROXIES`; leave it empty when the port is exposed directly.
- The temporary-mail gateway receives through a Cloudflare Email Worker ([`deploy/cloudflare/`](deploy/cloudflare/README.md)) or LMTP; see `.env.example`.
- Everything lives in the `/data` volume; back it up encrypted.

### Where the app parts are

| Directory | What it is |
| --- | --- |
| `mobilebridge/` | The Go mail engine (IMAP, SMTP, OAuth) the apps call through gomobile |
| `apple/Packages/NexusMailEngine` | The apps' layer over that engine |
| `apple/Packages/NexusNetworking` | Every request to the official servers |
| `apple/Packages/NexusPersistence` | The on-device database |
| `apple/Packages/NexusSync` | Syncing between devices |
| `apple/Packages/NexusDiagnostics` | The analytics allowlist and log redaction |
| `apple/**/PrivacyInfo.xcprivacy`, `*.entitlements` | Each app and extension's privacy manifest and system permissions |
| `audit/` | Excerpts from the interface layer: credentials in the keychain, sync, push |
| `api/` | The self-hosted server's and the official services' contracts (OpenAPI) |

**The iPhone and Mac apps' interface and NexusMail's official services (official accounts, subscriptions, official temporary mail, background alerts, AI) are not here.** The few interface files that handle credentials are included, read-only, in [`audit/`](audit/README.md).

```sh
go test -tags sqlite_fts5 ./...                       # the server and the mail engine (Go 1.26, CGO)
cd web && npm ci && npm test                          # the web client (Node 22–24)
TARGETS=macos bash scripts/build-apple-mailcore.sh    # the engine's XCFramework, with gomobile (macOS, Xcode)
swift test --package-path apple/Packages/NexusNetworking   # each Swift package tests on its own like this
```

iOS has no reproducible builds, so this source cannot prove that the App Store binary was built from it. What it answers is what the apps do with your credentials and where they send data.

### License

[FSL-1.1-ALv2](LICENSE.md) (Functional Source License): you may read, audit, modify, deploy and use it yourself, the self-hosted server included; the one thing it does not allow is building a product or service that competes with NexusMail. Each version becomes Apache-2.0 two years after it is released. This is source-available, not an OSI open-source license. The NexusMail name and icon are not licensed.

### Feedback

- Bugs and ideas: open an issue. App interface bugs are welcome too; they are fixed internally. **Do not paste mail content, addresses or any token.**
- Security issues: not in a public issue — see [SECURITY.md](SECURITY.md).
- Contributing code: see [CONTRIBUTING.md](CONTRIBUTING.md).

## 交流群 · Community

微信扫码加入 NexusMail 交流群（二维码每周更新）· Scan with WeChat to join the NexusMail group (the code is refreshed weekly):

<p><img src="https://nexusmail.cn/img/wechat-group.jpg" width="260" alt="NexusMail 微信交流群 / WeChat group"></p>

## 致谢 · Thanks

感谢 [LINUX DO](https://linux.do) 社区。Thanks to the [LINUX DO](https://linux.do) community.
