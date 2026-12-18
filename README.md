# backup

MySQL 从库备份平台：`backup-server`（中心 Web 平台）与 `backup-agent`（部署在每台备份服务器）。

需求见 [docs/prd.md](docs/prd.md)。

## backup-agent

在每台备份服务器上，对 podman 容器中的 Percona Server 从库执行 xtrabackup 流式全量 / 增量备份，在容器内经 zstd 压缩后写入备份目录。同一台主机同一时刻只运行一个备份任务。

可以只靠本地配置独立运行（`server_url` 留空），也可以接入 backup-server，由 server 下发项目配置。

### 前置条件

- Ubuntu 24.04，podman 4.x
- 每个从库容器内有 xtrabackup 2.4、mysql 客户端、`zstd`，并把宿主机的备份根目录（默认 `/data/backup`）挂载到容器内的**相同路径**
- 每个从库都已创建备份账号（PRD §10.4）；需要增量的从库开启 `innodb_track_changed_pages = ON`（PRD §10.5）

### 安装

```bash
make build                                    # bin/backup-agent（linux/amd64）
install -m 755 bin/backup-agent /usr/local/bin/
install -d -m 700 /etc/backup-agent
install -m 600 deploy/agent.yaml.example /etc/backup-agent/agent.yaml   # 编辑项目与密码
backup-agent check                            # 校验配置并打印未来 24h 排班
install -m 644 deploy/backup-agent.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now backup-agent
```

- 修改项目配置后执行 `systemctl reload backup-agent`（SIGHUP）即可生效；其他配置项需要重启。
- 日志：`/var/log/backup-agent/backup-agent-YYYY-MM-DD.log`（JSON，按天轮转，保留 30 天）。
- 本地状态：`/var/lib/backup-agent/cache.db`（SQLite）。

### 接入 backup-server

1. 在 Web 上生成注册 token，写入 `/etc/backup-agent/register.token`（0600）
2. 把 server 的 `ca.crt` 拷贝到 `/etc/backup-agent/tls/ca.crt`
3. 在 `agent.yaml` 中设置 `server_url: https://<server>:<agent_listen 端口>`，`systemctl restart backup-agent`；新装主机可直接使用 `deploy/agent-server.yaml.example`（不含 `projects`）
4. agent 注册后主机出现在 Web 上；在 Web 上添加项目，agent 在下一次心跳（≤15s）拉取配置

- 配置了 `server_url` 后，`agent.yaml` 中的 `projects` 被忽略；server 下发的配置缓存在本地 SQLite，server 不可用时按缓存继续备份，恢复后按顺序补传任务结果和事件
- 首次接入、尚未拉取到任何配置时 agent 不执行备份；从独立运行切换时，从重启到在 Web 上建好项目之间没有备份，建议在两次全量之间操作
- **项目名必须与独立运行时一致**：本地的备份链按项目名延续，增量基准和保留清理不受影响；接入前的历史任务会补传，并在建立同名项目时自动关联
- 主机被吊销后，在 Web 上生成新的注册 token 写入 `register.token`，agent 会自动重新注册（沿用原主机记录），无需重启

### 备份目录

```
<backup_root>/<项目>/<YYYYMMDD-HHMM>-chain/
    00-full/  backup.xbstream.zst  xtrabackup_checkpoints  xtrabackup_info  xtrabackup_slave_info  backup.log  meta.json
    01-incr/  ...
```

## backup-server

中心 Web 平台（P2 进行中）。需要一个由你创建的 PostgreSQL 库和账号，表结构在启动时自动迁移。使用 Podman pod（nginx + backup-server + PostgreSQL）部署见 [docs/deploy-podman.md](docs/deploy-podman.md)。

```bash
make build                                         # bin/backup-server（含 Web UI，需要 Node 24+）
install -m 755 bin/backup-server /usr/local/bin/
useradd --system --no-create-home backup-server
install -d -m 750 -o root -g backup-server /etc/backup-server
backup-server cert init                            # /etc/backup-server/ca/ca.crt、ca.key（自签 CA）
backup-server cert issue -host backup-server.internal -host 10.20.0.10   # /etc/backup-server/tls/
backup-server keygen                               # /etc/backup-server/master.key，加密 MySQL 密码，务必备份
install -m 640 -g backup-server deploy/server.yaml.example /etc/backup-server/server.yaml   # 编辑数据库等
chown backup-server: /etc/backup-server/master.key /etc/backup-server/tls/server.key   # 保持 0600
backup-server check                                # 校验配置、证书与主密钥
install -m 644 deploy/backup-server.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now backup-server
```

