<p align="center">
  <a href="https://nexusmail.cn"><img src="https://nexusmail.cn/img/icon.png" width="88" height="88" alt="NexusMail"></a>
</p>

<h1 align="center">NexusMail</h1>

<p align="center">
  <b>一个收件箱，管理全部邮箱。</b><br>
  面向 iPhone、iPad 与 Mac 的原生邮件客户端，以及可自行部署的 Docker 版本。
</p>

<p align="center">
  <a href="https://nexusmail.cn/tf"><img src="https://img.shields.io/badge/TestFlight-%E5%85%AC%E6%B5%8B%E4%B8%AD-0A84FF?logo=apple&logoColor=white" alt="TestFlight 公测中"></a>
  <img src="https://img.shields.io/badge/iOS-18%2B-111111?logo=apple" alt="iOS 18+">
  <img src="https://img.shields.io/badge/macOS-15%2B-111111?logo=apple" alt="macOS 15+">
  <a href="https://github.com/Aho1ic/nexusmail-app/pkgs/container/nexusmail-app"><img src="https://img.shields.io/badge/Docker-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white" alt="Docker amd64 | arm64"></a>
  <a href="LICENSE.md"><img src="https://img.shields.io/badge/License-FSL--1.1--ALv2-6A5CF5" alt="FSL-1.1-ALv2"></a>
  <a href="https://linux.do"><img src="https://img.shields.io/badge/LINUX%20DO-%E7%A4%BE%E5%8C%BA-F5B400" alt="LINUX DO"></a>
</p>

<p align="center"><b>简体中文</b> · <a href="README.en.md">English</a></p>

<p align="center">
  <a href="https://nexusmail.cn"><img src="https://nexusmail.cn/img/readme-hero.webp" alt="NexusMail：一个收件箱，管理全部邮箱"></a>
</p>

<p align="center">
  <a href="#功能亮点">功能亮点</a> ·
  <a href="#获取-app">获取 App</a> ·
  <a href="#docker-版">Docker 版</a> ·
  <a href="#仓库内容">仓库内容</a> ·
  <a href="#许可证">许可证</a> ·
  <a href="#交流群">交流群</a>
</p>

---

## 功能亮点

统一管理 QQ、网易 163 / 126、Gmail、Outlook、iCloud、Yahoo 与任意 IMAP 邮箱。收发信由设备直连邮件服务商，邮件不经过 NexusMail 服务器。

### 01 · 邮件验证码，跨设备自动填充

<img src="https://nexusmail.cn/img/readme-relay.webp" alt="验证码跨设备自动填充">

验证码邮件到达后，iPhone 键盘上方与 Mac 输入框下方同步提供填充建议，体验与短信验证码一致。通知内支持一键复制，也可设置为自动写入剪贴板。首次使用需在系统设置的“自动填充与密码”中启用 NexusMail。

### 02 · 基于 APNs 的离线推送

<img src="https://nexusmail.cn/img/readme-push.webp" alt="基于 APNs 的离线推送">

无需常驻后台。App 退出后，新邮件仍通过 Apple 推送服务实时送达，验证码可在通知中直接复制；Mac 端驻留菜单栏持续收信。后台提醒按邮箱启用，推送仅包含新邮件信号，通知正文由设备直接从邮箱获取。

### 03 · 同一 Apple 账户，多设备同步

<img src="https://nexusmail.cn/img/readme-sync.webp" alt="iCloud 多设备同步">

邮箱账户、授权凭据、偏好设置与临时邮箱在同一 Apple 账户下的设备间自动同步，新设备无需重新添加邮箱。同步经 iCloud 钥匙串端到端加密完成，NexusMail 服务器不参与；需在各设备上分别开启。

### 04 · 官方临时邮箱

<img src="https://nexusmail.cn/img/readme-temp.webp" alt="官方临时邮箱">

一键生成一次性收件地址，用于注册与验证场景。灵动岛实时显示剩余时间与最新验证码，到期后数据自动清除。

### 05 · 远程内容默认拦截

