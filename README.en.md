<p align="center">
  <a href="https://nexusmail.cn/en/"><img src="https://nexusmail.cn/img/icon.png" width="88" height="88" alt="NexusMail"></a>
</p>

<h1 align="center">NexusMail</h1>

<p align="center">
  <b>One inbox for every mailbox.</b><br>
  A native mail client for iPhone, iPad and Mac, and a Docker edition you can run yourself.
</p>

<p align="center">
  <a href="https://nexusmail.cn/tf"><img src="https://img.shields.io/badge/TestFlight-public%20beta-0A84FF?logo=apple&logoColor=white" alt="TestFlight public beta"></a>
  <img src="https://img.shields.io/badge/iOS-18%2B-111111?logo=apple" alt="iOS 18+">
  <img src="https://img.shields.io/badge/macOS-15%2B-111111?logo=apple" alt="macOS 15+">
  <a href="https://github.com/Aho1ic/nexusmail-app/pkgs/container/nexusmail-app"><img src="https://img.shields.io/badge/Docker-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white" alt="Docker amd64 | arm64"></a>
  <a href="LICENSE.md"><img src="https://img.shields.io/badge/License-FSL--1.1--ALv2-6A5CF5" alt="FSL-1.1-ALv2"></a>
  <a href="https://linux.do"><img src="https://img.shields.io/badge/LINUX%20DO-community-F5B400" alt="LINUX DO"></a>
</p>

<p align="center"><a href="README.md">简体中文</a> · <b>English</b></p>

<p align="center">
  <a href="https://nexusmail.cn/en/"><img src="https://nexusmail.cn/img/readme-en-hero.webp" alt="NexusMail: one inbox for every mailbox"></a>
</p>

<p align="center">
  <a href="#features">Features</a> ·
  <a href="#get-the-app">Get the app</a> ·
  <a href="#the-docker-edition">Docker edition</a> ·
  <a href="#whats-in-this-repository">This repository</a> ·
  <a href="#license">License</a> ·
  <a href="#community">Community</a>
</p>

---

## Features

Gmail, Outlook, iCloud, Yahoo, QQ Mail, NetEase 163 / 126 and any IMAP account in one inbox. Your devices talk to your mail provider directly; mail never passes through NexusMail servers.

### 01 · Mail codes that fill in on every device

<img src="https://nexusmail.cn/img/readme-en-relay.webp" alt="Verification codes that fill in across devices">

When a code arrives by mail, it is offered above the iPhone keyboard and under the field on your Mac, just like a code from a text message. Copy it from the alert in one tap, or have new codes go to the clipboard on their own. Turn on NexusMail once under AutoFill & Passwords in Settings.

### 02 · Offline alerts over APNs

<img src="https://nexusmail.cn/img/readme-en-push.webp" alt="Offline alerts over APNs">

No need to keep the app running. With the app closed, new mail still arrives in real time through the Apple Push Notification service, and codes copy right from the alert; on the Mac, NexusMail stays in the menu bar. Background alerts are turned on per mailbox; a push only signals new mail, and your device fetches the content from your mailbox itself.

### 03 · One Apple Account, every device in sync

<img src="https://nexusmail.cn/img/readme-en-sync.webp" alt="iCloud sync across devices">

Mailboxes, passwords, preferences and temporary addresses sync across the devices on your Apple Account, so a new device needs no setup. Sync runs through iCloud Keychain, end-to-end encrypted, never through NexusMail servers, and is turned on per device.

### 04 · Official temporary mail

<img src="https://nexusmail.cn/img/readme-en-temp.webp" alt="Official temporary mail">

Create a one-time address for sign-ups and verification. The Dynamic Island shows the time left and the latest code, and everything is cleared when it expires.

### 05 · Remote content blocked by default

<img src="https://nexusmail.cn/img/readme-en-privacy.webp" alt="Remote content blocked by default">

Remote images and tracking pixels stay off by default, so senders never learn your IP address or when you read; allow them per message or per sender. Passwords live in the system Keychain; translation and summaries run on device first, and your own model API is called directly; no ads and no third-party analytics SDKs.

### 06 · Native SwiftUI · Liquid Glass

<img src="https://nexusmail.cn/img/readme-en-native.webp" alt="Native SwiftUI interface">

Every app is native SwiftUI, using the system's Liquid Glass on iOS 26 and macOS 26, with full dark mode.

### Inbox tools

| Feature | What it does |
| --- | --- |
| Unified inbox | All accounts together, with groups, colors and sender stacks |
| AI translation / summaries | Apple Translation by default, offline; key points and to-dos from long mail; bring your own model API |
| Undo send · Send later | A configurable window to take mail back (5 seconds by default); delivery at a set time |
| Snooze | Out of the inbox for now, back unread on time |
| To reply · Follow-ups | Personal mail sent to you and not yet answered; a reminder when sent mail gets no reply |
| Menu bar | Mail keeps arriving on the Mac with the window closed; unread count in the Dock |
| Drafts everywhere | Drafts saved to your mailbox's Drafts folder, editable on any device |

