# new-agent 中文部署指南（Alpine Linux ARM64 / Raspberry Pi 5 2GB）

本指南面向 **Raspberry Pi 5（2GB RAM，ARM64 / aarch64）** 上的 **Alpine Linux（OpenRC）** 生产与个人主机部署。

> **重要提醒**：请勿在 2GB 内存的树莓派上本地编译 Go/Node 工程，请直接使用 GitHub Releases（或 GitHub Actions 产物）发布的静态 ARM64 发布包。

## 1. 环境前置条件

- 架构：`aarch64`（`uname -m` 输出 `aarch64`）
- 操作系统：Alpine Linux（带 OpenRC，`rc-service` / `rc-update`）
- 可选工具：`sqlite3`（用于在线热备份 `.backup`）、`curl` 或 `wget`（用于升级健康检查）、`python3`（仅在运行 `benchmark-pi5.sh` 基准测试时需要）

## 2. 下载并校验发布包

从 GitHub Releases 下载对应版本的发布包与 `SHA256SUMS`：

```sh
# 校验 SHA-256 摘要（必须通过再继续）
sha256sum -c SHA256SUMS

# 解压发布包
tar -xzf new-agent-vX.Y.Z-linux-arm64.tar.gz
cd new-agent-vX.Y.Z-linux-arm64
```

## 3. 安全安装（幂等、带回滚、不删用户数据）

先执行 `--dry-run` 预演检查：

```sh
sh deploy/scripts/install-alpine-arm64.sh --dry-run
```

确认无误后以 root 执行安装：

```sh
doas sh deploy/scripts/install-alpine-arm64.sh
```

安装脚本会自动完成：
1. 校验 CPU 架构为 `aarch64`、root 权限以及二进制 `SHA256SUMS` 校验和。
2. 在覆盖已有文件前自动备份旧二进制、配置和 SQLite 数据库到 `/var/backups/new-agent/install-<timestamp>`，任何步骤失败都会自动回滚。
3. 幂等创建最小权限系统用户 `newagent:newagent` 以及目录：
   - `/etc/new-agent`（`0750`）
   - `/etc/new-agent/new-agent.env`（**强制 `0600`，`root:root`**；若已存在则保留原文件）
   - `/var/lib/new-agent/data`（`0750`，`newagent:newagent`）
   - `/var/lib/new-agent/workspace`（`0750`，`newagent:newagent`）
   - `/var/log/new-agent`（`0750`，`newagent:newagent`）
4. 安装 `/usr/local/bin/new-agent`（`0755`）与 OpenRC 服务脚本 `/etc/init.d/new-agent`。

## 4. 配置密钥与模型协议（严格 `0600`）

编辑 `/etc/new-agent/new-agent.env`：

```sh
doas chmod 0600 /etc/new-agent/new-agent.env
doas vi /etc/new-agent/new-agent.env
```

关键配置建议：

- **Web 登录配对码与签名密钥**：
  - 设置 `NEW_AGENT_PAIRING_CODE` 与 64 位十六进制 `NEW_AGENT_AUTH_SECRET`。
  - 正常启动日志**不会打印**配对码、OTP 或 Token；若留空由系统首次自动生成，配对码会以 `0600` 权限写入 `/var/lib/new-agent/data/pairing.code`。
- **OpenAI 官方 GPT-6 Luna（推荐原生 Responses API）**：
  ```sh
  NEW_AGENT_PROVIDER=openai
  NEW_AGENT_PROVIDER_PROTOCOL=auto        # 对 OpenAI gpt-6-luna 自动使用 /v1/responses
  NEW_AGENT_BASE_URL=https://api.openai.com/v1
  NEW_AGENT_MODEL=gpt-6-luna
  NEW_AGENT_REASONING_EFFORT=medium       # 可选 none/low/medium/high/xhigh/max
  NEW_AGENT_API_KEY=sk-...
  ```