<img src="https://nexusmail.cn/img/readme-privacy.webp" alt="远程内容默认拦截">

远程图片与追踪像素默认不加载，发件方无法获取你的 IP 地址与阅读时间，可按单封邮件或按发件人授权加载。授权码保存于系统钥匙串；翻译与摘要优先在设备端完成，自定义模型 API 由设备直连；不含广告，不集成第三方统计 SDK。

### 06 · SwiftUI 原生 · 液态玻璃

<img src="https://nexusmail.cn/img/readme-native.webp" alt="SwiftUI 原生界面">

三端均为 SwiftUI 原生应用，在 iOS 26 与 macOS 26 上采用系统液态玻璃设计语言，完整适配深色模式。

### 效率工具

| 功能 | 说明 |
| --- | --- |
| 统一收件箱 | 多账户聚合，支持分组、配色与发件人聚合 |
| AI 翻译 / 摘要 | 默认使用系统翻译，离线可用；长邮件生成要点并提取待办；支持自定义模型 API |
| 撤销发送 · 定时发送 | 可配置的撤回窗口（默认 5 秒）；指定时间投递 |
| 稍后提醒 | 暂时移出收件箱，到期以未读状态返回 |
| 待回复 · 跟进提醒 | 筛选直接发给你、尚未回复的个人来信；已发邮件无回复时提醒 |
| 菜单栏常驻 | Mac 关闭窗口后持续收信，Dock 显示未读数 |
| 草稿跨设备 | 草稿保存至邮箱草稿夹，任意设备继续编辑 |

## 获取 App

