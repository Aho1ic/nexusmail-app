# Cloudflare Email Worker 部署指南

本目录有两个 Email Worker，分别服务两个产品面，**不能互换**。先按域名用途选定 Worker，再部署。

## 1. 两个 Worker 与域名归属

| | `ingress-v2.js`（Worker `nexusmail-ingress-v2`） | `email-worker.js`（旧，如 `nexusmail-inbound`） |
| --- | --- | --- |
| 服务的产品面 | hosted / 独立 gateway 的 v2 邮箱（`gw_*` 表，收件人在 `gw_mailboxes`） | 个人服务端 `cmd/server` 的 Web 网关临时邮箱（`temp_mailboxes`） |
| 目标端点 | `POST /api/gateway/v2/ingress/deliver`。由 `cmd/gateway` 提供；`cmd/server` 也注册了同一端点（未配置 `NEXUSMAIL_INBOUND_SECRET` 时回 503 `ingress_not_configured`），写入的同样是 `gw_*`，不是 Web 网关的表 | `POST /api/v1/inbound/webhook`（`cmd/server`） |
| 签名 | v2：毫秒时间戳 + nonce + delivery_id，HMAC-SHA256（spec §9.5） | v1：秒级时间戳，HMAC-SHA256 |
| 失败兜底 | 加密 R2 对象 + Queue 引用，最多 5 分钟 | 无，非 2xx 直接抛异常 |

规则：

- 两个 Worker 写入不同的邮箱表。v2 Worker 投递一个只存在于 `temp_mailboxes` 的地址时，网关回 404，Worker 拒信；反过来也一样。不能拿一个 Worker 去“兼容”另一个产品面。
- 一个域名（含其 catch-all）的 Email Routing 只能指向**一个** Worker，也就是只服务一个产品面。两个产品面需要两个不同的域名（或子域）。
- catch-all → Worker 只配置在专门用于该产品面的接收域上（临时地址的本地部分是随机的，只有 catch-all 能接住）。承载真实个人邮件的域不改 MX、不改 catch-all（spec §9.5、§17.1）。演练使用独立测试域和独立密钥。

## 2. v2 Worker：`ingress-v2.js`

### 2.1 资源与配置

模板是 [`wrangler.example.jsonc`](wrangler.example.jsonc)：复制成自己的配置文件，填上自己的网关地址、R2 桶和队列名。同一个账号里部署多套时，每套要有自己的 R2 桶和队列：一个队列只能有一个消费者，两套部署不能共用暂存资源；部署和写入密钥时都用 `-c <配置文件>` 指明是哪一套。`workers_dev: false`：Worker 只由 Email Routing 和 Queues 触发，不需要公网 URL；任何 HTTP 请求都只得到空 404，不暴露源站地址或绑定状态。

| 名称 | 类型 | 说明 |
| --- | --- | --- |
| `NEXUSMAIL_URL` | var | 网关源站，如 `https://gateway.example.com`（末尾不带斜杠）。可以带端口，如 `https://gateway.example.com:8443`：Workers 的 fetch 会使用该端口（`compatibility_date` 不早于 2024-09-02，已在真实平台确认） |
| `NEXUSMAIL_KEY_ID` | var | 必须等于网关的 `NEXUSMAIL_INBOUND_KEY_ID`（网关默认 `default`） |
| `MAX_MESSAGE_BYTES` | var | 有界读取上限，默认 10 MiB |
| `NEXUSMAIL_INBOUND_SECRET` | secret | 与网关一致的 HMAC 传输密钥（至少 32 字节） |
| `NEXUSMAIL_SPOOL_KEY` | secret | spool 加密密钥：32 个随机字节的 base64，`openssl rand -base64 32 \| wrangler secret put NEXUSMAIL_SPOOL_KEY` |
| `SPOOL_BUCKET` | R2 绑定 | 专用桶（如 `nexusmail-ingress-spool`），只放加密后的 spool 对象，不与导出/备份桶共用 |
| `INGRESS_QUEUE` | Queue producer | spool 队列 `nexusmail-ingress-spool`，只放引用 |
| consumers | Queue consumer | 同一 Worker 消费 spool 队列（`max_batch_size: 1`、`max_retries: 10`、`retry_delay: 10`、DLQ `nexusmail-ingress-dlq`）和死信队列本身，按队列名区分 |
| `INGRESS_DLQ_NAME` | var，可选 | 死信队列改名时设置，默认 `nexusmail-ingress-dlq` |

