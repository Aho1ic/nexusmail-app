# NexusMail 融合规格：TempMail Gateway 与 50% 中轴 3D 翻页工作区

> 状态：**已确认 v0.2（2026-10-03）**。§14 六项全部按推荐默认值拍板；轨道 A 可从 Phase 1 开工，Phase 5A 可立即并行（见 §11.0）。
>
> 角色：本文**设计内容由维护者负责**；执行代理按 §15 领取 §11 工单，只允许修改工单「状态」列与 §16 偏差申请记录。
>
> 分支：`claude/nexusmail-fusion-3d-workspace-bce899`
>
> 权威关系：本文是本特性的设计基线。通用开发约定以 [`AGENTS.md`](../../AGENTS.md) 为准；落地后的 HTTP 契约以 [`api/openapi.yaml`](../../api/openapi.yaml) 为准，schema 以 `migrations/000006_tempmail_and_policies.up.sql` 为准；三者与本文冲突时先修正本文。
>
> 方法：**grill-me**（§3：先拷打高风险设计，再给出带依据的抉择）+ **Trellis**（§11：每个阶段「规格 → 最小改动实现 → 自动化与冒烟验证」闭环，门禁未过不进入下一阶段）。

---

## 0. 摘要

| 决策点 | 结论 |
| --- | --- |
| 数据隔离 | 临时邮件体系**独立建表**（`temp_domains` / `temp_mailboxes` / `temp_messages` + 独立 FTS5），不触碰 `messages`；只共享 `blob_objects` 内容寻址存储，并修补孤儿回收的引用检查。 |
| 入站双轨 | Cloudflare Email Worker（HTTP webhook）、本机 LMTP 守护进程（HTTP deliver）、可选内嵌 LMTP 监听，三个适配器收敛到同一个 `Inbound.Accept(envelope, raw)` 用例；机器通道使用独立的 `NEXUSMAIL_INBOUND_SECRET` + HMAC 签名，绝不复用主 API Key。 |
| 策略外发安全 | 策略密钥（Telegram Bot Token、Webhook Secret、敏感 Header）用现有 `cryptobox`（AES-256-GCM）密封落库、只写不读；防环为四层：目标域名黑名单 + 自有 loop header + `Auto-Submitted` 尊重 + 速率上限；Webhook 走防 SSRF 拨号器；Telegram 错误强制脱敏（`*url.Error` 会把含 token 的 URL 带进日志）。 |
| 3D 翻页 | **整卡绕 Y=50% 中轴 `rotateX(180deg)`**，正面=主邮箱、背面=Gateway，两棵 React 树各只渲染一次；拒绝"分离式翻页（split-flap）"，因为它要求同一棵树渲染两份。静止态移除全部 transform，非活动面 `inert` + `visibility:hidden`，翻转中禁用命中测试与 backdrop-filter。 |
| 实时复用 | 复用 `realtime.Hub` 唯一 socket，新增 `TEMP_MAIL_RECEIVED` / `TEMP_MAILBOX_UPDATED` / `TEMP_DOMAIN_UPDATED`；提交后发布；前端只让邮件类事件触发主 feed 刷新，并补齐重连 resync 订阅。 |
| OTP | 复用并强化已有的 `internal/mail/otp.go`（关键词锚定），**不移植** tempmail 的裸数字兜底；补齐分段码（`123 456`）与缺失关键词。 |
| 生命周期 | 临时邮箱默认 TTL 30 分钟、每次续期 30 分钟、最长存活 24 小时；另支持长期邮箱（`expires_at = NULL`，消息保留 30 天）。 |
| 路由 | 沿用 `/api/v1` 版本前缀：`/api/v1/inbound/*`、`/api/v1/gateway/*`、`/api/v1/public/shares/*`，公开页面 `/s/:token`。 |

---

## 1. 目标与非目标

### 1.1 目标

1. 把 done-mail 的「入站 Webhook + Raw MIME 解析、自动化策略引擎（转发/Webhook/Telegram）、外链安全分享、系统日志 + FTS」与 tempmail 的「临时邮箱生命周期（随机/自定义/通配多级子域、TTL、续期、到期预警、过期回收）、OTP 提取、多域名池 + DNS/MX 巡检、LMTP/HTTP 双轨入站」整合进 NexusMail 单进程。
2. 严格遵守 NexusMail 分层：`domain → ports → service → repository/provider → transport/http`，显式 SQL migration，无 AutoMigrate。
3. 前端新增「TempMail Gateway」工作台，以视口 50% 水平中轴的 3D 翻页与主邮箱互切，视觉语言与现有 `app-stage` / 磨砂玻璃 / `rounded-panel` / `shadow-glass-high` / `pine·sage·coral·ink` 完全一致。
4. 不回归现有 IMAP 同步、发信状态机、搜索、实时性能基线（`docs/specs/architecture-plan.md` §6）。

### 1.2 非目标（明确舍弃）

| 舍弃项 | 来源 | 理由 |
| --- | --- | --- |
| 多租户：注册、每用户 API Key、管理员/普通用户、配额、账户统计、公告 | tempmail | NexusMail 是单用户自托管（architecture-plan §7），引入租户会污染全部鉴权与数据模型。 |
| Linux DO / GitHub OAuth 登录 | tempmail | 同上；NexusMail 登录只有 API Key → HttpOnly session。 |
| Resend 发信、`sent_mails` | done-mail | NexusMail 已有 SMTP outbox 状态机；重复建设。 |
| Cloudflare API 自动化（自动开 Email Routing / catch-all / Worker 绑定） | done-mail | 需要持有高权限 CF API Token，超出"网关"职责；改为 DNS 向导 + Worker 模板（附录 A），用户自行部署。 |
| Redis 限流、PgBouncer、Postgres、SSE | tempmail | 被 SQLite + 进程内限流 + 现有 WebSocket Hub 取代。 |
| 分享 IMAP 主邮箱邮件、策略作用于 IMAP 入站 | 融合扩展 | 隐私面与环路风险过大，见 §14 Q2/Q3，已拍板不做。 |

---

## 2. 参考资产盘点与落点映射

| 来源 | 能力 | 参考实现 | NexusMail 落点 | 处理方式 |
| --- | --- | --- | --- | --- |
| done-mail | CF Email Routing 入站 | `src/worker/index.ts` `email()` → `mail.ts handleIncomingEmail`（postal-mime 解析，信封收件人优先于 header To） | CF Worker 模板（附录 A）→ `POST /api/v1/inbound/webhook` → `service/tempmail/inbound.go` | 重写：Worker 只负责签名转发 raw，解析在 Go 侧复用 `internal/mail.Parse` |
| done-mail | 策略引擎 | `policies.ts` / `policy-match.ts` / `policy-actions.ts`（条件 from/fromDomain/subject/content/to/domain/hasAttachments，操作符 contains/equals/startsWith/endsWith，all/any，stopOnMatch，动作 forward/http/telegram） | `service/tempmail/policy_engine.go` + `provider/notify` | 移植语义 + 强化：新增 `regex`（RE2）、`has_otp` 字段；KV JSON → `mail_policies` 表 + revision 乐观锁 |
| done-mail | 防转发环 | `runForwardAction` 拒绝转发到当前收件域 | 策略引擎四层防环（§3 G3） | 强化 |
| done-mail | 外链分享 | `mail-share.ts`（mail/account 两类、TTL、regenerate、过期清理）、`share-page.ts`（独立 CSP、no-store、限流） | `service/tempmail/shares.go` + `/api/v1/public/shares/*` + `/s/:token` | 移植语义 + 强化：token 仅存 SHA-256 哈希、统一 404、公开端点只读 |
| done-mail | 系统日志 + FTS | `system_logs` + `system_logs_fts` | `temp_system_logs` + `temp_system_log_fts` | 移植 |
| tempmail | 临时邮箱生命周期 | `store/postgres.go` `CreateMailbox` / `ExtendMailbox`（单条 UPDATE 原子续期，最长存活上限）/ `DeleteExpiredMailboxes`（1 分钟清理） | `service/tempmail/service.go` + `cleaner.go` | 移植：续期 SQL 改写为 SQLite 等价原子语句；清理改为分批 + 事件 |
| tempmail | 单域名 vs 通配多级子域 | `NormalizeDomain`、`DomainMXLookupName`（`mx-check.…` 探测）、`supports_single/supports_wildcard` | `temp_domains.kind / supports_*` + `domain_verifier.go` | 移植 + 强化：探测名随机化避开负缓存 |
| tempmail | MX 巡检 | `main.go` 30s pending 轮询 + 6h active 复检，失配立即停用 | `domain_verifier.go` | 强化：区分入站模式（direct / cloudflare）、2 次连续失配才挂起、DNS 临时错误不计数、挂起可自动恢复 |
| tempmail | DNS 向导 | `frontend/src/utils/dns.js dnsRecordsFor` | `GET /api/v1/gateway/domains/:id/dns` + `DnsRecordsPanel` | 移植 |
| tempmail | LMTP 投递 | `postfix/mail-receiver-lmtpd.go` → `/internal/deliver(-batch)`（无鉴权，靠内网） | `POST /api/v1/inbound/deliver`（HMAC）+ 可选内嵌 LMTP（go-smtp LMTP 模式） | 重写：逐收件人结果语义保留，鉴权补齐 |
| tempmail | OTP | `frontend/src/utils/otp.js`（关键词 + 裸 4–8 位数字兜底） | `internal/mail/otp.go`（已存在，关键词锚定，拒绝裸数字） | 只吸收关键词与分段码，**不吸收裸数字兜底**（§3 G6.4） |
| tempmail | 到期提醒 | `composables/expiryReminder.js`（5/1 分钟阈值，同一 `expires_at` 只提醒一次） | `ExpiryBanner` + `useCountdown` | 移植 |

---

## 3. Grill-me：架构拷打与决策

每一问按「拷打 → 代码证据 → 备选 → 决策 → 依据 → 代价与缓解 → 验收」展开。

### G1 数据隔离与表结构边界

**拷打**：临时邮件直接并入 `messages` 行不行？独立表是否只是"看起来干净"？SQLite 单写者下，独立表真的能消除锁竞争吗？

**代码证据**：
- `messages.account_id NOT NULL REFERENCES accounts(id) ON DELETE CASCADE`，而 `accounts.provider` 有 CHECK 枚举；并入意味着伪造一个 account，或像 `000004` 那样**重建 `accounts` 表**（需 `-- nexusmail:foreign_keys=off`，风险已在 CLAUDE.md 详述）。
- `messages` 的 `dedupe_key / body_state / mailbox_messages(uid)` 全是 IMAP 概念；`ListMessages` 的 unread 缓存、`mark-read` 会经 `MessageLocations` 走 IMAP STORE —— 临时邮件混入会让"全部已读"对不存在的 IMAP 位置发命令。
- `idx_messages_feed` / `idx_messages_account_feed` 是 All Inboxes 热路径；`message_fts` 每次删除触发 `messages_fts_ad`。
- `store.go` 用**单个 `writeMu` 串行化全部写**，SQLite WAL 本身也只有一个写者。

**备选**：
| 方案 | 优点 | 致命问题 |
| --- | --- | --- |
| A. 并入 `messages` | 复用 feed/搜索 | 伪 account 或重建父表；IMAP 语义污染；TTL 高频删除放大主索引与主 FTS 的 B-tree/段合并抖动；All Inboxes 被临时邮件淹没 |
| B. 独立表 + 共享 FTS | 少一个虚表 | external-content FTS 只能绑一个 content 表，跨表需 contentless + 手工维护，删除路径复杂 |
| **C. 独立表 + 独立 FTS** | 语义、索引、FTS 段完全隔离；TTL 清理只抖动自己的小表 | 多一套 trigger 与查询代码 |

**决策**：C。表：`temp_domains`、`temp_mailboxes`、`temp_messages`、`temp_message_fts`、`mail_policies`、`public_shares`、`temp_system_logs`、`temp_system_log_fts`。

**依据**：
1. 语义隔离：临时邮件没有 UID/UIDVALIDITY/远端 flag，正文在入站时一次性就绪（无 `body_state` 状态机），落库后不可变（只有 `is_read`）。
2. 索引与 FTS 隔离：TTL 删除只命中 `temp_*` 的 B-tree 与 `temp_message_fts` 段，主 `message_fts` 不产生墓碑。
3. 与主表的唯一关系是 `temp_messages.raw_blob_id → blob_objects(id)`：复用内容寻址、SHA-256、磁盘布局与孤儿回收。
4. FTS5 用与 `000002` 相同的 `unicode61 remove_diacritics 2` + `prefix='2 1'`，从而直接复用 `ftsPrefix / quoteFTS / escapeLike` 的查询语义（3 字符以上走 FTS，1–2 字符 CJK 回退 LIKE）。

**代价与缓解（诚实面对锁问题）**：独立表**不能**消除写串行化 —— 所有写依旧经过 `writeMu` 与 SQLite 单写者。缓解手段是缩短临界区而非幻想并行：
- MIME 解析、HTML 清洗、OTP 识别、blob 写盘全部在 `writeMu` **之外**完成，事务内只做几条 INSERT/UPDATE（§6.3）。
- 清理器每批 ≤200 行一个事务，批间释放 `writeMu`，让 IMAP `BatchCreateOrUpdateMessages` 能插队（§6.4）。
- 入站解析并发用信号量限流（默认 8），避免 CPU 风暴拖慢写锁持有者。