- `listen` 提供 Web UI 与管理 API，`agent_listen` 提供 Agent API（可以只对备份服务器开放）；留空则共用 `listen`
- `GET /healthz` 在两个端口上都可用，数据库不可用时返回 503
- `ca.crt` 分发给每个 agent（`server_ca`），`ca.key` 不要离开 CA 目录
- 数据库密码也可以通过环境变量 `BACKUP_DB_PASSWORD` 提供

### AI 助手

Web 右上角的“助手”可以用自然语言询问备份情况，例如“今天 backup-esh-01 上 fetisch 的备份情况如何”“总结下本周的备份情况”“这个备份在服务器上哪个目录”“恢复这个备份要怎么做、需要改哪些地方”。它通过 OpenAI Responses API 调用模型，模型再调用服务端的工具查询主机、项目、任务、备份统计和恢复方案后回答。

- **只读**：工具只查询数据，助手不能触发或取消备份、修改配置或在服务器上执行命令
- 会话保存在 PostgreSQL（`assistant_sessions`、`assistant_messages`），每个用户只能看到自己的会话；每次提问记入审计日志（`assistant_chat`）
- 请求使用 `store: false`，对话历史由平台保存并在每次提问时发给模型。问题、主机名、路径和工具查询结果会发送给 OpenAI；工具结果不包含 MySQL 密码，主机上报的错误信息和日志末尾会先屏蔽其中的密码和 token

启用：

1. `server.yaml` 中设置 `assistant.enabled: true`，按需修改 `models`，重启 backup-server
2. 在 Web 的“设置 → AI 助手”中填写 API key，可先“测试连接”，保存后立即生效，无需重启

- key 用 `master.key` 加密（AES-256-GCM）后保存在数据库 `settings` 表中，保存后页面只显示末 4 位；设置和清除都记入审计日志。**备份数据库时须同时备份 `master.key`**，否则 key 和 MySQL 密码都无法解密
- 也可以继续用环境变量 `BACKUP_OPENAI_API_KEY` 或 `api_key_file` 提供 key；优先级为：网页设置 > 环境变量 > `api_key_file`。在网页上清除 key 后回退到后两者
- 启用了助手但没有任何可用 key 时，backup-server 照常启动，只是不显示助手

需要 backup-server 能访问 `assistant.base_url`（默认 `https://api.openai.com/v1`），走代理时设置 `HTTPS_PROXY`。

### MCP 接口

同事可以在自己的 MCP 客户端（Claude Code、Cursor、opencode、Claude Desktop 等）里查询备份情况。`POST /mcp`（Web 端口，经 nginx 转发）提供和 AI 助手相同的只读工具：`list_hosts`、`get_host`、`find_projects`、`list_jobs`、`backup_summary`、`get_job`、`latest_backups`、`restore_plan`、`list_chains`、`job_events`。

1. `server.yaml` 中设置 `mcp.enabled: true`，重启 backup-server（默认关闭，关闭时 `/mcp` 返回 404，设置页也不显示 API token）
2. 每个用户在 Web 的“设置 → API token”中生成自己的 token（`bk_` 开头，只显示一次，有效期 30 天 / 90 天 / 1 年），页面上有各客户端的配置示例
3. 配置客户端，例如：

```bash
# Claude Code
claude mcp add --transport http backup https://bup.ideawisegroup.com/mcp \
  --header "Authorization: Bearer bk_xxxxxxxx"
```

```json
// opencode：opencode.json 或 ~/.config/opencode/opencode.json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "backup": {
      "type": "remote",
      "url": "https://bup.ideawisegroup.com/mcp",
      "headers": { "Authorization": "Bearer bk_xxxxxxxx" }
    }
  }
}
```

```json
// Cursor：~/.cursor/mcp.json
{
  "mcpServers": {
    "backup": {
      "url": "https://bup.ideawisegroup.com/mcp",
      "headers": { "Authorization": "Bearer bk_xxxxxxxx" }
    }
  }
}
```

- 普通用户和管理员的 token 都能调用所有工具，工具只读；时间按 `server.yaml` 的 `timezone` 显示
- token 过期、被吊销或所属用户被禁用时返回 401；token 不能访问其他 Web API。数据库只保存 token 的哈希，生成和吊销记入审计日志，每次调用不记审计（server 日志记录用户和工具名）
- 实现为无状态的 Streamable HTTP（协议版本 2025-03-26 至 2025-11-25）：每个请求一条 JSON-RPC 消息，直接返回 `application/json`，不使用会话和 SSE

### 企业微信日报与告警

在企业微信群中添加“群机器人”，把 webhook 地址填到 Web 的“设置 → 企业微信”中（只限管理员），可以先“发送测试消息”。保存后立即生效，无需重启。

