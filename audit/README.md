# Excerpts from the app's interface layer

The files under this directory are copied, unchanged, from the app's source at the commit this repository was last synced from. They are here to be read, not built: they depend on code that is not published.

They are the interface-layer code that touches your credentials or acts on a push:

| File | What to look at |
| --- | --- |
| `apple/Packages/NexusFeatures/…/Accounts/PersonalAccountCredentialStore.swift` | How a mailbox's password or authorization code is kept in the keychain |
| `apple/Packages/NexusFeatures/…/Accounts/PersonalAccountSync.swift` | Which mailboxes and secrets are synced to your other devices, and when one is marked removed |
| `apple/Packages/NexusFeatures/…/Settings/PersonalSettingsSync.swift` | Which settings are synced, and through iCloud Keychain |
| `apple/Packages/NexusFeatures/…/Notifications/PersonalPushDirectory.swift` | What the notification extension is given to reach a mailbox: the provider and the keychain reference, no address or mail |
| `apple/Extensions/NotificationService/` | What the notification extension does when a push arrives |

[`SHA256SUMS`](SHA256SUMS) lists each file's hash. An excerpt is never edited by hand; a change reaches it only through the app's own file, so pull requests do not change this directory.

## 中文

这里的文件从 App 源码原样复制，版本与本仓库最近一次同步一致。它们依赖未公开的代码，只用来阅读，不能编译。内容是界面层里接触你凭据、或者在收到推送时执行的代码：钥匙串里的凭据存储、邮箱和密钥的跨设备同步、设置同步、推送路由记录，以及通知扩展。`SHA256SUMS` 列出了每个文件的哈希；摘录不手工修改，也不通过 PR 修改。