**验收**：EXPLAIN QUERY PLAN 断言临时 feed 走 `idx_temp_messages_mailbox_feed`、过期扫描走 `idx_temp_mailboxes_expiry`；主 feed 计划不变（扩展 `explain_test.go`）；并发测试中 IMAP 批量写入与清理器交错无 `SQLITE_BUSY`（扩展 `concurrency_test.go`）。

### G2 入站投递双轨统一

**拷打**：Cloudflare Worker（HTTP、单收件人、可 `setReject`）与 Postfix/LMTP（多收件人、逐收件人状态码）语义不同，统一会不会削足适履？机器通道用什么鉴权？

**代码证据**：tempmail 的 `/internal/deliver` **无鉴权**、仅靠内网；done-mail 解析收件人时**信封 `message.to` 优先于 header To**（BCC、catch-all、转发场景 header 不可靠）。NexusMail 的 `authenticate()` 只有 `X-API-Key` 与 cookie session 两条通道，且 `X-API-Key` 是能读全部邮件的主钥。

**决策**：
1. **一个用例，三个适配器**：`tempmail.Inbound.Accept(ctx, Envelope{From, To []string, Ingress}, raw io.Reader) ([]RecipientResult, error)`。
   - `POST /api/v1/inbound/webhook`：CF Worker 专用，单收件人；404 → Worker 调 `setReject`。
   - `POST /api/v1/inbound/deliver`：通用/外部 LMTP 守护进程，最多 50 个收件人，返回逐收件人结果（250/550/451 语义）。
   - 可选 `internal/transport/lmtp`：go-smtp v0.24 的 LMTP 服务模式，`RCPT` 阶段即校验收件人，`LMTPData` 逐收件人回报；`NEXUSMAIL_LMTP_ADDR` 为空即关闭（默认关闭）。
2. **独立机器密钥**：`NEXUSMAIL_INBOUND_SECRET`（≥32 字符，支持 `_FILE`）。未配置时两个 HTTP 端点返回 `503 inbound_not_configured`（沿用 `translate_not_configured` 的“未配置即返回显式错误码”模式）。绝不让 CF Worker 持有主 API Key。
3. **签名覆盖信封**：`v1=HMAC-SHA256(secret, "v1\n{ts}\n{envelope_from}\n{envelope_to}\n{sha256hex(body)}")`，时间窗 ±300s，`hmac.Equal` 常量时间比较。把信封纳入签名，防止截获的请求被改投到另一个收件人。
4. **幂等代替重放缓存**：`UNIQUE(mailbox_id, dedupe_key)`，`dedupe_key = sha256(raw)`（即 blob 摘要）。时间窗内的重放与 MTA 超时重投都只会得到 `duplicate`。
5. 路由不放进 `protected` 组（无 cookie、无 CSRF），独立 `inboundAuth()` 中间件；body 用 `http.MaxBytesReader(NEXUSMAIL_INBOUND_MAX_BYTES+1)`，超限 413。

**依据**：协议差异只存在于传输层（单/多收件人、状态码映射），业务流程（解析 → 去重 → 落库 → 事件 → 策略）完全一致；HMAC 签名让外部 LMTP 守护进程也能脱离"信任内网"假设。

**代价与缓解**：Cloudflare Email Worker 对异常/非 2xx 的重试与退信语义需在 Phase 3 对照官方文档实测确认（§13 R8），Worker 模板只做 404→reject、其余 throw 的保守映射。

**验收**：签名正确/错误/过期/信封篡改/重放（得到 duplicate）/超限 413/未配置 503/未知收件人 404/多收件人部分成功的 handler 测试；LMTP 用 go-smtp 客户端 LMTP 模式做端到端测试。

### G3 自动化策略与外发安全

**拷打**：Telegram Bot Token、Webhook Secret 放哪？加密了就安全吗？日志会不会泄露？策略模板能被邮件内容操纵吗？转发会不会成为放大器或死循环？

**代码证据**：
- `cryptobox.Box`：AES-256-GCM、随机 nonce、版本化信封，已用于 `accounts.secret_ciphertext` 与 `oauth_clients.client_secret_ciphertext`；OAuth client 的 API 只回 `configured`，从不回密文 —— 这是现成的"只写不读"范式。
- done-mail `telegramRequest` 的 URL 是 `https://api.telegram.org/bot<TOKEN>/sendMessage`；Go 的 `http.Client.Do` 失败时返回 `*url.Error`，其 `Error()` **包含完整 URL** —— 直接 `err.Error()` 落日志就把 token 写进了 `temp_system_logs`。
- done-mail `runHttpAction` 对 **URL 本身做模板渲染**，邮件发件人可控的 `{{subject}}` 能改写请求路径/查询。
- done-mail 的 forward 依赖 CF `message.forward()`；NexusMail 没有这个运行时，只能经用户自己的 SMTP 账户外发。

**决策**：
1. **密钥密封**：`mail_policies.secrets_ciphertext = box.Seal(json{action_id: {bot_token, webhook_secret, header_secrets{}}})`。API 响应只给 `secret_configured: true/false`；PATCH 语义同 OAuth client：字段缺省=保留，显式空串=清除。主密钥不落库。
2. **错误脱敏**：所有出站 HTTP 错误经 `notify.redact(err)`：`errors.As(err, &urlErr)` 后只保留 `urlErr.Op + urlErr.Err`，丢弃 URL；Telegram 响应体 `description` 照常记录（不含 token）。专门的回归测试断言 token 不出现在日志与错误字符串中。
3. **模板只渲染值，不渲染目标**：URL 的 scheme/host/path 在保存时固定，模板变量只允许出现在 query 值、header 值与 body；渲染时按上下文转义（JSON → 字符串转义后 `json.Valid` 校验；Telegram HTML → `html.EscapeString`；form → URL 编码）。变量白名单：`from, from_name, to, mailbox, subject, snippet, otp, received_at, message_id, share_url`。
4. **防 SSRF**：Webhook 客户端使用自定义 `net.Dialer.Control`，在**连接时**检查解析出的 IP，拒绝 loopback/私网/link-local/ULA/元数据地址（同时防 DNS rebinding）；`NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS=true` 才放行（自托管 n8n 等局域网目标）。超时 1–15s（默认 8s，与 done-mail 一致），禁止跟随重定向到被拒地址。
5. **出站签名**：Webhook 可选 `sign=true`，附 `X-Nexus-Timestamp` 与 `X-Nexus-Signature: v1=HMAC(webhook_secret, ts + "\n" + body)`，接收方可验真。
6. **转发通道**：在 `service/send` 新增 `Forwarder` 能力（复用 worker 的凭据解析、OAuth、SMTP 客户端与结果分类），**不写 `drafts`、不触发远端 Drafts APPEND、不 APPEND Sent**；`unknown`（DATA 后断线）只记日志、绝不重试；临时失败最多重试 2 次（5s/30s）。原信以 `message/rfc822` 附件随附（`Compose` 已支持附件；raw ≤ 入站上限 ≤ `MaxOutboundBytes`）。
7. **四层防环**：
   - L1 目标黑名单：转发目标不得落在任何 `temp_domains` 上（保存时校验 + 执行时复核，域名可能后加）。
   - L2 自有标记：外发邮件加 `X-NexusMail-Loop: <instance_id>`（`instance_id = HMAC(master_key, "nexusmail-instance")` 前 16 hex，稳定且不新增配置）与 `Auto-Submitted: auto-forwarded`（RFC 3834）；`Compose` 增加受白名单约束的 `ExtraHeaders`。入站检测到自有 loop 标记 → 该邮件**跳过全部策略**并标记 `loop_detected`。
   - L3 尊重 `Auto-Submitted`：入站邮件 `Auto-Submitted` 存在且不为 `no` 时，只跳过 **forward** 动作；Telegram/Webhook 照常（很多验证码邮件自带 `auto-generated`，一刀切会让"验证码推 Telegram"失效）。
   - L4 速率上限：每策略 30 次/分钟、全局 120 次/分钟令牌桶，超额记 `rate_limited`。
   - 另：策略**只作用于 Gateway 入站**，不挂 IMAP ingest，从结构上切断 IMAP → 转发 → IMAP 的回路（§14 Q3）。
8. **异步执行**：动作绝不在 DB 事务内、也不阻塞入站 HTTP 响应。有界队列（256）+ 4 worker，挂在 `rootCtx`；队列满记 `dropped`。语义为**尽力而为、至多一次**（与 done-mail `waitUntil` 一致），持久化执行结果到日志；持久化任务队列列为后续增强。

**依据**：沿用宿主已经验证过的加密与"只写不读"范式，把新增攻击面（SSRF、模板注入、token 泄露、放大与环路）逐一落到可测试的机制上。

**代价与缓解**：cryptobox 无 AAD 绑定行 id，密文可在行间互换 —— 这需要 DB 写权限，届时攻击者已拥有一切，与 `accounts` 现状一致，接受。至多一次语义在进程崩溃时会丢动作，日志可见，接受。

**验收**：密钥不出现在任何 GET 响应；token 脱敏测试；SSRF 拒绝 `127.0.0.1`、`::1`、`169.254.169.254`、`10/8`、`fd00::/8` 与"解析到私网"的域名；模板转义表驱动测试；四层防环逐层测试；令牌桶测试；`-race`。

### G4 50% 中轴 3D 翻页的 DOM 与性能

**拷打**：要"上/下半叶以中轴为旋转中心翻转"，是不是必须把页面切成上下两半各自做动画？两个工作区是否都要常驻？翻完以后点击、滚动、键盘会不会穿透到背面？`position: fixed` 的弹窗、`backdrop-filter`、iframe 在 3D 变换下会出什么事？

**关键推演**：
- **分离式翻页（split-flap，日历/翻牌钟）需要四层**：新页上半（静止）、旧页下半（静止）、翻片（正面=旧页上半，背面=新页下半）。旧页同时以"翻片上半"和"静止下半"两个元素出现 → **同一棵 React 树必须渲染两份**：双 WebSocket 订阅、双份 effect、状态分叉。`cloneNode` 做静态替身则丢失滚动位置、表单值、iframe 内容，并对大列表造成克隆卡顿。**否决。**
- **整卡绕中轴翻转**：卡片 `transform-origin: 50% 50%` 绕 X 轴旋转时，上半叶向后下方、下半叶向前上方，二者天然以 Y=50% 为轴 —— 正是"上/下半叶以中轴为旋转中心"。正面与背面是两个绝对定位的 face，各自只渲染一次。**采纳。**

**决策（DOM 结构）**：

```text
.app-stage  (perspective: 1400px; perspective-origin: 50% 50%; overflow:hidden)  ← 不旋转，光晕 orb 留在舞台上
├── .flip-card  (transform-style: preserve-3d; 禁止 overflow/opacity/filter)       ← 唯一旋转体
│   ├── .flip-face.front  (absolute inset-0; backface-visibility:hidden)          ← <MailboxApp/>（常驻挂载，持有唯一 socket）
│   └── .flip-face.back   (absolute inset-0; backface-visibility:hidden; rotateX(180deg))
│                                                                                 ← <GatewayWorkspace/>（首次翻转时 React.lazy 挂载，之后保活）
└── <SpineDivider/>  (fixed top:50%; 不旋转; 细线 pointer-events:none, 仅手柄可交互)
```

**状态机**：

```mermaid
stateDiagram-v2
    [*] --> mail
    mail --> toGateway: 手柄按钮 / 双击控制条 / F
    toGateway --> gateway: animationend 或 760ms 兜底
    gateway --> toMail: 手柄按钮 / 双击控制条 / F
    toMail --> mail: animationend 或 760ms 兜底
    note right of toGateway: 翻转中再次触发一律忽略（无队列）
```

**各状态下的 DOM 属性（照此实现，测试照此断言）**：

| `data-state` | `.flip-card` | 正面（主邮箱） | 背面（Gateway） | 键盘 / 指针 |
| --- | --- | --- | --- | --- |
| `mail` | `transform: none` | 可见、可交互 | `inert` + `aria-hidden` + `visibility:hidden`（保留 `rotateX(180deg)`） | 主邮箱快捷键启用 |
| `to-gateway` | `flip-forward` 动画 + `will-change` + `pointer-events:none` | 可见、`inert` | 可见、`inert` | 全部快捷键与翻页触发忽略 |
| `gateway` | `transform: none` | `inert` + `aria-hidden` + `visibility:hidden` | `transform: none`、可见、可交互；焦点移到其 `<h1 tabIndex={-1}>` | Gateway 快捷键启用 |
| `to-mail` | `flip-back` 动画 + `will-change` + `pointer-events:none` | 可见、`inert` | 可见、`inert`（恢复 `rotateX(180deg)`） | 全部快捷键与翻页触发忽略 |

进入 `to-*` 时立即给离开的面加 `inert`（焦点随之释放）；到达静止态时才移除目标面的 `inert` 并移动焦点。