R2 桶需加一条生命周期规则：`spool/` 前缀的对象 1 天后删除。它只是清理失败时的兜底（R2 生命周期以天为粒度）；正常情况下 consumer 在约 5 分钟内删除对象。

### 2.2 投递语义

| 网关应答 | 直投路径（SMTP 会话仍在） | spool consumer（SMTP 已回 250） |
| --- | --- | --- |
| 2xx（含 `replayed: true`，即同一 delivery_id 的幂等应答） | 完成 | 删除对象，ack |
| 400 / 401 / 404 / 409 / 413，以及除 408、429 以外的其他 4xx | `message.setReject(机器码)`，不入队 | 记录原因，删除对象，ack，不重试 |
| 408 / 429 / 5xx / 网络错误 / 25 秒超时 | 加密写入 R2、引用入队，首次延迟遵守 `Retry-After` | `retry({ delaySeconds })`：退避 5/10/20/40/60 秒，`Retry-After` 为下限，以 5 分钟窗口为界 |

- 拒信机器码：`invalid_request`(400)、`ingress_auth_failed`(401)、`unknown_recipient`(404，收件人不存在、已关闭、已满一律如此)、`delivery_conflict`(409)、`message_too_large`(413，或 Worker 侧超过 `MAX_MESSAGE_BYTES`)、`ingress_rejected`(其他 4xx)。拒信原因会出现在发件方的退信里，因此只用机器码，不含邮件内容，也不转述网关的错误文本。
- 401 意味着 key id、secret 或时钟与网关不一致，额外输出一条 `console.error`（`ingress_rejected`，`status: 401`）。网关因签名失败过多回 `429 signature_failures_exceeded` 时按临时错误入 spool，但日志同样记为 error。
- 每次投递尝试都重新生成 nonce 和时间戳；delivery_id 在直投和所有重投中保持不变。
- 投递请求使用 `redirect: 'manual'`：跳转不跟随，带签名的请求不会被转给别的主机；3xx 按临时失败处理，日志里能看到状态码。Workers 运行时不支持 `redirect: 'error'`，传入时直接抛 TypeError，请求根本不会发出（已在真实平台确认）。
- 每次投递都带 `X-Nexus-Content-SHA256`（正文的 SHA-256，即签名规范串最后一行，不改变签名内容）。网关据此在读正文之前完成验签：验签通过的投递不受按来源的失败预算拦截，并可使用全部并发槽。Worker 的出口地址与其他所有 Worker 共享，旧版本不带这个头，任何共享出口的调用方都能用无签名请求耗尽该来源的预算，使合法投递收到 429。所以网关升级后必须同时部署这一版 Worker。
- 日志是不含内容的 JSON 行（delivery_id、状态码、机器码、age、尝试次数），不写地址、主题、正文或网关错误文本。事件名：`ingress_rejected`、`ingress_spooled`、`ingress_spool_unavailable`、`ingress_spool_failed`、`spool_delivered`、`spool_retry`、`spool_rejected`、`spool_expired`、`spool_object_missing`、`spool_cleanup_failed`、`spool_message_unrecognised`、`spool_dead_lettered`、`worker_misconfigured`。告警至少覆盖 error 级别。

### 2.3 spool：有界、加密、只传引用

- **窗口**：从邮件到达 Worker 起最多 5 分钟（spec §9.5 第 3 条）。窗口内放不下下一次尝试时，立即记录 `spool_expired`（delivery_id、age_ms、attempts、最后状态），删除对象并 ack；最后一次尝试的 fetch 超时会被截断到窗口结束。
- **只传引用**：队列消息只有随机 `objectKey`、`deliveryId`、信封 from/to、`createdAtMs`、`attempts` 和版本号，不含原始 MIME，也不受 Queues 单条消息大小上限影响。
- **加密**：AES-256-GCM（WebCrypto），每个对象使用随机 96 位 IV；附加数据绑定 delivery_id 和信封，被篡改的对象或被改写的引用无法通过认证，consumer 记 error 后丢弃，不投递。consumer 解密后走正常签名路径，签名覆盖的是明文 raw 的 SHA-256，与直投一致。
- **清理**：投递成功、终态、过期时都删除 R2 对象；删除失败时消息交还队列重试清理，而不是 ack 后留下密文。
- **死信队列**：只有 consumer 自身持续失败、超过 `max_retries` 才会进入。DLQ consumer 记录 `spool_dead_lettered`（error）、删除对象并 ack；旧版 Worker 留在 DLQ 里的内联明文消息也会被 ack 掉，不再滞留。
- **未绑定 R2、Queue 或 `NEXUSMAIL_SPOOL_KEY`（或密钥格式不对）时**：临时失败直接抛异常并记录 `ingress_spool_unavailable`，既不拒信，也不假装已入队。**Email Routing 对抛异常的处理（是否以临时错误让对方 MTA 重投）尚未验证，属于发布门禁（spec §9.5 第 6 条）**；在验证之前，没有完整 spool 绑定的部署不能宣称可靠收信。

