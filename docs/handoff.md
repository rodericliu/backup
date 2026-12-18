# 交接文档

更新时间：2026-12-18（`main` 在 `9a6ec93`）

需求以 [PRD](prd.md) 为准，部署见 [deploy-podman.md](deploy-podman.md)，开发与使用见 [README](../README.md)。

## 1. 当前进度

| 阶段（PRD §12） | 状态 |
|---|---|
| P0 验证 | 未关闭：#1（开启 bitmap、备份账号、手动恢复演练） |
| P1 agent 核心、P2 server、P3 前端 | 已完成 |
| P4 上线 | 未开始：#32 esh-01 接入 5 个项目、#33 inx-01 重装后接入、#34 完整恢复演练 |
| P5 企业微信 | 未开始：#35 日报、#36 实时告警 |
| 新增需求 #73–#76 | 已合并，**尚未部署** |

## 2. 最近完成：#73–#76（2026-12-18 合并）

| Issue | PR | 提交 | 内容 |
|---|---|---|---|
| #73 用户角色 | #77 | `4b61afe` | 管理员 / 普通用户，普通用户只读（PRD U-4）；迁移 0003，已有用户都成为管理员 |
| #74 Windows AD 登录 | #78 | `855ffa9` | `ldap.enabled` 后登录页接受域账号，首次登录建为普通用户（PRD U-10） |
| #75 个人 API token | #79 | `f5ce7e4` | 设置页「API token」，`bk_` 前缀，数据库只存哈希；迁移 0004 `api_tokens`（PRD U-11） |
| #76 MCP 接口 | #80 | `9a6ec93` | `POST /mcp`，与 AI 助手共用 10 个只读工具，新增 `list_chains`、`job_events`（PRD U-12、§8.3） |

另外顺带修复：`go.sum` 补全（CI 的 `go mod tidy` 检查）；`TestAssistantChat` 偶发失败（fake model 重新编码 input 导致键顺序随机）。

## 3. 部署 #73–#76 的待办

1. 重新构建并推送 `backup-server`、`backup-web` 镜像（nginx 配置在 `backup-web` 镜像里），重启 pod。迁移 0003、0004 在 server 启动时自动执行。
2. `server.yaml`：
   - 需要 AD 登录时配置 `ldap` 段，服务账号密码放 `bind_password_file`（chmod 600）或 `BACKUP_LDAP_BIND_PASSWORD`；先用 `backup-server check` 校验。
   - 需要 MCP 时设置 `mcp.enabled: true`（关闭时 `/mcp` 返回 404，设置页不显示 API token）。
3. nginx 已在 `deploy/nginx/backup.conf` 加了 `location = /mcp`，确认部署的配置是新版本。
4. **#76 最后一条验收未做**：生成 API token 后用 Claude Code 或 opencode 实际连接，能列出工具并查到 ideawise 环境的数据。命令见 README「MCP 接口」。
5. 升级后，原有账号都是管理员；按需在「设置 → 用户管理」调整角色。

## 4. 遗留问题与注意事项

- **`docs/deploy-podman.md` 有未提交的本地改动**（server 内部 IP 改为 `10.20.11.143`、防火墙网段注释），由维护人确认后提交。同时文中「nginx 转发 `/api/` 和 `/healthz`」两处要补上 `/mcp`。
- **经 nginx 访问时 client IP 都是 127.0.0.1（待核实，未修）**：`clientIP` 只读 `RemoteAddr`，不看 nginx 设置的 `X-Forwarded-For`。影响：审计日志的 IP 都是 127.0.0.1；登录限流按 IP 计数时所有人共用一个 key，15 分钟内任意 5 次失败登录会让所有人都登不上。建议只信任来自 127.0.0.1 的 `X-Forwarded-For`。
- MCP 只实现了带 `initialize` 握手的协议版本（2025-03-26 至 2025-11-25）。2026-07-28 起的新版协议取消了握手，新版客户端收到我们的 400 后会按规范退回 `initialize`；若某个客户端连不上，先看它是否支持回退。
- `mcp.enabled: false` 时只隐藏设置页的 API token 标签，`/api/v1/api-tokens` 接口仍可用（已有 token 仍可吊销）。
- 过期和已吊销的 API token 不会自动清理，只是不显示；数量很小，暂不处理。
- MCP 工具调用不记审计，只在 server 日志记 `mcp tool call`（用户、工具、耗时、是否出错）。
- 远程仓库保留了 `feat/73-roles` 至 `feat/76-mcp` 分支（与其他旧功能分支一致）；其中 `feat/73-roles` 指向合并前的旧提交，可以删除。

## 5. 开发约定与经验

- 流程：PRD → Issue → 分支 `feat/<issue>-<name>` → PR（`Closes #<issue>`）→ CI 通过后 squash 合并。
- 叠加的 PR（后一个以前一个分支为目标）：合并前一个时**不要删除它的分支**，否则 GitHub 会直接关闭后一个 PR。正确做法：合并后把下一个 PR 的目标改成 `main`，再把分支 `git rebase --onto origin/main <旧的上一个提交>` 后强制推送。`Closes #N` 只在合并到 `main` 时生效。
- CI（`.github/workflows/ci.yml`）会检查 `go mod tidy` 无改动，加依赖后记得 tidy。
- 本机测试：`BACKUP_TEST_DATABASE_URL='postgres://roderic@localhost:5432/postgres?sslmode=disable' make test`；未设置时存储相关测试会跳过。前端用 `cd web && npm run build`（含类型检查）。
- 新增迁移后要同步修改 `internal/store/store_test.go` 里 `TestMigrate` 期望的版本号（当前为 4）。

## 6. 关键代码位置（#73–#76）

| 位置 | 说明 |
|---|---|
| `internal/server/server.go` | 路由；`adminAPI` 注册只限管理员的接口，`TestAdminRoutes` 列出全部 |
| `internal/server/auth.go`、`ldap.go`、`internal/ldapauth/` | 登录、session、AD 认证 |
| `internal/server/apitokens.go`、`internal/store/apitokens.go` | API token 接口、`requireAPIToken` 中间件 |
| `internal/server/mcp.go` | MCP 传输与 JSON-RPC 方法 |
| `internal/server/assistant_tools.go` | AI 助手和 MCP 共用的只读工具 |
| `internal/server/assistant/assistant.go` | `RunTool`：执行工具、超时、结果大小限制 |
| `web/src/views/settings/ApiTokensPanel.vue`、`web/src/components/McpClientConfig.vue` | API token 页面、客户端配置示例 |