**决策（无损要点）**：
1. **零布局位移**：两个 face 都是 `position:absolute; inset:0`，翻转只改 `transform`（不触发 layout）；`html/body` 已 `overflow:hidden`，滚动条不会出现/消失；字体为本地栈，无 FOUT；装订线是覆盖层，不占布局。目标 CLS = 0（Playwright 用 `PerformanceObserver('layout-shift')` 断言）。
2. **静止态去 transform**：`data-state="mail"` 时卡片与正面 `transform: none`；`data-state="gateway"` 时卡片与背面也换成 `transform: none`（`rotateX(180)·rotateX(180)` = 单位矩阵，切换无视觉跳变）。这样静止时 `position: fixed` 的弹窗、toast、`backdrop-filter` 行为与今天**完全一致**，并让文字回到非合成层清晰渲染。
3. **命中测试与焦点隔离**：翻转期间 `.flip-card { pointer-events: none }`；静止后非活动面加 `inert` + `aria-hidden` + `visibility: hidden`。只靠 `backface-visibility` 不够 —— Safari 存在背面元素仍可点击的已知问题，`inert` 同时移出 Tab 序与无障碍树。静止后把焦点移到活动面的 `<h1 tabIndex={-1}>`，避免焦点滞留在 inert 子树。
4. **滚动穿透隔离**：各 pane 维持 `overscroll-behavior: contain`；非活动面 `visibility:hidden` 不接收 wheel/touch；手柄 `touch-action: manipulation`（关闭移动端双击缩放，双击才可用于翻页）。
5. **合成层管理**：`will-change: transform` 只在 `toGateway/toMail` 期间存在，`animationend` 后移除，释放 GPU 内存。翻转期间给 face 内的玻璃壳加 `.is-flipping` 覆盖：`backdrop-filter: none; background: rgba(255,255,255,.82)` —— 3D 变换中的大面积 backdrop-filter 是掉帧主因，替换色与 `bg-white/55 + blur` 视觉接近。
6. **preserve-3d 陷阱**：`.flip-card` 上任何 `overflow:hidden / opacity<1 / filter / backdrop-filter / clip-path` 都会强制扁平化，导致 `backface-visibility` 失效、背面镜像透出。这些属性只允许放在 face 及其子元素上（face 自身扁平化恰好是我们要的）。
7. **光影层**：每个 face 各有两层覆盖（`pointer-events:none`）：阴影层（`linear-gradient` 由轴线向远离观察者的半叶加深，opacity 关键帧 0 → .38@90° → 0）与高光带（白色渐变斜带 `translateY` 扫过）。只动画 `opacity/transform`，与卡片同时长同缓动。
8. **事件与快捷键**：`useKeyboard(enabled && activeFace === 'mail', …)`；Gateway 自有快捷键同理反向；`f` 键与现有守卫一致（忽略修饰键、`repeat`、输入框、contentEditable、任一弹窗打开）。弹窗状态由各面通过 `FlipChromeContext.setBlocking()` 上报：有弹窗时禁用翻页并隐藏装订线（装订线在卡片之外、层级高于 face 内弹窗，否则会横穿弹窗）。
9. **挂载策略**：主邮箱面永不卸载（`useRealtime` 的唯一 socket 在其中）；Gateway 面首次翻转时 `React.lazy` 加载（手柄 hover 时预取），之后保活但在非活动时暂停倒计时 ticker。初始包体积与首屏不受影响。
10. **减弱动效**：`prefers-reduced-motion: reduce` → 150ms 交叉淡入，无旋转；动画事件不触发时 760ms 兜底定时器完成状态切换。

**CSS 草案**（落在 `web/src/styles.css` 的 `@layer components`）：

```css
.flip-viewport { perspective: 1400px; perspective-origin: 50% 50%; }
.flip-card { position: absolute; inset: 0; transform-style: preserve-3d; }
.flip-face { position: absolute; inset: 0; backface-visibility: hidden; -webkit-backface-visibility: hidden; }
.flip-face--back { transform: rotateX(180deg); }

.flip-card[data-state="to-gateway"] { animation: flip-forward 720ms cubic-bezier(.2,.75,.25,1) both; will-change: transform; pointer-events: none; }
.flip-card[data-state="to-mail"]    { animation: flip-back    720ms cubic-bezier(.2,.75,.25,1) both; will-change: transform; pointer-events: none; }
.flip-card[data-state="gateway"], .flip-card[data-state="gateway"] .flip-face--back { transform: none; }

@keyframes flip-forward { 0% { transform: rotateX(0) } 50% { transform: rotateX(90deg) scale(.965) } 100% { transform: rotateX(180deg) } }
@keyframes flip-back    { 0% { transform: rotateX(180deg) } 50% { transform: rotateX(90deg) scale(.965) } 100% { transform: rotateX(0) } }

@media (prefers-reduced-motion: reduce) {
  .flip-card[data-state^="to-"] { animation: none; }
  .flip-face { transition: opacity 150ms ease; }
}
```

**装订线（SpineDivider）**：1px 发丝线 `bg-pine/10` + `inset 0 1px 0 rgba(255,255,255,.7)` 高光，`pointer-events:none`；中央手柄为磨砂胶囊（`menu-pop` 同款 `bg-white/85 backdrop-blur-xl shadow-glass-high rounded-full`），内含「翻转按钮（单击）」与「握把区（双击）」，hover 展开显示 `<kbd>F</kbd>` 提示与目标面名称；移动端手柄停靠右缘、≥44px 触控区；`aria-label="翻转到临时邮箱工作台"`、`aria-keyshortcuts="F"`，切换完成后经 `aria-live="polite"` 播报。

**验收**：Vitest 覆盖状态机、兜底定时器、`inert`/`aria-hidden` 切换、`f` 键守卫、弹窗阻断；Playwright 覆盖三种触发方式、非活动面不可点击/不可 Tab、无横向滚动、CLS=0、reduced-motion 下无旋转。

### G5 实时通信通道复用

**拷打**：新开一个 SSE/WS 给 Gateway 不是更解耦吗？复用 Hub 会不会让临时邮件事件触发主邮箱 feed 的无谓刷新？OTP 进入事件是否扩大泄露面？断线后 Gateway 如何补偿？

**代码证据**：
- `realtime.Hub.Publish` 广播给全部客户端，客户端缓冲 64，满则断开（`hub.go`）。
- `useRealtime` 维护**整个会话唯一的 socket**，并已提供模块级 `useRealtimeEvents` 订阅；但 `realtimeEvents` 白名单会丢弃未知类型，且**每个被接受的事件都会 `schedule()` 一次主 feed 刷新**；重连 resync 只回调给 `MailboxApp`。
- `NEW_EMAIL` 已携带 `otp_code`；websocket 已受 session 校验并由 `watchSession` 每 30s 复核。

**决策**：
1. 不新增通道。服务端新增事件：`TEMP_MAIL_RECEIVED {mailbox_id, message_id, address, sender, subject, otp_code?, received_at}`、`TEMP_MAILBOX_UPDATED {mailbox_id, change: created|extended|updated|deleted|expired, expires_at?}`、`TEMP_DOMAIN_UPDATED {domain_id, status, supports_single, supports_wildcard}`。全部**事务提交后**发布（AGENTS：提交后事件顺序）。
2. 前端：白名单加入 `TEMP_*`；**仅邮件类事件**（`NEW_EMAIL / MESSAGE_UPDATED / ACCOUNT_STATUS / OUTBOX_UPDATED / DRAFT_UPDATED`）触发 `schedule()`；新增模块级 `useRealtimeResync(cb)`，socket `onopen` 时同时通知 Gateway 重新拉取首屏（事件不持久化）。
3. 安全面：与现有 `NEW_EMAIL.otp_code` 同一信任边界（已认证 socket + 会话复核），不扩大；公开分享端点**不接触 Hub**。
4. 背压：catch-all 域名遭遇垃圾邮件风暴时事件突发可能撑满 64 缓冲 → 入站按收件域名做进程内速率限制（默认 600 封/分钟，超额 LMTP 451 / HTTP 429），从源头削峰。
5. `TEMP_MAIL_RECEIVED` 带 `otp_code` 时复用 `lib/notifications.ts` 的 `showOTPNotification`（遵守 `desktopNotifications` 偏好与 service worker 复制动作）。

**验收**：Hub 事件序列测试；前端测试断言 `TEMP_*` 不触发 `api.messages` 调用、`useRealtimeResync` 在重连时触发 Gateway 刷新；OpenAPI 事件枚举同步。

### G6 追加拷打（自查发现的隐患）

**G6.1 Blob 回收竞态与内容寻址共享（高危）**
- 证据：`UnreferencedDurableBlobs`（`drafts.go`）只检查 `draft_attachments / attachments / messages.raw_blob_id`。若不改，15 分钟一次的 `ReclaimOrphans` 会把**仍被 `temp_messages` 引用的 raw** 当孤儿删除。
- 证据：同一封邮件多收件人投递时 raw 字节相同 → 同一 SHA-256 → **共享同一个 blob 行**。因此清理器**绝不能**在删邮件时顺手删 blob，只能交给全局孤儿回收。
- 证据：回收是"先 SELECT 候选、再逐个 DELETE"，候选选出后若新入站邮件通过 `CreateBlob` 的去重命中同一行并引用它，就会被误删。
- 决策：① 孤儿查询追加 `NOT EXISTS (SELECT 1 FROM temp_messages t WHERE t.raw_blob_id = b.id)`；② `temp_messages.raw_blob_id` 用 `ON DELETE RESTRICT`（临时邮件没有远端可重取，raw 是唯一副本；IMAP 的 `messages.raw_blob_id` 用 SET NULL 是因为可重取）；③ 回收的行删除改为原子复核：`DELETE FROM blob_objects WHERE id=? AND NOT EXISTS(...全部引用...)`，影响行数为 0 则跳过删文件、继续下一条，而不是让 RESTRICT 报错中止整批。
- 已确认：`CreateBlob` 命中已有 `cache` 行时会提升为 `durable`，入站以 `durable` 写入即可避免被 LRU 淘汰。

**G6.2 外键子列必须有索引**：SQLite 删除父行时按子表外键列查找；缺索引则级联删除退化为全表扫描，清理器批删变成 O(N²)。`temp_messages.mailbox_id`（由 feed 索引前缀覆盖）、`temp_mailboxes.domain_id`、`public_shares.temp_message_id / temp_mailbox_id`、`temp_messages.raw_blob_id` 全部建索引。

**G6.3 公开端点必须只读**：done-mail 式"访问计数"会让每次公开访问都抢 `writeMu`，等于把写放大暴露给匿名流量。公开端点**不写任何行**；限流在内存中完成。

**G6.4 OTP 不移植裸数字兜底**：tempmail 在"正文出现关键词"时回退到任意 4–8 位数字；NexusMail 的 `otp.go` 明确记录"订单号、物流号、日期、金额都像验证码，复制错的数字比不显示更糟"。保留宿主原则，只补：`动态码 / 激活码 / code is / code: / PIN（全大写、词边界）`，以及 `123 456` / `123-456` 分段码归一化。既有 `otp_test.go` 全部保持通过。

**G6.5 Cloudflare 入站域名不能沿用 tempmail 的 MX 判定**：CF Email Routing 的 MX 指向 `*.mx.cloudflare.net` 而不是本机，tempmail 逻辑会把它们全部判失配并停用。`temp_domains.ingress IN ('direct','cloudflare')`：direct 校验 MX 指向 `NEXUSMAIL_GATEWAY_MX_HOST` 或解析到 `NEXUSMAIL_GATEWAY_SERVER_IPS`；cloudflare 只校验 MX 后缀为 `.mx.cloudflare.net`，投递链路以 `last_inbound_at`（最近一次成功入站）作为真实健康信号。

**G6.6 架构边界变更**：`architecture-plan.md` §7 写明"不含……规则"。策略引擎属于边界变更，主人本次需求即为显式授权；Phase 6 同步修订 §7（规则仅作用于 Gateway 入站）与项目结构图。

**G6.7 路由前缀**：需求原文为 `/api/inbound/*`、`/api/shares/:token`。宿主所有 REST 都在 `/api/v1` 下，`apiPath()`、`cacheHeaders()`（API 一律 `no-store`）与 SPA NoRoute 的 JSON 404 都依赖这一前缀。映射为 `/api/v1/inbound/*`、`/api/v1/public/shares/:token`（`public` 段让未鉴权面可被 grep 审计）。

**G6.8 倒计时时钟偏差**：列表响应附 `server_time`，前端以 `skew = server_time - Date.now()` 校正；所有环形/数字倒计时共享一个 1s ticker（`useSyncExternalStore`），非活动面与 `document.hidden` 时暂停。

**G6.9 公开分享的远程资源**：宿主清洗器 `blockRemoteImages` 会把远程 URL 保存在 data 属性中供"显式加载"阀门使用。公开页必须彻底不提供该阀门，并由响应头 CSP `img-src 'self' data:` 兜底，即使前端被篡改也无法加载追踪像素。

---

## 4. 总体架构

```mermaid
flowchart LR
    CF["Cloudflare Email Worker"] -->|"HMAC · message/rfc822"| WH["POST /api/v1/inbound/webhook"]
    MTA["Postfix / 外部 LMTP 守护进程"] -->|"HMAC · 多收件人"| DL["POST /api/v1/inbound/deliver"]
    MTA -.->|"可选 LMTP"| LM["内嵌 LMTP 监听"]

    subgraph Go["NexusMail 单进程"]
        WH --> IN["tempmail.Inbound.Accept"]
        DL --> IN
        LM --> IN
        IN --> PARSE["internal/mail: Parse · 清洗 · OTP · 附件元数据"]
        IN --> BLOB["storage: 内容寻址 blob (durable)"]
        IN --> REPO["sqlite: temp_* (writeMu)"]
        REPO -->|提交后| HUB["realtime.Hub"]
        REPO -->|提交后入队| PE["policy_engine (有界队列)"]
        PE --> NOTIFY["provider/notify: Webhook(防SSRF) · Telegram(脱敏)"]
        PE --> FWD["send.Forwarder → SMTP"]
        CLEAN["cleaner (60s)"] --> REPO
        DV["domain_verifier (30s / 6h)"] --> DNS["Resolver"]
        DV --> REPO
        MAINT["maintenance (15m): ReclaimOrphans"] --> BLOB
        API["/api/v1/gateway/* (session/API Key)"] --> SVC["tempmail services"]
        PUB["/api/v1/public/shares/* · /s/:token (只读·限流)"] --> SVC
    end

    UI["React: FlipWorkspace"] <-->|"WebSocket (唯一)"| HUB
    UI --> API
    VIEWER["匿名查看者"] --> PUB
```