## Get the app

| Platform | Requires | Get it |
| --- | --- | --- |
| iPhone · iPad | iOS 18 or later | [TestFlight beta](https://nexusmail.cn/tf), free |
| Mac | macOS 15 or later | The same [beta link](https://nexusmail.cn/tf) |
| Docker | Linux `amd64` / `arm64` | `ghcr.io/aho1ic/nexusmail-app`, see below |

Install TestFlight from the App Store, then open <https://nexusmail.cn/tf>, accept and install. Website: <https://nexusmail.cn/en/>

## The Docker edition

<img src="https://nexusmail.cn/img/readme-en-docker.webp" alt="The self-hosted Docker edition">

A complete self-hosted mail service in one Go process:

- **Web client**: unified inbox, reading, writing and search
- **Mail sync**: live IMAP sync, full-text search, remote drafts, an SMTP outbox
- **API**: REST / WebSocket, contracts in [`api/`](api/)
- **Temporary-mail gateway**: built in, receiving through a Cloudflare Email Worker or LMTP
- **Credentials**: mailbox credentials are stored AES-256-GCM-encrypted under the master key, which is never stored

### Quick start

```sh
git clone https://github.com/Aho1ic/nexusmail-app.git && cd nexusmail-app
cp .env.example .env
openssl rand -base64 32        # put this in .env as NEXUSMAIL_MASTER_KEY
# and set NEXUSMAIL_API_KEY to a random string of at least 32 characters
docker compose up --build
```

Open `http://localhost:13737` and sign in with the API key.

To use the published image (`linux/amd64`, `linux/arm64`): add `NEXUSMAIL_IMAGE=ghcr.io/aho1ic/nexusmail-app:latest` to `.env`, and make the last step

```sh
docker compose pull && docker compose up -d --no-build
```

This repository's [GitHub Actions](.github/workflows/release-image.yml) builds it from this source whenever `VERSION` changes. Replace `latest` with a version number to pin one.

### Configuration

- **OAuth**: Gmail and Outlook need your own OAuth client, registered with the provider and put in `.env` or under Settings → OAuth. QQ, 163, 126 and iCloud use the provider's client authorization code or app-specific password, not the web password. See [provider authorization](docs/provider-authorization.md).
- **Production**: set `NEXUSMAIL_PUBLIC_URL` to the final HTTPS address. Every secret has a `_FILE` variant (e.g. `NEXUSMAIL_MASTER_KEY_FILE`). Behind a reverse proxy, list it in `NEXUSMAIL_TRUSTED_PROXIES`; leave it empty when the port is exposed directly.
- **Temporary mail**: receives through a Cloudflare Email Worker ([`deploy/cloudflare/`](deploy/cloudflare/README.md)) or LMTP; see `.env.example`.
- **Data**: everything lives in the `/data` volume; back it up encrypted. To move to another server, Settings → 备份 (Backup) exports the accounts and settings into a file encrypted with a passphrase; mail is not in it.
- **Sign-in code**: once turned on in Settings → 登录 (Sign-in), signing in also asks for a code of an authenticator app, and scripts need an API token. If the phone and the recovery codes are both gone, run `docker compose exec nexusmail nexusmail login-code off`.

## What's in this repository

This repository holds **the complete source of the Docker edition** and **the parts of the iPhone and Mac apps that touch your mailbox and your privacy**, so you can check how the apps use your credentials and where they send data. The apps' interface and NexusMail's official services (official accounts, subscriptions, official temporary mail, background alerts, AI) are not here; the interface files that handle credentials are included, read-only, in [`audit/`](audit/README.md).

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

```sh
go test -tags sqlite_fts5 ./...                            # the server and the mail engine (Go 1.26, CGO)
cd web && npm ci && npm test                               # the web client (Node 22–24)
TARGETS=macos bash scripts/build-apple-mailcore.sh         # the engine's XCFramework, with gomobile (macOS, Xcode)
swift test --package-path apple/Packages/NexusNetworking   # each Swift package tests on its own like this
```

iOS has no reproducible builds, so this source cannot prove that the App Store binary was built from it. What it answers is what the apps do with your credentials and where they send data.

## License

[FSL-1.1-ALv2](LICENSE.md) (Functional Source License): you may read, audit, modify, deploy and use it yourself, the self-hosted server included; the one thing it does not allow is building a product or service that competes with NexusMail. Each version becomes Apache-2.0 two years after it is released. This is source-available, not an OSI open-source license. The NexusMail name and icon are not licensed.

## Feedback and contributing

- **Bugs and ideas**: open an issue. App interface bugs are welcome too; they are fixed internally. **Do not paste mail content, addresses or any token.**
- **Security issues**: not in a public issue — see [SECURITY.md](SECURITY.md).
- **Contributing code**: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Community

Scan with WeChat to join the NexusMail group (the code is refreshed weekly):

<p><img src="https://nexusmail.cn/img/wechat-group.jpg" width="240" alt="NexusMail WeChat group"></p>

## Thanks

Thanks to the [LINUX DO](https://linux.do) community.
