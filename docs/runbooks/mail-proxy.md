# 自托管邮件代理（Docker / Clash）

`NEXUSMAIL_MAIL_PROXY_URL` 为自托管 `cmd/server` 的 IMAP、SMTP 和 OAuth 指定 SOCKS5 代理，支持 `socks5://`、`socks5h://`，两者都由代理解析目标域名。TLS 验证目标邮箱服务商的证书。空值使用默认邮件网络路径；代理失败时不会回退直连。

## Docker Desktop + Clash

1. 确认 Clash 的 SOCKS / mixed-port 可以从容器访问。本机代理为 7890 时，在项目 `.env` 设置：

   ```dotenv
   NEXUSMAIL_MAIL_PROXY_URL=socks5://host.docker.internal:7890
   ```

2. 构建带代理支持的版本并重建服务（保留命名数据卷）：

   ```sh
   docker compose up -d --build nexusmail
   ```

3. 在应用检查 Gmail 的同步状态。只改 `.env` 后执行 `docker compose restart` 不会更新容器环境变量，需 `docker compose up -d nexusmail`。

容器里的 `127.0.0.1` 是容器自身；访问 Mac 使用 `host.docker.internal`。原生 Linux Docker 需按部署环境配置宿主地址，例如 Compose 的 `extra_hosts: ["host.docker.internal:host-gateway"]`，并确保代理监听容器可达地址。

可先检查代理端口：

```sh
docker compose exec nexusmail nc -z -v -w 5 host.docker.internal 7890
```

端口可达仅证明能连接代理，不证明代理节点可访问 Gmail，最终以邮箱连接、TLS 与同步状态为准。若代理仅监听回环地址且 Docker 无法访问，可配置 Clash 允许容器访问的监听地址；限制到本机 / Docker 网络，不向公网开放代理。

## Clash 分流规则

显式代理接收邮件 TCP 流量后，Clash 的规则才能生效。无需启用 TUN。示例中的 `你的代理组` 必须替换成配置里实际存在的策略组，并把规则放在会抢先匹配的规则之前：

```yaml
rules:
  - DOMAIN,imap.gmail.com,你的代理组
  - DOMAIN,smtp.gmail.com,你的代理组
  - DOMAIN-SUFFIX,googleapis.com,你的代理组
  - DOMAIN-SUFFIX,google.com,你的代理组
  - DOMAIN-SUFFIX,qq.com,DIRECT
  - DOMAIN-SUFFIX,163.com,DIRECT
  - DOMAIN-SUFFIX,126.com,DIRECT
  # 后接已有规则
```

这是规则片段，不要用它覆盖完整订阅配置。代理组需选择允许目标 IMAP/SMTP 端口的节点。全部个人邮箱连接都会先交给该 SOCKS 入口，国内邮箱可通过 DIRECT 规则走直连。

仅设置 macOS 系统代理、Docker Desktop 的镜像拉取代理，或容器 `HTTP_PROXY` / `HTTPS_PROXY`，不能接管 IMAP/SMTP 的原生 TCP。此配置单独覆盖邮件及 OAuth，不改变通知 webhook 的网络与 SSRF 策略，也不改变 Apple 原生客户端或官方托管服务。

## 认证、超时与回退

代理支持 URL 用户名 / 密码（特殊字符需 URL 编码），配置按 secret 读取并支持 `NEXUSMAIL_MAIL_PROXY_URL_FILE`。使用文件时，需要在 Compose 挂载文件并显式传入该 `_FILE` 变量；默认 Compose 仅传 URL。不要把真实认证 URL 写入仓库或日志。

代理 TCP 建连和 SOCKS 握手合计最多 30 秒，IMAP 还受自身 20 秒拨号限制；取消 context 会终止未完成的代理握手。已建立连接继续使用协议自身的超时与取消规则。

停用代理：清空 `.env` 中 `NEXUSMAIL_MAIL_PROXY_URL` 并重建服务。该操作保留邮箱、凭据和邮件数据；当前网络无法直达 Gmail 时，同步仍需其他可达路径。