入站时序（单收件人）：

```mermaid
sequenceDiagram
    participant W as CF Worker
    participant H as inbound handler
    participant S as Inbound.Accept
    participant B as BlobStore
    participant R as Repo (writeMu)
    participant E as Hub / PolicyQueue
    W->>H: POST raw + 信封 + 签名
    H->>H: MaxBytes · HMAC · 时间窗
    H->>S: Accept(envelope, raw)
    S->>R: LookupLiveMailboxes(无锁读)
    S->>B: Put(raw, durable) → sha256
    S->>S: Parse · 清洗 · OTP · 附件元数据（锁外）
    S->>R: 事务: 复核未过期 · INSERT … ON CONFLICT DO NOTHING · 更新 last_*
    R-->>S: created / duplicate
    S->>E: 提交后发布 TEMP_MAIL_RECEIVED · 入队策略
    H-->>W: 202 accepted / 200 duplicate / 404 recipient_unknown
```

---

## 5. 数据模型（migration 000006）

### 5.1 关系

```mermaid
erDiagram
    temp_domains ||--o{ temp_mailboxes : "domain_id (RESTRICT)"
    temp_mailboxes ||--o{ temp_messages : "mailbox_id (CASCADE)"
    blob_objects ||--o{ temp_messages : "raw_blob_id (RESTRICT)"
    temp_messages ||--o{ public_shares : "temp_message_id (CASCADE)"
    temp_mailboxes ||--o{ public_shares : "temp_mailbox_id (CASCADE)"
    temp_messages ||--|| temp_message_fts : "external content"
    temp_system_logs ||--|| temp_system_log_fts : "external content"
```

`mail_policies` 独立；转发动作引用的 `accounts.id` 存在 `actions_json` 中、执行时校验（账户删除后动作以 `account_missing` 失败并记日志），不建外键以免账户删除被策略阻塞。

### 5.2 `migrations/000006_tempmail_and_policies.up.sql` 草案

```sql
CREATE TABLE temp_domains (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    domain TEXT NOT NULL COLLATE NOCASE UNIQUE,          -- example.com 或 *.example.com
    base_domain TEXT NOT NULL COLLATE NOCASE,
    kind TEXT NOT NULL CHECK (kind IN ('exact', 'wildcard')),
    ingress TEXT NOT NULL DEFAULT 'direct' CHECK (ingress IN ('direct', 'cloudflare')),
    -- suspended 由巡检器写入、可自动恢复；disabled 只由用户写入、巡检器永不改动。
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'suspended', 'disabled')),
    supports_single INTEGER NOT NULL DEFAULT 0 CHECK (supports_single IN (0, 1)),
    supports_wildcard INTEGER NOT NULL DEFAULT 0 CHECK (supports_wildcard IN (0, 1)),
    catch_all INTEGER NOT NULL DEFAULT 0 CHECK (catch_all IN (0, 1)),
    mx_hosts_json TEXT NOT NULL DEFAULT '[]',
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    last_checked_at INTEGER,
    next_check_at INTEGER,
    last_inbound_at INTEGER,
    last_error TEXT,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_temp_domains_due ON temp_domains(status, next_check_at);

CREATE TABLE temp_mailboxes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    domain_id INTEGER NOT NULL,
    local_part TEXT NOT NULL COLLATE NOCASE,
    address TEXT NOT NULL COLLATE NOCASE UNIQUE,         -- 完整地址，入站精确匹配的热路径
    source TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'random', 'catch_all', 'api')),
    label TEXT NOT NULL DEFAULT '',
    expires_at INTEGER,                                  -- NULL = 长期邮箱（见 §14 Q1）
    extend_count INTEGER NOT NULL DEFAULT 0 CHECK (extend_count >= 0),
    last_message_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (domain_id) REFERENCES temp_domains(id) ON DELETE RESTRICT
);
CREATE INDEX idx_temp_mailboxes_expiry ON temp_mailboxes(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_temp_mailboxes_domain ON temp_mailboxes(domain_id);

CREATE TABLE temp_messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    mailbox_id INTEGER NOT NULL,
    dedupe_key BLOB NOT NULL,                            -- sha256(raw)，与 blob 摘要一致
    rfc_message_id TEXT,
    envelope_from TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL DEFAULT '',
    from_json TEXT NOT NULL DEFAULT '[]',
    recipients TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    snippet TEXT NOT NULL DEFAULT '',
    body_text TEXT NOT NULL DEFAULT '',
    body_html TEXT NOT NULL DEFAULT '',                  -- 服务端清洗后的 HTML
    otp_code TEXT,                                       -- 入站时计算：邮件不可变，列表行需要直接展示 otp-chip
    attachments_json TEXT NOT NULL DEFAULT '[]',         -- [{index, filename, content_type, size_bytes, content_id?}]
    has_attachments INTEGER NOT NULL DEFAULT 0 CHECK (has_attachments IN (0, 1)),
    raw_blob_id INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    ingress TEXT NOT NULL CHECK (ingress IN ('webhook', 'deliver', 'lmtp')),
    is_read INTEGER NOT NULL DEFAULT 0 CHECK (is_read IN (0, 1)),
    loop_detected INTEGER NOT NULL DEFAULT 0 CHECK (loop_detected IN (0, 1)),
    received_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (mailbox_id) REFERENCES temp_mailboxes(id) ON DELETE CASCADE,
    -- RESTRICT：临时邮件没有远端可重取，raw 是唯一副本（IMAP 的 messages.raw_blob_id 用 SET NULL 是因为可重取）。
    FOREIGN KEY (raw_blob_id) REFERENCES blob_objects(id) ON DELETE RESTRICT,
    UNIQUE (mailbox_id, dedupe_key)
);
CREATE INDEX idx_temp_messages_mailbox_feed ON temp_messages(mailbox_id, received_at DESC, id DESC);
CREATE INDEX idx_temp_messages_feed ON temp_messages(received_at DESC, id DESC);
CREATE INDEX idx_temp_messages_raw_blob ON temp_messages(raw_blob_id);

CREATE VIRTUAL TABLE temp_message_fts USING fts5(
    subject, sender, recipients, body_text,
    content='temp_messages', content_rowid='id',
    tokenize="unicode61 remove_diacritics 2", prefix='2 1'
);
CREATE TRIGGER temp_messages_fts_ai AFTER INSERT ON temp_messages BEGIN
    INSERT INTO temp_message_fts(rowid, subject, sender, recipients, body_text)
    VALUES (new.id, new.subject, new.sender, new.recipients, new.body_text);
END;
CREATE TRIGGER temp_messages_fts_ad AFTER DELETE ON temp_messages BEGIN
    INSERT INTO temp_message_fts(temp_message_fts, rowid, subject, sender, recipients, body_text)
    VALUES ('delete', old.id, old.subject, old.sender, old.recipients, old.body_text);
END;
CREATE TRIGGER temp_messages_fts_au AFTER UPDATE OF subject, sender, recipients, body_text ON temp_messages BEGIN
    INSERT INTO temp_message_fts(temp_message_fts, rowid, subject, sender, recipients, body_text)
    VALUES ('delete', old.id, old.subject, old.sender, old.recipients, old.body_text);
    INSERT INTO temp_message_fts(rowid, subject, sender, recipients, body_text)
    VALUES (new.id, new.subject, new.sender, new.recipients, new.body_text);
END;

CREATE TABLE mail_policies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    position INTEGER NOT NULL DEFAULT 0,
    condition_mode TEXT NOT NULL DEFAULT 'all' CHECK (condition_mode IN ('all', 'any')),
    conditions_json TEXT NOT NULL DEFAULT '[]',
    actions_json TEXT NOT NULL DEFAULT '[]',             -- 不含任何密钥
    secrets_ciphertext BLOB,                             -- cryptobox 密封的 {action_id: {...secrets}}
    stop_on_match INTEGER NOT NULL DEFAULT 0 CHECK (stop_on_match IN (0, 1)),
    revision INTEGER NOT NULL DEFAULT 1,
    last_run_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_mail_policies_order ON mail_policies(enabled, position, id);

CREATE TABLE public_shares (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK (kind IN ('temp_message', 'temp_mailbox')),
    token_hash BLOB NOT NULL UNIQUE,                     -- sha256(token)，明文 token 只在创建/重置时返回一次
    token_prefix TEXT NOT NULL,                          -- 前 6 位，供列表辨认
    temp_message_id INTEGER,
    temp_mailbox_id INTEGER,
    expires_at INTEGER,                                  -- NULL = 随目标存亡
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (temp_message_id) REFERENCES temp_messages(id) ON DELETE CASCADE,
    FOREIGN KEY (temp_mailbox_id) REFERENCES temp_mailboxes(id) ON DELETE CASCADE,
    CHECK ((kind = 'temp_message' AND temp_message_id IS NOT NULL AND temp_mailbox_id IS NULL)
        OR (kind = 'temp_mailbox' AND temp_mailbox_id IS NOT NULL AND temp_message_id IS NULL))
);
CREATE INDEX idx_public_shares_expiry ON public_shares(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_public_shares_message ON public_shares(temp_message_id);
CREATE INDEX idx_public_shares_mailbox ON public_shares(temp_mailbox_id);

CREATE TABLE temp_system_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    module TEXT NOT NULL CHECK (module IN ('inbound', 'mailbox', 'policy', 'domain', 'cleaner', 'share')),
    level TEXT NOT NULL CHECK (level IN ('info', 'warn', 'error')),
    action TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '',                      -- ok / failed / skipped / rate_limited / dropped …
    target TEXT NOT NULL DEFAULT '',                      -- 地址、域名、策略名；不含正文、OTP、附件名、密钥
    message TEXT NOT NULL DEFAULT '',
    ref_type TEXT,
    ref_id INTEGER,
    created_at INTEGER NOT NULL
);
CREATE INDEX idx_temp_system_logs_feed ON temp_system_logs(created_at DESC, id DESC);
CREATE INDEX idx_temp_system_logs_module ON temp_system_logs(module, created_at DESC, id DESC);

CREATE VIRTUAL TABLE temp_system_log_fts USING fts5(
    action, target, message,
    content='temp_system_logs', content_rowid='id',
    tokenize="unicode61 remove_diacritics 2", prefix='2 1'
);
CREATE TRIGGER temp_system_logs_fts_ai AFTER INSERT ON temp_system_logs BEGIN
    INSERT INTO temp_system_log_fts(rowid, action, target, message) VALUES (new.id, new.action, new.target, new.message);
END;
CREATE TRIGGER temp_system_logs_fts_ad AFTER DELETE ON temp_system_logs BEGIN
    INSERT INTO temp_system_log_fts(temp_system_log_fts, rowid, action, target, message)
    VALUES ('delete', old.id, old.action, old.target, old.message);
END;
```

### 5.3 `000006_tempmail_and_policies.down.sql`

按依赖逆序：先删 trigger，再删 FTS 虚表，再 `public_shares → temp_messages → temp_mailboxes → temp_domains`，最后 `mail_policies`、`temp_system_logs`。trigger 先删、子表先删，`DROP TABLE` 的隐式 `DELETE` 不会再级联到任何仍挂着 FTS trigger 的表，因此不会触发 CLAUDE.md 所述的“级联 + FTS trigger → database table is locked”，无需 `-- nexusmail:foreign_keys=off`。down 后被 temp 引用过的 blob 自然变为孤儿，由 `ReclaimOrphans` 回收。

### 5.4 生命周期状态

```mermaid
stateDiagram-v2
    state "临时邮箱" as MB {
        [*] --> live: 创建 (random/manual/catch_all/api)
        live --> live: 续期 +step（≤ created_at + max_lifetime）
        live --> expired: now ≥ expires_at
        live --> deleted: 用户销毁
        expired --> [*]: 清理器批删（级联消息·FTS·分享）
        deleted --> [*]
    }
```

```mermaid
stateDiagram-v2
    state "域名" as D {
        [*] --> pending: 添加
        pending --> active: MX 匹配（30s 轮询）
        active --> suspended: 连续 2 次失配（6h 复检）
        suspended --> active: 复检匹配
        pending --> disabled: 用户停用
        active --> disabled: 用户停用
        suspended --> disabled: 用户停用
        disabled --> pending: 用户启用
    }
```

DNS 临时错误（超时、SERVFAIL）不计入 `consecutive_failures`；NXDOMAIN 或 MX 指向他处才计数。

---

## 6. 后端设计

### 6.1 包与文件布局