| 平台 | 系统要求 | 获取方式 |
| --- | --- | --- |
| iPhone · iPad | iOS 18 及以上 | [TestFlight 公测](https://nexusmail.cn/tf)，免费 |
| Mac | macOS 15 及以上 | 与 iOS 共用 [公测链接](https://nexusmail.cn/tf) |
| Docker | Linux `amd64` / `arm64` | `ghcr.io/aho1ic/nexusmail-app`，见下文 |

先在 App Store 安装 TestFlight，再打开 <https://nexusmail.cn/tf> 接受邀请并安装。官网：<https://nexusmail.cn>

## Docker 版

<img src="https://nexusmail.cn/img/readme-docker.webp" alt="Docker 自托管版本">

完整的自托管邮件服务，单个 Go 进程即可运行：

- **网页客户端**：统一收件箱、阅读、写信与搜索
- **邮件同步**：IMAP 实时同步、全文检索、远端草稿、SMTP 发信队列
- **API**：REST / WebSocket，契约见 [`api/`](api/)
- **临时邮箱网关**：内置，收信可用 Cloudflare Email Worker 或 LMTP
- **凭据安全**：邮箱凭据经主密钥 AES-256-GCM 加密后入库，主密钥本身不入库

### 快速开始

```sh
git clone https://github.com/Aho1ic/nexusmail-app.git && cd nexusmail-app
cp .env.example .env
openssl rand -base64 32        # 填入 .env 的 NEXUSMAIL_MASTER_KEY
# 再将 NEXUSMAIL_API_KEY 设为至少 32 个字符的随机串
docker compose up --build
```

打开 `http://localhost:13737`，使用 API Key 登录。

使用预构建镜像（`linux/amd64`、`linux/arm64`）：在 `.env` 中加入 `NEXUSMAIL_IMAGE=ghcr.io/aho1ic/nexusmail-app:latest`，并将最后一步改为

```sh
docker compose pull && docker compose up -d --no-build
```

镜像由本仓库的 [GitHub Actions](.github/workflows/release-image.yml) 在 `VERSION` 变化时从源码构建；需要固定版本时，将 `latest` 换成版本号。

### 配置要点

- **OAuth**：Gmail、Outlook 需在服务商控制台注册自己的 OAuth 客户端，填入 `.env` 或页面中的“设置 → OAuth”。QQ、163、126、iCloud 使用服务商生成的客户端授权码或 App 专用密码，而非网页登录密码。详见 [邮箱授权说明](docs/provider-authorization.md)。
- **生产部署**：将 `NEXUSMAIL_PUBLIC_URL` 设为最终的 HTTPS 地址。所有密钥均支持 `_FILE` 变体（如 `NEXUSMAIL_MASTER_KEY_FILE`）。位于反向代理之后时，将代理地址填入 `NEXUSMAIL_TRUSTED_PROXIES`；直接暴露端口时留空。
- **临时邮箱收信**：Cloudflare Email Worker（[`deploy/cloudflare/`](deploy/cloudflare/README.md)）或 LMTP，变量见 `.env.example`。
- **数据**：全部位于 `/data` 卷，请纳入加密备份。换服务器时，“设置 → 备份”可以把账户和设置导出成用口令加密的文件，邮件不在里面。
- **登录验证码**：在“设置 → 登录”打开后，登录要再输验证器 App 的验证码，脚本要改用 API 令牌。手机和恢复码都没有了，运行 `docker compose exec nexusmail nexusmail login-code off`。

## 仓库内容

本仓库包含 **Docker 版的完整源码**，以及 **iPhone / Mac App 中与邮箱和隐私相关的代码**，用于核实 App 如何处理你的凭据、向哪里发送数据。App 界面层与 NexusMail 官方服务（官方账号、订阅、官方临时邮箱、后台提醒、AI）不在本仓库；界面层中处理凭据的文件以只读摘录形式放在 [`audit/`](audit/README.md)。

| 目录 | 内容 |
| --- | --- |
| `mobilebridge/` | App 通过 gomobile 调用的 Go 邮件引擎（IMAP、SMTP、OAuth） |
| `apple/Packages/NexusMailEngine` | App 调用上述引擎的封装层 |
| `apple/Packages/NexusNetworking` | 发往官方服务器的全部请求 |
| `apple/Packages/NexusPersistence` | 本机数据库 |
| `apple/Packages/NexusSync` | 跨设备同步 |
| `apple/Packages/NexusDiagnostics` | 统计数据白名单与日志脱敏 |
| `apple/**/PrivacyInfo.xcprivacy`、`*.entitlements` | 各 App 与扩展的隐私清单和系统权限 |
| `audit/` | 界面层摘录：钥匙串凭据、同步、推送 |
| `api/` | 自托管服务端与官方服务的接口契约（OpenAPI） |

```sh
go test -tags sqlite_fts5 ./...                            # 服务端与邮件引擎（Go 1.26，需要 CGO）
cd web && npm ci && npm test                               # 网页客户端（Node 22–24）
TARGETS=macos bash scripts/build-apple-mailcore.sh         # 用 gomobile 构建引擎 XCFramework（macOS、Xcode）
swift test --package-path apple/Packages/NexusNetworking   # 各 Swift 包均可单独测试
```

iOS 没有可复现构建，因此这份源码无法证明 App Store 上的安装包由它构建；它回答的是 App 如何使用你的凭据、向哪里发送数据。

## 许可证

[FSL-1.1-ALv2](LICENSE.md)（Functional Source License）：可以阅读、审计、修改、自行部署和使用（包括自托管服务端），唯一禁止的是用于与 NexusMail 竞争的产品或服务。每个版本发布满两年后自动转为 Apache-2.0。这是“源码公开”，不是 OSI 认可的开源许可证。“NexusMail”名称与图标不在授权范围内。

## 反馈与贡献

- **问题与建议**：提交 issue；App 界面问题同样欢迎，修复在内部完成。**请勿粘贴邮件内容、邮箱地址或任何令牌。**
- **安全问题**：请勿提交公开 issue，见 [SECURITY.md](SECURITY.md)。
- **贡献代码**：见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 交流群

微信扫码加入 NexusMail 交流群（二维码每周更新）：

<p><img src="https://nexusmail.cn/img/wechat-group.jpg" width="240" alt="NexusMail 微信交流群"></p>

## 致谢

感谢 [LINUX DO](https://linux.do) 社区。