### 2.4 加密方案的取舍与残余风险

spec §9.5 第 4 条建议 raw MIME 使用 Gateway 公钥封装。本实现改由 Worker 持有对称密钥 `NEXUSMAIL_SPOOL_KEY`，不改动网关接口：

- 能防住的：只能读取 R2 桶、Queue 或 DLQ 的人（包括控制台预览、导出）只能看到密文和不透明引用。
- 防不住的：持有 Worker secret 的人可以解密 spool 对象，这包括能向该 Worker 部署代码、从而读取其 env 的账户成员。可解密的范围是窗口内的对象，以及清理失败后、生命周期规则删除前遗留的对象。Worker 投递时本来就处理明文，这一点与公钥方案相同；差别在于落盘对象可由谁解密。
- 队列消息里的信封地址和 delivery_id 是明文元数据。
- 轮换 `NEXUSMAIL_SPOOL_KEY` 会让已在 spool 中的对象无法解密（记为 `spool_decrypt_failed` 并丢弃）。应在 spool 队列积压为 0 时轮换，或接受最多 5 分钟内的 spool 消息丢失。

### 2.5 只能在真实平台验证的语义（门禁）

- Email Routing 对 email handler 抛异常的实际 SMTP 结果与重投行为（spec §9.5 第 6 条，`docs/specs/tempmail-gateway-fusion.md` §13 R8）。
- `setReject` 实际返回给发件 MTA 的应答码与原因文本。
- Queues：`send`/`retry` 的 `delaySeconds`、`msg.attempts` 计数、超过 `max_retries` 后移交 DLQ、`retry_delay`、consumer 并发扩展，以及当前套餐、额度和计费。
- R2：生命周期规则的实际删除时延、存放地区与计费。
- Worker 内存（128 MB）与 CPU 时间：10 MiB 邮件在直投路径上要同时持有明文和密文；SHA-256 与 AES-GCM 的 CPU 耗时受套餐限制。
- AbortController 对进行中 subrequest 的取消。

本地验证：`node --test deploy/cloudflare/ingress-v2.test.mjs`（mock message、R2、Queue、fetch，并包含与 Go 共享的签名黄金向量）。

## 3. 旧 Worker：`email-worker.js`

只用于个人服务端 `cmd/server` 的 Web 网关临时邮箱（`temp_mailboxes`），不能用于 v2 邮箱。

1. 在 Cloudflare Dashboard 中创建 Worker（如 `nexusmail-inbound`），代码使用 `deploy/cloudflare/email-worker.js`。
2. 在 Worker 的 **Settings -> Variables** 中配置：
   - `NEXUSMAIL_URL` (Text)：`cmd/server` 实例的公网地址，如 `https://mail.example.com`（末尾不带斜杠）。
   - `NEXUSMAIL_INBOUND_SECRET` (Secret)：HMAC 共享密钥，必须与 `cmd/server` 的 `NEXUSMAIL_INBOUND_SECRET` 完全一致（至少 32 字符）。
3. 在该 Web 网关专用域名的 **Email -> Email Routing** 中开启 Email Routing、确认 MX 指向 `*.mx.cloudflare.net`，然后在 **Routing Rules** 中把 Catch-all address（或特定地址）设为 **Send to Worker** → `nexusmail-inbound`。同一个域不能再接 v2 Worker。

语义：

- **未知收件人（404）**：Worker 调用 `message.setReject('Unknown recipient')`。Cloudflare 文档称会向发件 MTA 返回永久性 SMTP 错误；实际应答码未在本项目验证。
- **其他非 2xx 或网络错误**：Worker 抛出异常。Email Routing 收到异常后是否重投尚未验证（`docs/specs/tempmail-gateway-fusion.md` §13 R8）；该 Worker 没有 spool，不能视为可靠的后台收信。
- **读取无上限**：使用 `arrayBuffer()` 一次读入，超大邮件只受 Cloudflare 自身限制约束。
- **重复投递**：`cmd/server` 基于 SHA-256(raw) 幂等去重，重复接收返回 200 `duplicate`，不重复写库。