| 路径 | 职责 |
| --- | --- |
| `internal/domain/gateway.go` | `TempDomain`、`TempMailbox`、`TempMessage`、`MailPolicy`、`PublicShare`、`GatewayLog` 及 `TableName()`；加入 `naming_audit_test.go` 的模型清单 |
| `internal/ports/gateway.go` | 按主题切片的窄接口（§6.2），不并入 `ports.Repository` 总和，避免所有 fake 被迫扩张 |
| `internal/repository/sqlite/gateway_mailboxes.go` / `gateway_messages.go` / `gateway_domains.go` / `policies.go` / `shares.go` / `gateway_logs.go` | 显式参数化 SQL；所有写持 `writeMu`；keyset 游标 `(received_at,id)` / `(created_at,id)` 复用 `encodeCursor` |
| `internal/repository/sqlite/drafts.go` | 修改 `UnreferencedDurableBlobs` + 原子复核删除（G6.1） |
| `internal/mail/otp.go` | 强化（G6.4） |
| `internal/mail/attachments.go` | `ListAttachments(raw)`、`OpenAttachment(raw, index)`，复用 `maxParsedMessageBytes / maxParsedMIMEDepth` 上限 |
| `internal/mail/composer.go` | `Outgoing.ExtraHeaders`（白名单：`X-NexusMail-Loop`、`Auto-Submitted`） |
| `internal/service/tempmail/service.go` | 邮箱创建（随机/自定义/通配多级子域）、列表、续期、销毁、标签；地址生成与校验 |
| `internal/service/tempmail/inbound.go` | `Accept` 管线（§6.3） |
| `internal/service/tempmail/cleaner.go` | 过期回收 worker（§6.4） |
| `internal/service/tempmail/domain_verifier.go` + `dns.go` | 巡检 worker 与 DNS 记录生成；`Resolver` 接口便于注入 fake |
| `internal/service/tempmail/policy_engine.go` + `policy_match.go` + `policy_template.go` | 匹配、模板、有界执行池、限流、防环 |
| `internal/service/tempmail/shares.go` / `logs.go` | 分享与日志用例 |
| `internal/provider/notify/webhook.go` / `telegram.go` / `safedial.go` / `redact.go` | 出站适配器（防 SSRF、签名、脱敏） |
| `internal/service/send/forward.go` | `Forwarder`：复用 worker 凭据与 SMTP，不触碰 drafts |
| `internal/transport/http/handlers_inbound.go` / `handlers_gateway.go` / `handlers_policy.go` / `handlers_share.go` / `handlers_public.go` | Gin handler；`server.go` 注册路由，`New` 新增一个 `GatewayDeps` 结构参数而不是继续堆叠位置参数 |
| `internal/transport/lmtp/server.go` | 可选内嵌 LMTP |
| `deploy/cloudflare/email-worker.js` | CF Email Worker 模板（附录 A） |

### 6.2 ports 接口草图

```go
type TempDomainRepo interface {
    CreateTempDomain(context.Context, *domain.TempDomain) error           // 冲突 → ports.Conflictf("domain_exists")
    ListTempDomains(context.Context) ([]domain.TempDomain, error)
    GetTempDomain(context.Context, int64) (domain.TempDomain, error)
    DueTempDomains(context.Context, int64 /*now*/, int /*limit*/) ([]domain.TempDomain, error)
    RecordTempDomainCheck(context.Context, int64, DomainCheckResult) error
    UpdateTempDomainSettings(context.Context, int64, TempDomainPatch) error
    DeleteTempDomain(context.Context, int64) error                        // RESTRICT → ports.Conflictf("domain_in_use")
}

type TempMailboxRepo interface {
    CreateTempMailbox(context.Context, *domain.TempMailbox) error         // UNIQUE → ports.Conflictf("address_taken")
    ListTempMailboxes(context.Context, int64 /*now*/) ([]TempMailboxSummary, error)
    GetTempMailbox(context.Context, int64) (domain.TempMailbox, error)
    LookupLiveTempMailboxes(context.Context, []string, int64) (map[string]domain.TempMailbox, error)
    ExtendTempMailbox(context.Context, int64, time.Duration, time.Duration, int64) (domain.TempMailbox, error)
    DeleteTempMailbox(context.Context, int64) error
    DeleteExpiredTempMailboxes(context.Context, int64, int) ([]int64, error)
}

type TempMessageRepo interface {
    IngestTempMessages(context.Context, []TempMessageInput) ([]TempIngestResult, error) // 单事务、事务内复核 expires_at
    ListTempMessages(context.Context, TempMessageFilter) (TempMessagePage, error)
    GetTempMessage(context.Context, int64) (domain.TempMessage, error)
    SetTempMessageRead(context.Context, int64, bool) error
    DeleteTempMessage(context.Context, int64) error
}

type MailPolicyRepo interface { /* CRUD + UpdateMailPolicy(ctx, *p, expectedRevision) → ErrConflict + Reorder */ }
type PublicShareRepo interface { /* Create · ListActive · GetByTokenHash(now) · UpdateExpiry · Rotate · Delete · DeleteExpired */ }
type GatewayLogRepo interface { /* Append · List(filter, FTS) · DeleteBefore */ }
```

续期的 SQLite 原子语句（对应 tempmail `ExtendMailbox` 的单条 UPDATE）：

```sql
UPDATE temp_mailboxes
SET expires_at = CASE WHEN :max_ms > 0 THEN MIN(expires_at + :step_ms, created_at + :max_ms)
                      ELSE expires_at + :step_ms END,
    extend_count = extend_count + 1, updated_at = :now
WHERE id = :id AND expires_at IS NOT NULL AND expires_at > :now
  AND (:max_ms <= 0 OR expires_at < created_at + :max_ms)
RETURNING *;
-- 0 行时再按 id 读一次：存在且 expires_at IS NULL → 409 mailbox_pinned；存在且未过期 → 409 extend_limit_reached；否则 404。
```

### 6.3 入站管线 `Inbound.Accept`

1. **规范化收件人**：小写、去尖括号、IDN → punycode、最多 50 个。
2. **解析邮箱**（无锁读）：`LookupLiveTempMailboxes`；未命中且所属域 `catch_all=1` 且状态非 `disabled` → 自动创建 `source='catch_all'`、默认 TTL 的邮箱（catch-all 永不自动创建长期邮箱）（地址唯一冲突视为已被并发创建，重读即可）。
3. **限流与并发**：按收件域名令牌桶（默认 600/分钟）；全局解析信号量（默认 8，等待受请求 ctx 约束）。
4. **写 blob**：`BlobStore.Put(raw, "durable")` → `sha256` 即 `dedupe_key`；多收件人共享同一 blob。
5. **锁外计算**：`mail.Parse`（已有体积/深度上限）→ 清洗后的 HTML（远程资源默认阻断）→ `DetectOTP` → `ListAttachments` → snippet；检测 `X-NexusMail-Loop` 与 `Auto-Submitted`。
6. **单事务落库**（`writeMu`）：事务内复核 `expires_at IS NULL OR expires_at > now`；`INSERT … ON CONFLICT(mailbox_id, dedupe_key) DO NOTHING`；更新 `temp_mailboxes.last_message_at`、`temp_domains.last_inbound_at`；追加一条 `inbound` 日志（只含地址与 message id）。
7. **提交后**：逐条发布 `TEMP_MAIL_RECEIVED`；非 `loop_detected` 的新邮件入队策略评估（非阻塞，满则记 `dropped`）。
8. **结果**：`delivered | duplicate | unknown | rejected(reason)`，传输层分别映射为 HTTP 状态或 LMTP 回复码。

### 6.4 清理器 `cleaner.go`

- 周期 60s（与 tempmail 一致），挂 `rootCtx`，测试可注入间隔。
- 每 tick：① 过期邮箱 `DeleteExpiredTempMailboxes(now, 200)` 循环至空或达 10 批，批间释放 `writeMu`；每个删除的 id 发布 `TEMP_MAILBOX_UPDATED{change:'expired'}`。② 过期分享 `DELETE … WHERE expires_at <= now`。③ 长期邮箱的消息按 `NEXUSMAIL_TEMPMAIL_RETENTION`（默认 30 天）分批删除。④ 日志保留 7 天。⑤ 每 24h 对两个 FTS 表执行一次 `'optimize'`（表小、成本低，清除删除墓碑）。
- **不直接删除 blob**（G6.1），raw 由 `maintenance` 的 `ReclaimOrphans` 在 `orphanGrace`（1h）之后回收；磁盘占用上界 ≈ 入站速率 ×（TTL + 1h + 15min）。
- 退出路径：`ctx.Done()` 立即返回；测试断言无 goroutine 泄漏。

### 6.5 域名巡检 `domain_verifier.go`

- pending：每 30s ±5s 抖动；active/suspended：每 6h ±10min 抖动；`POST …/check` 手动触发（每域名 10s 内最多一次）。
- 并发 4，单次查询超时 5s；可选 `NEXUSMAIL_DNS_RESOLVER`（如 `1.1.1.1:53`）绕开容器内缓存/分裂 DNS。
- direct：MX 主机等于 `NEXUSMAIL_GATEWAY_MX_HOST`，或其 A/AAAA 落在 `NEXUSMAIL_GATEWAY_SERVER_IPS`；cloudflare：MX 后缀 `.mx.cloudflare.net`。
- 通配能力：查询 `mx-<rand8>.<rand8>.<base>`（随机标签避开负缓存与固定探测名被特殊配置）。
- 状态迁移见 §5.4；每次迁移发布 `TEMP_DOMAIN_UPDATED` 并记 `domain` 日志。
- DNS 记录生成：direct → `MX @ → mx_host (10)`，通配加 `MX *`；未配置 mx_host 时加 `A/AAAA mail.<base>`；SPF 仅作为"同时需要发信时"的可选项。cloudflare → 开启 Email Routing、catch-all 指向 Worker、部署附录 A 模板（含本实例 webhook URL 与 secret 绑定名）。

### 6.6 策略引擎 `policy_engine.go`

- 条件字段：`from, from_domain, to, domain, subject, content, has_attachments, has_otp`；操作符：`contains, equals, starts_with, ends_with, regex`（大小写不敏感；regex 用 RE2，保存时编译校验、长度 ≤512、编译结果缓存）；`content` 只取前 64 KiB。
- 上限（沿用 done-mail）：策略 50、条件 20/策略、动作 10/策略、模板 20000 字符、Telegram 消息 3900 字符。
- 求值顺序：`enabled` 且有动作的策略按 `position, id` 升序；命中后执行动作，`stop_on_match` 则停止。
- 动作：
  - `webhook`：`{url, method: GET|POST, headers[{key,value,secret}], body_type: none|json|form|text, body, timeout_ms, sign}`。
  - `telegram`：`{chat_ids[], message(HTML 模板), include_share_link}` + 密封 `bot_token`。
  - `forward`：`{account_id, to[], mode: attach_original|inline_text}`。
- `share_url` 变量惰性创建（引用到才创建，同一封邮件只建一次，默认 24h，且随邮箱级联消亡）。
- `POST /gateway/policies/:id/test {message_id}`：dry-run，返回逐条件 `{field, operator, value, actual, matched}`（对应 done-mail `conditionResults`），默认不执行动作。
- 每个动作结果写一条 `policy` 日志：`status, http_status?, policy id, message id`，不含 payload。

### 6.7 分享 `shares.go`

- token：32 字节 `crypto/rand` → base64url（256 bit）；只存 `sha256(token)`（与 `web_sessions.token_hash` 一致），创建/重置时返回一次完整 URL，列表只显示 `token_prefix`。
- TTL 预设：1h / 24h / 7d / 随目标（NULL）；任何情况下不超过目标存亡（外键级联保证）。
- 公开读取：`GetByTokenHash(now)` 只读；邮箱分享暴露该邮箱的消息列表与详情（不含 raw），附件下载校验"消息属于被分享邮箱"；无效/过期/不存在统一 404 `not_found`。
- 限流：公开端点按 IP 60 次/分钟（复用 `allowAttempt`，新桶前缀 `share:`）。
- 响应头（`/s/*` 页面与 `/api/v1/public/*`）：`Cache-Control: no-store`、`X-Robots-Tag: noindex, nofollow`、`Referrer-Policy: no-referrer`，页面 CSP 收紧为 `default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'`。
- 落点：在 `securityHeaders()` 中按路径前缀（`/s/`、`/api/v1/public/`）选择 CSP 与附加头，不要在 NoRoute 里再写一次（会产生重复 header）。`web/public/sw.js` 没有 `fetch` 监听，不会拦截 `/s/` 导航，service worker 无需改动。
- token 出现在 URL 路径中不可避免：应用日志只记录路由模板（`c.FullPath()`），部署文档需提醒反向代理的访问日志同样敏感。

### 6.8 日志 `logs.go`

`GET /gateway/logs?module&level&query&cursor&limit`：`query` 走 `temp_system_log_fts`（复用短词 LIKE 回退）；只记录 id、地址、域名、策略名、状态与错误类别，**严禁**正文、OTP、附件名、token（AGENTS 日志约束）。

### 6.9 配置项（`internal/config`）

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `NEXUSMAIL_INBOUND_SECRET`（+`_FILE`） | 空 | ≥32 字符；空则入站 HTTP 端点 503 |
| `NEXUSMAIL_INBOUND_MAX_BYTES` | `10485760` | 单封 raw 上限，必须 ≤ `NEXUSMAIL_MAX_OUTBOUND_BYTES`（保证可原样转发） |
| `NEXUSMAIL_GATEWAY_MX_HOST` | 空 | direct 模式 MX 目标主机名 |
| `NEXUSMAIL_GATEWAY_SERVER_IPS` | 空 | 逗号分隔 IPv4/IPv6，direct 校验与 DNS 向导使用 |
| `NEXUSMAIL_TEMPMAIL_DEFAULT_TTL` | `30m` | 新邮箱有效期 |
| `NEXUSMAIL_TEMPMAIL_EXTEND_STEP` | `30m` | 每次续期 |
| `NEXUSMAIL_TEMPMAIL_MAX_LIFETIME` | `24h` | 单邮箱最长存活，`0` 不限 |
| `NEXUSMAIL_TEMPMAIL_RETENTION` | `720h` | 长期邮箱的消息保留期 |
| `NEXUSMAIL_LMTP_ADDR` | 空 | 如 `127.0.0.1:2424` 或 `unix:/data/lmtp.sock`；空=关闭；非回环地址启动时告警（LMTP 无鉴权） |
| `NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS` | `false` | 允许 Webhook 指向私网 |
| `NEXUSMAIL_DNS_RESOLVER` | 空 | 巡检专用 DNS 服务器 |