- **第三方 OpenAI 兼容代理或本地推理服务**：
  - 使用 `NEW_AGENT_PROVIDER=openai-compatible` 和对应 `NEW_AGENT_BASE_URL`，系统**不会**向非 OpenAI 兼容服务发送 OpenAI 专属的 `reasoning` / `reasoning_effort` 参数。
  - **来源隔离（Origin Isolation）**：在 Web 设置中切换 `Base URL` 时，系统绝不会把旧来源（或环境变量中绑定到 `api.openai.com` 的密钥）复用到新代理地址。
- **并发与 2GB 内存限制**：
  ```sh
  NEW_AGENT_MAX_TURNS=2
  NEW_AGENT_MAX_HEAVY_TOOLS=1
  NEW_AGENT_MAX_MCP_SERVERS=4
  ```
- **工具审批（M4）与内存隔离**：
  - 默认 `NEW_AGENT_TOOL_REVIEW_MODE=review`（对 `exec_cmd` / `browser_interact` 强制失败关闭审查）；需配置 `NEW_AGENT_REVIEW_API_KEY`（或 `OPENAI_API_KEY`）。
  - 默认 `NEW_AGENT_ALLOW_SHARED_GLOBAL_MEMORY=false`，各会话记忆严格隔离，防止跨会话泄露。
- **OpenRC 权限强制校验**：
  - `/etc/init.d/new-agent` 在 `start_pre()` 会校验 `/etc/new-agent/new-agent.env` 必须为**非符号链接常规文件、`root:root` 属主、精确 `0600` 权限**（且父目录由 `root` 拥有、不可组写/全局写），不符合要求将直接拒绝启动，避免提权风险。

启动与查看状态：

```sh
doas rc-service new-agent start
doas rc-service new-agent status
```

## 5. 安全升级与自动回滚

下载新版本发布包并校验 `SHA256SUMS` 后，运行升级脚本：

```sh
# 预演
sh deploy/scripts/upgrade-alpine-arm64.sh --dry-run

# 正式升级（自动备份二进制/配置/SQLite，重启后探测 /api/health，失败自动回滚）
doas sh deploy/scripts/upgrade-alpine-arm64.sh \
  --binary ./bin/new-agent-linux-arm64 \
  --checksums ./SHA256SUMS
```

## 6. 备份与恢复

使用独立备份脚本或升级自动产生的备份目录进行恢复（强制要求安装 `sqlite3`，使用在线 `.backup` API 与 `PRAGMA integrity_check`，禁止在 WAL 可能活跃时直接 `cp` 主库文件）：

```sh
# 预演恢复（严格校验 SHA256SUMS 含 agent.db、完整性校验与活跃进程检查）
sh deploy/scripts/restore-alpine-arm64.sh \
  --backup-dir /var/backups/new-agent/upgrade-YYYYMMDDTHHMMSSZ \
  --dry-run

# 正式恢复数据库（可选加 --restore-env 同时恢复 0600 配置文件）
doas sh deploy/scripts/restore-alpine-arm64.sh \
  --backup-dir /var/backups/new-agent/upgrade-YYYYMMDDTHHMMSSZ
```