- **每日日报**（默认每天 09:00，按 `server.yaml` 的 `timezone`）：统计发送时刻之前 24 小时完成的任务，包括各主机的在线状态和磁盘使用、各项目的成功 / 失败 / 跳过数和最近成功时间、总备份量、失败明细。server 在发送时刻停机时，恢复后只补发最近一份。“立即发送日报”发送最近 24 小时的日报
- **实时告警**（每分钟检查一次，同一分钟的事件合并成一条消息）：任务失败（每个任务只发一次，只告警开启之后的失败）、主机超过 5 分钟没有心跳、启用的项目超过 2 个全量周期没有成功备份（暂停调度的主机不告警）。主机恢复在线、项目恢复成功备份时也会通知。发送失败时下一分钟重试，设置页显示最近一次错误
- 消息使用企业微信 markdown 格式，超过 4096 字节时截断。填写“平台地址”后，消息中会附上平台和任务详情的链接。错误信息中的密码和 token 会先屏蔽
- webhook 地址中的 key 用 `master.key` 加密后保存在 `settings` 表中，页面只显示末 4 位；修改和删除都记入审计日志
- 需要 backup-server 能访问 `qyapi.weixin.qq.com`，走代理时设置 `HTTPS_PROXY`

### 用户与 Windows AD 登录

用户分为管理员和普通用户：普通用户只读，管理操作（立即执行、取消、项目和主机管理、注册 token、用户管理、审计日志、AI API key、企业微信设置）只限管理员。

在 `server.yaml` 的 `ldap` 段启用后（见 `deploy/server.yaml.example`），登录页的同一个表单也接受域账号（`jdoe`、`DOMAIN\jdoe`、UPN 或邮箱）：

- 本地账号始终用本地密码登录；其他用户名到 AD 认证（服务账号搜索用户，再用用户 DN 和密码 bind）
- 域账号首次登录时自动创建为普通用户（用户名为小写的 `sAMAccountName`），之后每次登录同步显示名、邮箱和 DN；由管理员在“设置 → 用户管理”中提升为管理员
- 与本地账号同名的域账号、AD 中已禁用的账号、在平台上被禁用的账号都不能登录；域账号的密码只能在 AD 中修改
- 凭据错误统一返回 401，DC 不可达或服务账号 bind 失败返回 503（本地账号不受影响）；沿用登录限流，日志不记录密码
- 服务账号密码来自 `bind_password_file` 或环境变量 `BACKUP_LDAP_BIND_PASSWORD`，缺失时 server 拒绝启动；`encryption: plain` 会明文传输密码，每次启动打 warn

## 开发

需要 Go 1.27+ 和 zstd（测试中假的 podman 直接在本机执行容器内命令）。

backup-server 的存储测试需要 PostgreSQL：设置 `BACKUP_TEST_DATABASE_URL` 为一个可以建库的账号，每个测试会创建并删除独立的临时库；未设置时这些测试跳过。

```bash
export BACKUP_TEST_DATABASE_URL='postgres://localhost:5432/postgres?sslmode=disable'
```

Windows AD 集成测试（`internal/ldapauth` 的 `TestDirectory`）默认跳过，设置以下变量指向测试 DC 后运行。它会用错误密码尝试一次，注意 AD 的账号锁定策略：

```bash
export BACKUP_TEST_LDAP_HOST=10.60.1.248 BACKUP_TEST_LDAP_ENCRYPTION=plain   # PORT、INSECURE=1 可选
export BACKUP_TEST_LDAP_BIND_DN='CN=LDAP Bind,CN=Users,DC=ideawise,DC=24z,DC=de' BACKUP_TEST_LDAP_BIND_PASSWORD='...'
export BACKUP_TEST_LDAP_BASE_DN='CN=Users,DC=ideawise,DC=24z,DC=de' BACKUP_TEST_LDAP_USER=jdoe BACKUP_TEST_LDAP_PASSWORD='...'
go test -run TestDirectory -v ./internal/ldapauth/
```

```bash
make test      # go test -race ./...
make vet
make build     # 构建前端并嵌入 backup-server，输出到 bin/，默认 linux/amd64
make build-go  # 只构建 Go（不含前端；server 会提示 UI 未构建）
```

前端在 `web/`（Vue 3 + Element Plus + ECharts，需要 Node 24+）：

```bash
cd web && npm ci
BACKUP_SERVER=https://127.0.0.1:8443 npm run dev   # Vite 开发服务器，/api 代理到本地 backup-server
npm run build                                       # 输出到 web/dist，由 backup-server embed
```

## 开发流程

PRD → GitHub Issue → PR：每个 Issue 一个分支（`feat/<issue>-<name>`），PR 描述写 `Closes #<issue>`，CI 通过后 squash 合并。