### 6.10 `main.go` 装配

顺序：现有装配 → `tempmail` services（repo、blobStore、hub、box、cfg、`send.Forwarder`）→ 启动 cleaner、verifier、policy pool（与 `sender` / `maintenance` 同属 `workerCtx` 的 `WaitGroup`，在 `repo.Close` 之前 join）→ 可选 LMTP 监听（随 `rootCtx` 关闭、`Shutdown` 等待在途会话）→ `httptransport.New(..., GatewayDeps{...})`。

---

## 7. API 契约

### 7.1 路由总表

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| POST | `/api/v1/inbound/webhook` | HMAC | CF Worker 入站（单收件人） |
| POST | `/api/v1/inbound/deliver` | HMAC | 通用/外部 LMTP 守护进程入站（≤50 收件人，逐收件人结果） |
| GET | `/api/v1/gateway/config` | session/API Key | mx_host、server_ips、入站是否配置、LMTP 是否开启、TTL 默认值、webhook URL |
| GET / POST | `/api/v1/gateway/mailboxes` | 同上 | 列表（含 `server_time`、每箱 `message_count/unread_count/latest_otp`）/ 创建 `{domain_id?, local_part?, mode: single|wildcard, subdomain?, ttl_minutes?, pinned?, label?}` |
| GET / PATCH / DELETE | `/api/v1/gateway/mailboxes/:id` | 同上 | 详情 / `{label?, pinned?}`：`pinned:true` 置 `expires_at=NULL`，`pinned:false` 置 `expires_at=now+默认 TTL`（`created_at` 不变，超过最长存活后不能再续期）/ 销毁 |
| POST | `/api/v1/gateway/mailboxes/:id/extend` | 同上 | `{minutes?}`（1 ≤ minutes ≤ 续期步长，缺省取步长）；触顶 409 `extend_limit_reached`；长期邮箱 409 `mailbox_pinned` |
| GET | `/api/v1/gateway/messages` | 同上 | `mailbox_id?, query?, cursor?, limit?`（keyset） |
| GET / PATCH / DELETE | `/api/v1/gateway/messages/:id` | 同上 | 详情（清洗 HTML、`otp_code`、附件元数据）/ `{is_read}` / 删除 |
| GET | `/api/v1/gateway/messages/:id/raw` | 同上 | 下载 `.eml`（`Content-Disposition: attachment`、`nosniff`） |
| GET | `/api/v1/gateway/messages/:id/attachments/:index` | 同上 | 按需从 raw 抽取 |
| GET / POST | `/api/v1/gateway/domains` | 同上 | 列表 / 添加 `{domain, ingress, catch_all}` → 201 + `dns_records` |
| PATCH / DELETE | `/api/v1/gateway/domains/:id` | 同上 | `{status: active|disabled, catch_all}` / 删除（有邮箱 409） |
| POST | `/api/v1/gateway/domains/:id/check` | 同上 | 立即巡检 |
| GET | `/api/v1/gateway/domains/:id/dns` | 同上 | DNS 记录与 CF Worker 片段 |
| GET / POST | `/api/v1/gateway/policies` | 同上 | 列表 / 创建 |
| GET / PATCH / DELETE | `/api/v1/gateway/policies/:id` | 同上 | PATCH 需 `If-Match: <revision>`，冲突 409 |
| POST | `/api/v1/gateway/policies/reorder` | 同上 | `{ids: []}` |
| POST | `/api/v1/gateway/policies/:id/test` | 同上 | dry-run 条件求值 |
| GET / POST | `/api/v1/gateway/shares` | 同上 | 列表 / 创建 `{kind, target_id, ttl_hours?}` → 201（URL 只返回一次） |
| PATCH / DELETE | `/api/v1/gateway/shares/:id` | 同上 | 改有效期 / 撤销 |
| POST | `/api/v1/gateway/shares/:id/rotate` | 同上 | 重置 token |
| GET | `/api/v1/gateway/logs` | 同上 | 过滤 + FTS |
| GET | `/api/v1/public/shares/:token` | 无（限流） | 分享元数据（邮箱地址+过期 / 单封详情） |
| GET | `/api/v1/public/shares/:token/messages` | 无（限流） | 邮箱分享的消息列表 |
| GET | `/api/v1/public/shares/:token/messages/:id` | 无（限流） | 消息详情 |
| GET | `/api/v1/public/shares/:token/messages/:id/attachments/:index` | 无（限流） | 附件 |
| GET | `/s/:token` | 无 | SPA 公开入口（收紧 CSP、noindex） |

### 7.2 入站签名协议

| Header | 含义 |
| --- | --- |
| `Content-Type` | `message/rfc822` |
| `X-Nexus-Timestamp` | Unix 秒，±300s |
| `X-Nexus-Envelope-From` | `encodeURIComponent` 后的信封发件人 |
| `X-Nexus-Envelope-To` | webhook：单个编码地址；deliver：逗号分隔的编码地址 |
| `X-Nexus-Signature` | `v1=` + hex(HMAC-SHA256(secret, `"v1\n" + ts + "\n" + from_hdr + "\n" + to_hdr + "\n" + hex(sha256(body))`)) |

签名基于**发送的原始 header 值**（编码后），服务端先验签再解码。

响应：webhook → `202 {status:"accepted", message_id}` / `200 {status:"duplicate"}` / `404 recipient_unknown`；deliver → `200 {results:[{recipient, status, code, message_id?}]}`。

### 7.3 新增错误码

`inbound_not_configured`(503)、`signature_invalid`(401)、`signature_expired`(401)、`payload_too_large`(413)、`recipient_unknown`(404)、`address_invalid`(400)、`address_reserved`(400)、`address_taken`(409)、`domain_exists`(409)、`domain_inactive`(409)、`domain_in_use`(409)、`extend_limit_reached`(409)、`mailbox_pinned`(409)、`policy_invalid`(400)、`revision_conflict`(409，沿用现有冲突映射)、`rate_limited`(429，沿用)。全部遵循 `{"error":{"code","message","request_id","details"}}`。

### 7.4 实时事件

OpenAPI 事件枚举追加 `TEMP_MAIL_RECEIVED`、`TEMP_MAILBOX_UPDATED`、`TEMP_DOMAIN_UPDATED`，载荷见 G5。仍不持久化、带单调 `sequence` 与 UTC 毫秒 `occurred_at`。

---

## 8. 前端设计

### 8.1 目录与组件

遵循"无 router、无状态库、扩展现有结构"：

```text
web/src/
├── App.tsx                         # 已认证分支改为 <FlipWorkspace front={<MailboxApp/>} back={<GatewayWorkspace/>}/>
├── main.tsx                        # 沿用 relayOAuthResultToOpener 的早分流：/s/:token → lazy <PublicShareApp/>（不挂载 App、不注册 SW、不连 socket）
├── PublicShareApp.tsx
├── components/
│   ├── flip/FlipWorkspace.tsx      # 舞台 + 卡片 + 状态机 + FlipChromeContext
│   ├── flip/SpineDivider.tsx
│   ├── OtpChip.tsx                 # 从 MessageDetail 的验证码按钮抽出，主邮箱与 Gateway 共用
│   └── gateway/
│       ├── GatewayWorkspace.tsx    # 三栏布局（与主邮箱同构）+ 分段导航：邮箱 / 域名 / 策略 / 日志
│       ├── TempMailboxCard.tsx     # 地址复制、TtlRing、+30m、销毁、分享
│       ├── TtlRing.tsx             # SVG 环形 + 数字倒计时
│       ├── ExpiryBanner.tsx        # <5min 横幅 + 5/1 分钟一次性提醒
│       ├── CreateMailboxDialog.tsx # 随机 / 自定义前缀 / 单域名·通配多级子域 / TTL
│       ├── TempMessageList.tsx     # 行内 otp-chip
│       ├── TempMessageReader.tsx   # sandbox iframe（复用 lib/messagehtml.ts）
│       ├── DomainPoolPanel.tsx     # 健康徽标（Single/Wildcard MX、ingress、last_inbound_at）
│       ├── AddDomainDialog.tsx     # DNS 向导 + 一键复制记录 + CF Worker 片段
│       ├── PolicyEditor.tsx        # 条件构建器 + 动作编辑器 + dry-run
│       ├── ShareDialog.tsx         # TTL 预设，URL 仅显示一次
│       └── GatewayLogs.tsx
├── hooks/
│   ├── useFlip.ts                  # 状态机、兜底定时器、F 键
│   ├── useCountdown.ts             # 共享 1s ticker（useSyncExternalStore）+ skew
│   └── useRealtime.ts              # 白名单扩展、邮件类事件才 schedule、useRealtimeResync
├── lib/api.ts / types.ts           # 契约同步（AGENTS 要求同改）
└── styles.css                      # .flip-* / .spine-* / .otp-chip
```

### 8.2 Gateway 工作台视觉与交互

- 外壳与主邮箱同构：背面 face 内同样是 `md:rounded-shell md:border-white/60 md:shadow-stage lg:bg-white/55 lg:backdrop-blur-2xl` 玻璃壳，内部三栏 `pane-light` / 阅读区 `lg:rounded-panel lg:shadow-glass-high`；强调色 pine，次级 sage，警示 coral，文字 ink。
- 左栏：当前邮箱卡片（大号地址 + 复制、TtlRing：剩余/默认 TTL，<5min 环转 coral；长期邮箱显示满环 + ∞ 并隐藏续期按钮）、其余邮箱列表、「新建」与「随机一键新建」。
- 中栏：邮件流，行内 `otp-chip`（`font-mono tracking-[.18em] text-pine bg-sage/60 rounded-card`，点击复制 + toast `已复制验证码 …`，复制失败回显验证码）。
- 右栏：阅读区 sandbox iframe（与 `MessageDetail` 同一 `sandbox="allow-popups allow-popups-to-escape-sandbox"`、`referrerPolicy="no-referrer"`），远程图片默认阻断，单封手动放行（复用宿主阀门）；工具条：分享、下载 .eml、删除。
- 域名 / 策略 / 日志：替换中右两栏的面板视图；移动端沿用 `pane` 切换模式。
- 策略编辑器：条件行 `[字段][操作符][值]` + all/any 切换；动作卡片按类型渲染表单；密钥输入框永不回填，占位"已配置，留空保持不变"；「测试」选择一封临时邮件展示逐条件命中结果。
- 状态覆盖：loading 骨架、empty（引导添加域名 → 新建邮箱）、error 横幅、入站未配置提示（`gateway/config.inbound_configured=false`）、断线（沿用 socket 重连 + resync）、未登录（沿用 `onSessionInvalidated`）。

### 8.3 公开分享页

`/s/:token` 由 `main.tsx` 路径分流到独立 lazy chunk；只调用 `/api/v1/public/*`；不初始化 service worker、不连 websocket、不读写 CSRF；与主应用同一视觉语言的只读卡片；过期/无效统一显示"链接不存在或已过期"。

---

## 9. 安全清单

- [ ] 入站：独立 secret、HMAC 覆盖信封与 body 摘要、±300s、常量时间比较、MaxBytes、幂等去重、按域名限流。
- [ ] LMTP：默认关闭；非回环绑定告警；RCPT 阶段拒绝未知收件人。
- [ ] 策略：密钥密封、只写不读、错误脱敏、模板按上下文转义且不渲染 URL 目标、防 SSRF 拨号器、出站签名、四层防环、令牌桶、动作异步且不在事务内。
- [ ] 分享：256-bit token、仅存哈希、统一 404、公开端点只读、IP 限流、noindex、no-store、收紧 CSP、附件归属校验。
- [ ] HTML：服务端清洗 + sandbox iframe，公开页禁止远程资源。
- [ ] 日志：不含正文、OTP、附件名、token、API key。
- [ ] Blob：孤儿查询纳入 `temp_messages`、RESTRICT、原子复核删除。
- [ ] 现有 cookie/CSRF/Origin 校验对 `gateway/*` 生效（受保护组），对 `inbound/*` 与 `public/*` 不适用且不受影响。

---

## 10. 测试策略

| 层 | 新增/扩展测试 |
| --- | --- |
| migration | `TestEveryShippedMigrationParses` 自动校验新文件名可解析且版本不冲突；up/down 往返复用 `providerrebuild_test.go` 的 `revert(t, store, 6)`（revert 后重开应重新应用 up）；`TestReopeningAppliesNothingTwice` 覆盖重开不重复应用；`PRAGMA foreign_key_check` 干净 |
| repository | FTS `integrity-check`（插入/删除/级联后）；CHECK 与唯一约束（含 NOCASE）；级联删除到 shares；续期 SQL 边界；keyset 分页；EXPLAIN 计划；`writeMu` 并发写无 `SQLITE_BUSY`；孤儿 blob 在被引用时不被回收（含竞态模拟） |
| mail | OTP 表驱动（tempmail 用例 + 分段码 + 误报负例：订单号/日期/金额）；附件抽取（嵌套、深度上限、编码）；`ExtraHeaders` 白名单 |
| service | 地址生成/校验/保留名；inbound（去重、未知收件人、过期竞态、catch-all、多收件人共享 blob、loop 标记、OTP 落库、提交后事件）；cleaner（分批、事件、退出）；verifier（fake resolver 全状态迁移、临时错误不计数、CF 模式、通配探测）；策略（匹配、模板转义、限流、防环、dry-run）；分享（熵、哈希、过期、级联） |
| provider/notify | SSRF 拒绝矩阵（含解析到私网）；Telegram token 脱敏；Webhook 签名与超时 |
| transport | 入站签名矩阵；`gateway/*` 鉴权与 CSRF；`public/*` 无鉴权、限流、头部；`/s/*` CSP；`no-store`；OpenAPI 路由一致性；LMTP 端到端 |
| 前端 Vitest | 翻页状态机/兜底/inert/F 键守卫/弹窗阻断；realtime 过滤与 resync；倒计时 skew 与阈值一次性；OtpChip；策略编辑器密钥不回填；ShareDialog URL 仅一次；既有测试全绿 |
| Playwright | `flip.spec.ts`、`gateway.spec.ts`、`share.spec.ts`（route mock，不连真实邮箱） |
| 竞态 | `go test -tags sqlite_fts5 -race ./...`（Hub、cleaner、policy pool、inbound 并发） |