恢复使用同文件系统原子替换和带版本及校验和的阶段日志。root 的控制目录为 `/var/lib/new-agent-restore`，非 root 管理员使用 `$HOME/.new-agent-restore`。恢复时应使用同一管理员账户、脚本和目标路径。阶段依次为 `PREPARE → SWAPPING → VERIFYING → COMMITTED → CLEANUP`。
1. **准备阶段（`PREPARE`）**：获取独占 `${DATA_DIR}/.maintenance.lock`（OpenRC `start_pre()` 检测到该锁将拒绝重启服务）、校验活跃进程、将现有 DB/artifacts/skills/env 快照并将数据库、附件、技能、环境配置在各自的暂存目录校验，归档在其专用目录内解压并检查 `PRAGMA integrity_check`；进入替换前再次校验活跃进程并重检 live 库是否相对快照发生并发写入漂移——若检测到并发写入或归档损坏，立即拒绝替换且**不触碰**正式 DB/WAL/SHM/附件/技能/配置。
2. **原子替换与校验阶段（`SWAPPING` / `VERIFYING`）**：捕获 `SIGINT`/`SIGTERM` 并立即中止后续替换步骤；通过同文件系统 `mv` 将原 DB、`-wal`/`-shm` 伴随文件、`artifacts/`、`skills/`保存至 `.restore-state/orig/`，可选的 `new-agent.env` 也保留原始副本，再原子迁入已校验的候选文件并保持原有权限/属主；随后执行 `PRAGMA integrity_check` 并写入 `COMMITTED` 后清理锁与临时目录。
3. **崩溃与异常中止恢复（`SIGKILL` / 断电）**：若恢复进程在 `SWAPPING`/`VERIFYING` 阶段被 `SIGKILL` 强杀或宿主机断电，重新执行恢复或运行幂等恢复命令即可根据持久化日志与磁盘实际文件自动回滚原状态：
```sh
# 仅恢复中断的备份回滚（幂等）
doas sh deploy/scripts/restore-alpine-arm64.sh --recover
# 或使用通用脚本
sh deploy/scripts/backup-restore.sh --data-dir /var/lib/new-agent/data recover
```
若检测到磁盘状态存在歧义（例如日志标记原有 DB 存在但正式库与 `orig/agent.db` 均缺失），脚本严格 **fail-closed**：绝不创建空库，保留 `.maintenance.lock`、`.restore-state/` 与安全快照目录，并输出人工排障与恢复指令。
> 边界说明：`/proc` 与 `fuser` 检查为时点检查，并非内核级排他锁；运维恢复时应确保无未受管外部进程访问 `NEW_AGENT_DATA_DIR`。

### 数据库升级说明（v9 → v10）

升级启动时自动执行前向 SQLite 迁移 `v10`（`task_tree_budget_ledger_memory_migrations_and_message_index`）：
- 新增 `task_budget_ledgers`、`task_budget_entries`（持久化父子任务树共享预算与预留账本）与 `memory_migrations`（历史隔离记忆迁移审计与撤销/改派记录）。
- 新增 `messages(session_id, created_at DESC, id DESC)` 索引，将历史 `messages.created_at` 统一回填为 30 字符定宽 UTC `RFC3339Nano`（`...SS.nnnnnnnnnZ`），并附加 `AFTER INSERT` 归一化触发器以修复变宽时间字符串排序问题。
- 所有变更均为纯前向增量迁移，兼容既有数据与会话，无需人工手工改表；仍建议升级前保留最新 WAL 在线快照。

## 7. 安全卸载（默认保留全部用户数据）

```sh
# 仅停止并移除服务与二进制，保留 /var/lib/new-agent 和 /etc/new-agent
doas sh deploy/scripts/uninstall-alpine-arm64.sh

# 仅在明确需要清空所有数据与配置时，才同时传递两个确认参数：
doas sh deploy/scripts/uninstall-alpine-arm64.sh --purge-data --confirm-purge
```

## 8. 树莓派 5 资源与性能基准测试

无需真实 API Key 即可在目标树莓派上运行本地合成基准测试（测量进程峰值 RSS `VmHWM`、端到端耗时和吞吐）：

```sh
sh deploy/scripts/benchmark-pi5.sh \
  --binary /usr/local/bin/new-agent \
  --workload synthetic \
  --tasks 20 \
  --concurrency 2 \
  --output pi5-bench-synthetic.json
```

> **说明**：`--workload synthetic` 使用本地 Python Mock SSE 模型，仅衡量本机二进制、SQLite WAL、SSE 解码与证据门控开销，**不代表真实外部 LLM 延迟或生产网络表现**。若要测试真实上游，请使用 `--workload live --provider-url ... --model ...` 并通过环境变量提供 `NEW_AGENT_API_KEY`。

## 9. 尚未在实机/真实外部服务完成的验证项

- 真实 OpenAI Responses API / Decisions API 密钥实测
- 真实 Telegram Bot Token 与私聊实测
- 树莓派 5 2GB 实体机上的 OpenRC 启停、升级回滚及真实硬件 RSS/延迟压测
- 浏览器子资源出站代理隔离（SSRF / DNS Rebinding 的浏览器侧网络层隔离）