---

## 11. Trellis 阶段计划

> 规则：每个阶段 = 规格（本节工单）→ 最小改动实现 → 自动化 + 冒烟验证。**门禁命令全部以本阶段最新输出为准，未通过不进入下一阶段。**
>
> 状态取值：`待办` / `进行中（代理名）` / `待验收` / `完成` / `阻塞（见 §16 #n）`。执行代理只改「状态」列。

### 11.0 依赖、并行轨道与文件所有权

```mermaid
flowchart LR
    P0["P0 规格"] --> P1["P1 数据库与领域层"] --> P2["P2 核心服务与入站"] --> P3["P3 传输层与契约"] --> P4["P4 自动化"]
    P0 --> P5A["P5A 翻页系统"]
    P3 -. "P3-T4 契约冻结" .-> P5B["P5B Gateway 工作台"]
    P4 --> P6["P6 端到端与构建"]
    P5A --> P5B --> P6
```

推荐不超过 3 个执行代理并行：

| 轨道 | 范围 | 开工条件 | 说明 |
| --- | --- | --- | --- |
| A · 后端 | P0-T2 → P1 → P2 → P3 → P4 | 立即 | 单代理串行：`store.go`、`main.go`、`server.go` 被多个阶段共享，拆给多个代理只会互相冲突 |
| B · 前端翻页 | P5A | 立即 | 不依赖后端；事件名已在 G5 冻结 |
| C · 前端工作台 | P5B | P3-T4 合入后 | 先用 Vitest fake / Playwright route mock 对接 OpenAPI，P4 合入后联调 |
| 收尾 | P6 | A、B、C 全部完成 | 单代理 |

文件所有权（同一文件同一时间只属于一个轨道；跨轨道修改先在 §16 申请）：

| 文件 / 目录 | 所有者 |
| --- | --- |
| `migrations/000006_tempmail_and_policies.*` | A（P1-T1） |
| `internal/domain/gateway.go`、`internal/ports/gateway.go` | A（P1） |
| `internal/repository/sqlite/**`、`internal/storage/**` | A |
| `internal/mail/**` | A（P2） |
| `internal/service/tempmail/**`、`internal/service/send/forward.go`、`internal/provider/notify/**` | A |
| `internal/config/**`、`cmd/server/**` | A |
| `internal/transport/**`、`deploy/cloudflare/**` | A |
| `api/openapi.yaml` | A（P3-T4 冻结；之后的变更须先经 §16 获批并通知轨道 C） |
| `web/src/App.tsx`、`web/src/components/flip/**`、`web/src/hooks/useFlip.ts`、`web/src/hooks/useKeyboard.ts`、`web/src/hooks/useRealtime.ts` | B |
| `web/src/components/gateway/**`（占位文件见下）、`web/src/components/OtpChip.tsx`、`web/src/components/MessageDetail.tsx`（仅限抽出 OtpChip）、`web/src/hooks/useCountdown.ts`、`web/src/lib/api.ts`、`web/src/types.ts`、`web/src/PublicShareApp.tsx`、`web/src/main.tsx` | C |
| `web/src/styles.css` | B 只追加 `.flip-*` / `.spine-*`，C 只追加 `.otp-chip` / `.gateway-*`，各自放在文件末尾自己的注释块内 |
| `web/e2e/flip.spec.ts` | B |
| `web/e2e/gateway.spec.ts`、`web/e2e/share.spec.ts` | C（P6 负责全量运行与补洞） |
| `README.md`、`.env.example`、`docker-compose.yml`、`docs/specs/architecture-plan.md`、`CLAUDE.md` | P6-T3 |
| `docs/specs/tempmail-gateway-fusion.md` | 维护者（执行代理仅改状态列与 §16） |

轨道 B ↔ C 接口契约（B 提供、C 消费；签名变更走 §16）：

```ts
// web/src/components/flip/FlipWorkspace.tsx
export type Face = 'mail' | 'gateway'
export function useFlipChrome(): {
  face: Face                            // 当前静止面；翻转中为出发面
  active: boolean                       // 调用方所在面是否为已静止的活动面
  flipping: boolean
  flip(): void                          // 翻转中调用无效
  setBlocking(blocking: boolean): void  // 有弹窗时置 true：禁用翻页、隐藏装订线
}

// web/src/hooks/useRealtime.ts
export function useRealtimeEvents(onEvent: (payload: EventEnvelope) => void): void  // 已存在
export function useRealtimeResync(onResync: () => void): void                      // P5A-T3 新增
```

`web/src/components/gateway/GatewayWorkspace.tsx` 由 B 创建占位（默认导出、`<h1 tabIndex={-1}>`、「施工中」空状态、调用 `useFlipChrome()`），供 `React.lazy` 引用；C 开工后全权接管该文件。

### Phase 0 · 基线与规格

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P0-T1 | `docs/specs/tempmail-gateway-fusion.md` 入库并推送新分支 | — | 完成 |
| P0-T2 | 任何改动之前记录基线：`go test -tags sqlite_fts5 ./...`、`cd web && npm run lint && npm test`，结果写进 Phase 1 汇报 | — | 完成 |
| P0-T3 | 主人确认 §14 | — | 完成（2026-10-03，全部按推荐） |

### Phase 1 · 数据库与领域层（轨道 A）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P1-T1 | `migrations/000006_tempmail_and_policies.up/down.sql`（§5.2 / §5.3） | P0-T2 | 完成 |
| P1-T2 | `internal/domain/gateway.go`；6 个新模型加入 `naming_audit_test.go` 清单 | P1-T1 | 完成 |
| P1-T3 | `internal/ports/gateway.go` 窄接口（§6.2） | P1-T2 | 完成 |
| P1-T4 | sqlite 仓储：mailboxes / messages / domains / logs（policies / shares 仓储在 P4） | P1-T3 | 完成 |
| P1-T5 | Blob 安全：`UnreferencedDurableBlobs` 纳入 `temp_messages` + 原子复核删除（G6.1） | P1-T1 | 完成 |

验收要点：
- `TestModelColumnsMatchSchema` 覆盖新模型；`revert(t, store, 6)` 往返后重开会重新应用 up；`PRAGMA foreign_key_check` 干净。
- `temp_message_fts` / `temp_system_log_fts` 的 `integrity-check` 在插入、删除、级联删除后都通过。
- EXPLAIN：临时 feed 走 `idx_temp_messages_mailbox_feed`，过期扫描走 `idx_temp_mailboxes_expiry`，主 feed 计划不变。
- 被 `temp_messages` 引用的 blob 不在孤儿候选中；候选选出后才被引用的 blob，删除时原子跳过且不删文件。
- 续期 SQL 的四种结果可区分：正常续期、触顶、长期邮箱、已过期/不存在。
- 新写方法全部持 `writeMu`，并发写测试无 `SQLITE_BUSY`。

门禁：`go test -tags sqlite_fts5 ./internal/repository/... ./internal/storage/...` + `go test -tags sqlite_fts5 -race ./internal/repository/...`

### Phase 2 · 核心服务与入站管线（轨道 A）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P2-T1 | OTP 强化 + 回归（G6.4） | P1 | 完成 |
| P2-T2 | `internal/mail/attachments.go` | P1 | 完成 |
| P2-T3 | `Compose` 的 `ExtraHeaders`（白名单） | P1 | 完成 |
| P2-T4 | `service/tempmail/service.go`（创建 / 续期 / 长期切换 / 销毁 / 列表 / 地址生成） | P1 | 完成 |
| P2-T5 | `service/tempmail/inbound.go`（§6.3；策略入队先接 no-op） | P2-T1、P2-T2、P2-T4 | 完成 |
| P2-T6 | `service/tempmail/cleaner.go`（§6.4） | P2-T4 | 完成 |
| P2-T7 | `internal/config` 新变量与校验（§6.9）；`main.go` 装配与关闭顺序（§6.10） | P2-T5、P2-T6 | 完成 |

验收要点：
- 既有 `otp_test.go` 全绿，新增分段码、新关键词与误报负例（订单号 / 日期 / 金额）。
- inbound：同一 raw 重投得 `duplicate`；多收件人共享同一 blob 行；过期竞态不落库；catch-all 自动建 TTL 邮箱；自有 loop 标记的邮件不入队策略；事件只在提交后发布；解析不在 `writeMu` 内。
- cleaner：分批、批间释放锁、逐个发布 `expired` 事件、长期邮箱消息按保留期删除、ctx 取消后退出且无 goroutine 泄漏。
- config：secret 长度、`INBOUND_MAX_BYTES ≤ MAX_OUTBOUND_BYTES`、IP 列表、时长解析均有校验测试。

门禁：`go test -tags sqlite_fts5 ./internal/mail/ ./internal/service/... ./internal/config/ ./cmd/server/` + 同范围 `-race`

### Phase 3 · 传输层与契约（轨道 A）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P3-T1 | `handlers_inbound.go` + `inboundAuth()`（§7.2） | P2 | 完成 |
| P3-T2 | `handlers_gateway.go`：mailboxes / messages / raw / attachments / config | P2 | 完成 |
| P3-T3 | 实时事件枚举与广播对齐 | P2 | 完成 |
| P3-T4 | `api/openapi.yaml`：一次性写入 §7 全部契约（**含 Phase 4 的域名 / 策略 / 分享 / 日志端点**）并冻结，作为轨道 C 的开工条件 | P3-T1、P3-T2 | 完成 |
| P3-T5 | `internal/transport/lmtp`（纳入本期，`NEXUSMAIL_LMTP_ADDR` 为空即关闭） | P2 | 完成 |
| P3-T6 | `deploy/cloudflare/email-worker.js`（附录 A）+ 入站部署说明；实测 CF 对 reject / throw 的语义并回填 §13 R8 | P3-T1 | 完成 |

验收要点：
- 入站签名矩阵：正确 / 错误 / 过期 / 信封篡改 / 重放得 duplicate / 超限 413 / 未配置 503 / 未知收件人 404 / 多收件人部分成功。
- `gateway/*`：未登录 401、cookie 写请求缺 CSRF 401、跨源 403；新增 API 一律 `Cache-Control: no-store`。
- OpenAPI 覆盖 §7.1 全部路由、§7.3 错误码、§7.4 事件枚举。
- LMTP：RCPT 阶段拒绝未知收件人；多收件人逐个回报；未配置时不监听。
- 冒烟：`make dev` 后用签名脚本投递一封邮件，`GET /api/v1/gateway/messages` 可见。

门禁：`go test -tags sqlite_fts5 ./internal/transport/... ./cmd/server/` + 同范围 `-race`

### Phase 4 · 自动化：域名巡检、策略、分享、日志（轨道 A）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P4-T1 | `domain_verifier.go` + `dns.go` + 域名 API（§6.5） | P3 | 完成 |
| P4-T2 | 策略仓储 + CRUD API（revision、校验、密钥密封、脱敏响应） | P3 | 完成 |
| P4-T3 | `policy_engine.go`（匹配、执行池、限流、防环、日志；替换 P2-T5 的 no-op） | P4-T2 | 完成 |
| P4-T4 | `provider/notify`（Webhook 防 SSRF + 签名、Telegram 脱敏）+ `send.Forwarder` | P4-T2 | 完成 |
| P4-T5 | 分享：服务、仓储、受保护 API、公开 API、`/s/:token` 头部与限流（§6.7） | P3 | 完成 |
| P4-T6 | 日志 API（过滤 + FTS） | P3 | 完成 |

验收要点：
- verifier：fake resolver 覆盖 §5.4 全部迁移；DNS 临时错误不计数；cloudflare 模式；通配探测使用随机标签。
- 策略：密钥不出现在任何响应；PATCH 缺 `If-Match` 或 revision 落后返回 409；dry-run 返回逐条件结果；转发目标落在 Gateway 域名上会被拒绝。
- SSRF 拒绝矩阵、Telegram token 脱敏、模板按上下文转义、四层防环、令牌桶各有专项测试。
- 分享：URL 只返回一次；库中只有哈希；无效 / 过期 / 不存在统一 404；公开端点不写库；`/s/*` 与 `/api/v1/public/*` 头部正确。

门禁：`go test -tags sqlite_fts5 ./internal/service/... ./internal/provider/... ./internal/transport/...` + `go test -tags sqlite_fts5 -race ./...`

### Phase 5A · 翻页系统（轨道 B）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P5A-T1 | `FlipWorkspace` + `SpineDivider` + `useFlip` + CSS；`App.tsx` 把舞台从 `MailboxApp` 上提；`GatewayWorkspace` 占位 | P0 | 完成 |
| P5A-T2 | `useKeyboard` 按活动面启停；`useFlipChrome().setBlocking` 接入主邮箱各弹窗 | P5A-T1 | 完成 |
| P5A-T3 | `useRealtime`：白名单加入 `TEMP_*`、只有邮件类事件触发 `schedule`、新增 `useRealtimeResync` | P0 | 完成 |

验收要点：
- 各状态 DOM 属性与 G4 表一致；三种触发方式（按钮单击、握把双击、`f`）可用；输入框 / 有弹窗 / 带修饰键时 `f` 无效；760ms 兜底生效；reduced-motion 下无旋转。
- `TEMP_*` 事件不触发 `api.messages`；重连会通知 `useRealtimeResync` 订阅者。
- 既有 Vitest 全绿（重点：`App.test.tsx`、`shortcuts.test.tsx`、`realtime.test.tsx`、`dialog.test.tsx`）。
- `vite build` 产物中 Gateway 是独立 chunk，主入口体积不因本阶段明显增长。

门禁：`cd web && npm run lint && npm test`

### Phase 5B · Gateway 工作台（轨道 C）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P5B-T1 | `types.ts` + `api.ts`（按冻结的 OpenAPI） | P3-T4 | 完成 |
| P5B-T2 | 邮箱卡片、TtlRing（含 ∞）、ExpiryBanner、`useCountdown`、新建对话框 | P5B-T1、P5A-T1 | 完成 |
| P5B-T3 | 抽出 `OtpChip` + 邮件流 + 阅读区 | P5B-T1 | 完成 |
| P5B-T4 | 域名池 + DNS 向导 + CF Worker 片段 | P5B-T1 | 完成 |
| P5B-T5 | 策略编辑器 + dry-run；无已连接账户时禁用转发动作 | P5B-T1 | 完成 |
| P5B-T6 | 分享对话框 + `PublicShareApp` + `main.tsx` 分流 | P5B-T1 | 完成 |
| P5B-T7 | 日志视图 | P5B-T1 | 完成 |

验收要点：
- 倒计时按 `server_time` 校正偏差；5 / 1 分钟提醒各只触发一次（续期后重新计算）；长期邮箱显示 ∞ 且无续期按钮。
- `OtpChip` 复制成功 / 失败都有 toast；主邮箱 `MessageDetail` 行为不变（`otp.test.tsx` 全绿）。
- 策略编辑器的密钥字段从不回填，留空提交不会覆盖已存密钥；ShareDialog 的 URL 只显示一次。
- `PublicShareApp` 不调用任何受保护端点、不建立 websocket、不注册 service worker。
- loading / empty / error / 入站未配置 / 断线状态都有覆盖。

门禁：`cd web && npm run lint && npm test`

### Phase 6 · 端到端验证与构建（收尾代理）

| 工单 | 内容 | 依赖 | 状态 |
| --- | --- | --- | --- |
| P6-T1 | Playwright：运行并补全 `flip.spec.ts`、`gateway.spec.ts`、`share.spec.ts` | P4、P5A、P5B | 完成 |
| P6-T2 | 全量矩阵（§12）+ 二进制冒烟：`/healthz`、`/readyz`、`/`、`/s/<token>` 头部、签名入站 → 实时事件 → 列表可见 → 过期回收 | P6-T1 | 完成 |
| P6-T3 | 文档：README、`.env.example`、`docker-compose.yml`（可选 LMTP / Postfix 注释）、`architecture-plan.md` §7 边界修订、`CLAUDE.md` 文件分工表 | P6-T2 | 完成 |

验收要点：
- Playwright：三种翻页触发方式、非活动面不可点击且不可 Tab 聚焦、无横向滚动、CLS = 0、reduced-motion；Gateway 主流程（建邮箱 → 到期横幅 → 续期 → OTP 复制 → 加域名 → 策略 CRUD → 生成分享）；公开页免登录可读且无 websocket。
- §12 全部命令通过；`git diff --check` 干净；`git status --short` 无数据库、构建产物、报告或密钥。

门禁：§12 全部命令

## 12. 验证矩阵

```bash
go test -tags sqlite_fts5 ./...
go test -tags sqlite_fts5 -race ./...
cd web && npm run lint && npm test
make web-build && make build
cd web && npx playwright test
```

冒烟：以临时 `NEXUSMAIL_DATA_DIR` 启动 `bin/nexusmail`，检查 `/healthz`、`/readyz`、SPA 静态资源与 `/s/*` 路由；用签名投递脚本验证入站链路。完成报告只陈述本次实际运行的命令输出，未运行项明确标注。

---

## 13. 风险登记

| # | 风险 | 影响 | 缓解 |
| --- | --- | --- | --- |
| R1 | 低端设备/Safari 在 3D 变换中合成大面积 backdrop-filter 掉帧 | 翻页卡顿 | 翻转期间临时停用 blur；`prefers-reduced-motion` 降级；静止态零 transform |
| R2 | Safari 背面元素仍可命中 | 误触背面 | `inert` + `visibility:hidden` + 翻转中 `pointer-events:none` |
| R3 | SQLite 单写者在入站风暴下与 IMAP 同步争用 | 同步延迟 | 锁外解析、单事务小写入、清理分批、入站信号量与按域限流 |
| R4 | Telegram token 经 `*url.Error` 泄露 | 凭据泄露 | `redact` + 专项回归测试 |
| R5 | Webhook SSRF / DNS rebinding | 内网探测 | 连接时 IP 校验拨号器，默认拒私网 |
| R6 | 转发环路或放大 | 邮件风暴、账户被封 | 四层防环 + 令牌桶 + 策略不挂 IMAP |
| R7 | 分享链接被枚举或爬取 | 隐私泄露 | 256-bit、哈希存储、统一 404、限流、noindex |
| R8 | CF Email Worker 对非 2xx/异常的重试与退信语义不确定 | 丢信或重复 | Phase 3 实测；服务端幂等去重兜底重复 |
| R9 | 孤儿回收误删临时 raw | 数据丢失 | G6.1 三重修补 + 竞态测试 |
| R10 | 范围蔓延（多租户等） | 交付失控 | §1.2 非目标清单 |
| R11 | 多个执行代理并行修改同一文件或契约漂移 | 合并冲突、前后端不一致 | §11.0 文件所有权 + P3-T4 契约冻结 + §16 偏差申请 |

---

## 14. 已拍板决策（2026-10-03，全部按推荐默认值）

| # | 问题 | 决策 | 规格落点 |
| --- | --- | --- | --- |
| Q1 | 是否支持长期邮箱 | 支持；消息保留 30 天（`NEXUSMAIL_TEMPMAIL_RETENTION=720h`）；catch-all 不自动建长期邮箱 | §5.2 `expires_at` 可空、§6.2 续期判定、§6.4 保留期规则、§7.1 `pinned`、§7.3 `mailbox_pinned`、§8.2 ∞ 显示 |
| Q2 | 分享是否扩展到 IMAP 主邮箱邮件 | 不扩展；`public_shares.kind` 只有 `temp_message` / `temp_mailbox` | §5.2 CHECK、§6.7 |
| Q3 | 策略是否作用于 IMAP 入站 | 不作用；只挂 Gateway 入站 | G3 第 7 条、§6.6 |
| Q4 | 内嵌 LMTP 是否纳入本期 | 纳入；`NEXUSMAIL_LMTP_ADDR` 为空即关闭（默认关闭） | G2、§6.9、P3-T5 |
| Q5 | 分享 token 是否只存哈希 | 是；URL 只在创建 / 重置时返回一次 | §5.2、§6.7、P5B-T6 |
| Q6 | 转发是否必须指定已连接账户 | 是；无账户时转发动作不可选；执行时账户已删除则记 `account_missing` 日志 | G3 第 6 条、§6.6、P5B-T5 |

---

## 15. 执行代理须知

1. **阅读顺序**：`AGENTS.md` → `CLAUDE.md` → 本文 §0–§3（先理解每个决定的原因）→ 你负责阶段对应的 §5–§8 小节 → §11 工单与验收要点。
2. **硬约束**（摘录；与 `AGENTS.md` 冲突时以它为准）：Go 命令一律带 `-tags sqlite_fts5`；不用 GORM AutoMigrate，不改 `000001`–`000005`；所有写操作持 `writeMu`；事件在事务提交后发布；事务内不做网络调用；日志不含正文、OTP、附件名、token、API key；不手改 `internal/transport/http/static/dist`；TypeScript 保持 strict。
3. **工作流**：领取工单 → 把状态改为 `进行中（代理名）` → 最小实现 + 测试 → 运行本阶段门禁 → 状态改为 `待验收`，汇报改动文件、门禁命令及结果、未运行的检查 → 主人或审查代理验收后改为 `完成`。
4. **范围**：只改 §11.0 中归属你轨道的文件；不做 §1.2 非目标；不把能力扩展到 IMAP 侧（Q2 / Q3）；不顺手重构无关代码。
5. **偏差**：发现规格错误、不可行，或需要改契约 / 文件所有权时，**不要改设计章节**。在 §16 追加申请，把相关工单标为 `阻塞`，可以继续推进不受影响的工单；维护者裁定后修订正文。
6. **Git**：提交与分支策略以主人派发时的指示为准；未获授权不 commit / push。
7. **完成定义**：工单验收要点全部满足；本阶段门禁在最终代码上重新运行并通过；新增行为有测试；`git diff --check` 干净；未运行或受环境限制的检查已明确说明。

派发模板（主人可直接使用）：

```text
你是 NexusMail 的执行代理，负责 docs/specs/tempmail-gateway-fusion.md §11 中轨道 <A/B/C> 的工单 <ID 列表>。
先阅读 AGENTS.md、CLAUDE.md，以及 docs/specs/tempmail-gateway-fusion.md 的 §0–§3、§15 和 <相关小节>。
只修改 §11.0 文件所有权表中属于你轨道的文件。按 Trellis 闭环推进：实现 → 测试 → 运行本阶段门禁。
如果 spec 不可行或需要改变契约，在 docs/specs/tempmail-gateway-fusion.md §16 追加偏差申请，把相关工单标为“阻塞”，然后继续其他工单。
完成后把工单状态改为“待验收”，并汇报：改动文件、门禁命令与结果、未运行的检查。
<提交 / 分支要求：……>
```

---

## 16. 偏差申请记录（只追加）

| # | 日期 | 工单 | 申请人 | 偏差与原因 | 建议方案 | 裁定 |
| --- | --- | --- | --- | --- | --- | --- |
| — | — | — | — | （暂无） | — | — |

---

## 17. 变更记录

| 版本 | 日期 | 变更 |
| --- | --- | --- |
| v0.1 | 2026-10-02 | 初稿：grill-me 拷打、数据模型、API、前端翻页方案、Trellis 阶段计划 |
| v0.2 | 2026-10-03 | §14 六项全部按推荐拍板；新增 §11.0 依赖 / 并行轨道 / 文件所有权 / B↔C 接口约定，每个工单加依赖与状态列，每个阶段加验收要点；新增 §15 执行代理须知、§16 偏差申请、§17 变更记录；补充长期邮箱 API 语义（`pinned` 切换、`mailbox_pinned`）、G4 各状态 DOM 属性表、公开页 CSP 落点与 service worker 结论、down 迁移测试复用 `revert()`；P3-T4 提前冻结全部契约（含 Phase 4 端点）；P3-T5 LMTP 纳入本期且默认关闭；P5A 可在 P0 后立即开工；新增风险 R11 |

---

## 附录 A · Cloudflare Email Worker 模板（草案）

```js
// deploy/cloudflare/email-worker.js
// 绑定：NEXUSMAIL_URL（如 https://mail.example.com），Secret NEXUSMAIL_INBOUND_SECRET。
// Email Routing → catch-all → Send to Worker。
export default {
  async email(message, env) {
    const raw = await new Response(message.raw).arrayBuffer()
    const ts = Math.floor(Date.now() / 1000).toString()
    const from = encodeURIComponent(message.from)
    const to = encodeURIComponent(message.to)
    const bodyHash = hex(await crypto.subtle.digest('SHA-256', raw))
    const key = await crypto.subtle.importKey('raw', new TextEncoder().encode(env.NEXUSMAIL_INBOUND_SECRET),
      { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
    const base = ['v1', ts, from, to, bodyHash].join('\n')
    const signature = hex(await crypto.subtle.sign('HMAC', key, new TextEncoder().encode(base)))
    const response = await fetch(`${env.NEXUSMAIL_URL}/api/v1/inbound/webhook`, {
      method: 'POST',
      headers: {
        'Content-Type': 'message/rfc822',
        'X-Nexus-Timestamp': ts,
        'X-Nexus-Envelope-From': from,
        'X-Nexus-Envelope-To': to,
        'X-Nexus-Signature': `v1=${signature}`,
      },
      body: raw,
    })
    if (response.status === 404) return message.setReject('Unknown recipient')
    if (!response.ok) throw new Error(`NexusMail inbound failed: ${response.status}`)
  },
}

function hex(buffer) {
  return [...new Uint8Array(buffer)].map(byte => byte.toString(16).padStart(2, '0')).join('')
}
```

## 附录 B · 术语

| 术语 | 含义 |
| --- | --- |
| Gateway | 本特性的临时邮箱与自建入站网关工作区（翻页背面） |
| 正面 / 背面 | 主邮箱（IMAP 统一收件）/ Gateway 工作台 |
| 装订线（Spine） | 视口 Y=50% 的常驻水平中轴与其控制柄 |
| direct / cloudflare | 域名入站模式：MX 指向本机 / 经 Cloudflare Email Routing + Worker |
| 长期邮箱 | `expires_at = NULL` 的 Gateway 邮箱，不受 TTL 回收，消息按保留期清理 |
