---
name: remote-linux-mcp
description: 安装、配置并使用 Remote MCP Go（Windows 本机桌面应用与 MCP daemon，通过直连、跳板隧道或 hop 访问远端 Linux 节点与容器）。当用户要启动服务、编辑 config.toml、增改节点或白名单、接入 Claude Code / Codex、管理服务端 Skills 或排查连接故障时使用。
---

# Remote MCP Go：部署、配置与使用指南

Remote MCP Go 是运行在 **Windows 本机**的 MCP 服务端与桌面应用（Go 原生构建，单文件零运行时依赖），在回环地址（默认 `http://127.0.0.1:8765/mcp`，通过 `start-app.bat` 并行验收时默认 `http://127.0.0.1:8766/mcp`）通过 Streamable HTTP 为 Claude Code / Codex 提供远端 Linux 操作工具与 MCP Skills 扩展。

## 架构与三种路由模式

- **跳板隧道（`via = "bastion"`，默认）**：本机维护到跳板机的常驻 SSH 连接（支持密钥、密码与 TOTP/OTP），再经由跳板机隧道直连目标节点，支持 SFTP 原子文件读写与命令执行。
- **经跳板代跑（`via = "hop"`）**：目标机仅允许从跳板机免密 SSH（私钥保存在跳板机上），由跳板机以 `ssh -o BatchMode=yes` 代跑命令，可选进入目标机上的 Docker 容器（`container` / `container_user`）。
- **本机直连（`via = "direct"`）**：直接连接 `address:port`，支持密钥/OpenSSH 证书或密码认证，不经过跳板机。
- 跳板机和目标机上**无需安装任何服务端程序**，只需配置好 SSH 登录权限。

## 必须遵守的安全规则

- `config.toml` 包含真实账号、密钥路径或密码，已被 `.gitignore` 排除。**严禁提交 `config.toml`，严禁在对话、日志或命令参数中回显密码**。
- `default_cwd` 及所有远端工具路径均为 Linux 路径（容器节点为容器内路径）；仅 `key`、`cert`、`known_hosts`、`audit_log`、`skills.dirs` 为本机 Windows 路径（建议统一使用正斜杠 `/`）。
- 跳板机 TOTP / 密码以及未写入配置的节点密码默认在本地桌面弹窗或本地终端交互输入；仅当用户主动开启**远程认证模式**（`[daemon] remote_auth = true` 或桌面端勾选「远程认证模式」）时，才允许向用户索取实时一次性动态码并通过 `authenticate_bastion` 提交（严禁通过对话传输静态密码）。
- 当工具返回 **结果未知**（例如命令执行中途断线或取消）时，**不要盲目重试写入或变更命令**，先使用只读命令核查远端实际状态。

## 1. 启动与构建

### 桌面应用（推荐，无黑窗）

在仓库根目录双击或运行 `start-app.bat`：

```powershell
.\start-app.bat
.\start-app.bat 'C:\path\to\config.toml'
.\start-app.bat 'C:\path\to\config.toml' 127.0.0.1:8766 -autostart=false
```

- `start-app.bat` 自动使用 `-ldflags "-H=windowsgui"` 编译 `.build\remote-mcp-desktop.exe` 并以后台独立进程启动桌面窗口，**不会残留黑色 cmd / PowerShell 窗口**。
- 省略第一个参数时优先读取同目录 `config.toml`，不存在时回退到 `config.example.toml`；省略第二个监听地址参数时直接使用配置中的 `[daemon].port`（默认 `8765`）。
- 桌面窗口打开后**默认自动启动 MCP 服务**（传 `-autostart=false` 可仅打开窗口，再从 **服务 → 启动服务** 手动启动）；可通过 **工具 → 修改监听端口…** 快捷改端口并重启，以及 **工具 → 安装到 Claude Code / Codex / Antigravity / 一键安装到全部客户端** 自动写入客户端全局 MCP 配置。
- 桌面端内置图形化 **配置编辑**（表单 + 原始 TOML）、**Skills 管理**（即时生效）、**节点测试 / 重连**、**检查 MCP 接入** 以及系统托盘常驻。

### 独立可执行文件与命令行模式

```powershell
# 构建无黑窗独立桌面程序
go build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o remote-mcp-go.exe .
.\remote-mcp-go.exe -desktop -config config.toml -autostart

# 命令行模式（省略 -listen 时使用 TOML 中的 [daemon].port，默认 8765）
go run -mod=readonly . -config config.toml -listen 127.0.0.1:8765
```

常用启动参数：`-config`（配置文件）、`-listen`（`127.0.0.1:PORT`）、`-desktop`（桌面窗口）、`-autostart`（打开桌面后自动启动服务，默认 `true`，传 `-autostart=false` 关闭）、`-lazy`（按需建连，跳过启动预热）、`-timeout`（默认远端超时，默认 `60s`）。

## 2. 配置 `config.toml`

没有 `config.toml` 时先复制模板 `config.example.toml`，或在桌面菜单 **配置 → 配置编辑…** 中以表单维护（保存时自动将旧文件原子备份为 `config.toml.bak`）。

| 配置段 / 字段 | 说明 |
| --- | --- |
| `[daemon] port` | 本地监听端口（默认 `8765`，仅绑定 `127.0.0.1`；改后需重启） |
| `[daemon] audit_log` | 审计日志 JSONL 路径，留空关闭（不记录密码） |
| `[daemon] connect_timeout` | 目标机建连与通道打开超时（秒，默认 `20`） |
| `[daemon] heartbeat_interval` | 跳板机应用层心跳间隔（秒，默认 `60`，`0` 关闭）；只复用现有连接，不触发弹窗 |
| `[daemon] remote_auth` | 远程认证模式（默认 `false`；支持桌面端实时切换与热重载）；开启后跳板机断线不再阻塞弹本地窗口，改由 MCP `authenticate_bastion` 提交用户实时一次性动态码 |
| `[bastion]` 或 `[bastion.<名>]` | 支持单跳板机或多跳板机：`host`、`port`（默认 `22`）、`user`、`auth`（`key`/`password`）、`key`、`password`、`known_hosts`、`keepalive_interval`（默认 `15`）、`keepalive_count_max`（默认 `8`） |
| `[hosts] allowed` | `fnmatch` 节点白名单：留空或省略（`[]`）表示**全部拒绝**，`["*"]` 表示**全部放行** |
| `[host.<别名>] via` | `"bastion"`（默认）、`"hop"` 或 `"direct"`；节点别名不能以 `-` 开头 |
| `bastion` | 多跳板机时 `bastion`/`hop` 节点必须指定所属跳板机名称 |
| `access` | `"full"`（默认，允许 `exec`/`write_file`/`edit_file`）或 `"read_only"`（仅允许读文件、搜索） |
| `user` / `address` / `port` | `direct` 必填 `user` 与 `address`；`bastion` 省略 `address` 时默认使用别名；`hop` 的 `user`/`port` 传给跳板机 `ssh` |
| `auth` / `key` / `cert` / `password` / `known_hosts` | 仅 `direct` / `bastion` 使用；配置 `known_hosts` 后严格校验主机密钥 |
| `node` / `container` / `container_user` | 仅 `hop` 使用：`node` 为跳板机 SSH 目标（省略取别名）；设 `container` 后以 `docker exec -i [-u <container_user>]` 在容器内执行 |
| `default_cwd` | 远端默认工作目录，相对路径以此为基准 |
| `[skills]` | `enabled`、`include_bundled`、`dirs`、`core`（首屏核心技能列表）、`list_mode`（`auto`/`core`/`all`）、`[[skills.sources]]`（`dir`、`readonly` 默认 `true`、`include` 白名单、`domain` 领域标签）、`ttl_ms`、`cache_scope`、`page_size` |
| `[jobs]` | `remote_state_dir`（远端任务状态目录覆盖，默认 `${XDG_STATE_HOME:-$HOME/.local/state}/remote-mcp-jobs`）、`summary_path`（本地 `run-summary.md/.json` 路径覆盖） |

### 四种节点示例

```toml
# 1. 跳板隧道节点
[host.dev1]
via         = "bastion"
access      = "full"
user        = "<远端用户名>"
default_cwd = "<远端家目录>"

# 2. hop 节点（目标机密钥仅在跳板机上）
[host.gpu01]
via         = "hop"
access      = "read_only"
user        = "<远端用户名>"
default_cwd = "<远端家目录>"

# 3. hop + Docker 容器节点
[host.gpu01-ctr]
via            = "hop"
node           = "gpu01"
user           = "<远端用户名>"
container      = "<容器名>"
container_user = "root"
access         = "full"
default_cwd    = "/workspace"

# 4. 本机直连节点
[host.lab-direct]
via         = "direct"
address     = "192.168.10.23"
port        = 22
user        = "<远端用户名>"
auth        = "key"
key         = "C:/Users/<本机用户名>/.ssh/id_ed25519"
known_hosts = "C:/Users/<本机用户名>/.ssh/known_hosts"
access      = "full"
default_cwd = "<远端家目录>"
```

## 3. 接入 Claude Code、Codex 与 Antigravity

在桌面菜单 **工具** 中可直接点击 **安装到 Claude Code**、**安装到 Codex**、**安装到 Antigravity** 或 **一键安装到全部客户端**（自动写入全局配置并备份 `.bak`），也可以用命令行快捷参数：

```powershell
# 修改监听端口并一键安装到全部客户端
.\remote-mcp-go.exe -config config.toml -set-port 8765 -install-client all

# 或分别指定客户端（claude / codex / antigravity / all）
.\remote-mcp-go.exe -config config.toml -install-client antigravity
```

也可手动注册（端口以实际监听地址为准）：

```powershell
# Claude Code
claude mcp add --transport http --scope user remote-linux http://127.0.0.1:8765/mcp

# Codex
codex mcp add remote-linux --url http://127.0.0.1:8765/mcp
```

接入后先调用 `list_hosts` 核对跳板机状态、白名单、节点别名与读写权限。

## 4. MCP 工具速查

相对路径均以目标节点的 `default_cwd` 为基准，支持 `~` 与 `~/...`。输出统一按 30,000 字符截断。

| 工具 | 权限要求 | 参数与行为 |
| --- | --- | --- |
| `list_hosts` | 无 | 列出跳板机状态、白名单、所有节点路由、认证方式、权限与连接状态 |
| `fleet_status` | 无（只读） | `hosts?, refresh=false, include_processes=false`；按物理宿主机归一化展示 GPU/DCU 显存、进程归属、租约状态（`managed_job_id`/`lease_state`）与新鲜度（`known`/`stale`/`error`/`never_polled`）；`vram_low_heuristic` 仅供观测，不得直接抢占 |
| `job_start` | `full`（物理机） | 单机受管 Docker 任务：`host, image, command, gpu_ids, ttl_seconds=3600, owner?, ports?, gpu_mode?, docker_args?, auto_cleanup_on_exit=true, question?, baseline?, stop_condition?, result_path?`；先 `flock` 占卡租约与挂远端 TTL 兜底再启专属容器，自动更新 `run-summary` |
| `job_status` | 物理机 | `host, job_id`；查询容器实时状态、断连恢复不重跑、退出/超时触发定向释卡三重验收并更新 `run-summary` |
| `job_tail` | 物理机 | `host, job_id, lines=100`（1–1000）；查看任务容器或落盘日志尾部 |
| `job_stop` | `full`（物理机） | `host, job_id, reason?`；严格核验 `container_id + StartedAt` 后停服，执行定向释卡三重断言，失败落入 `cleanup_pending` 绝不假标空闲 |
| `job_list` | 物理机 | `host?, include_finished=false`；列出在跑或全部受管任务与租约 |
| `find_skills` | 无（只读） | `query, domain?`；按中英文关键词与领域检索全量 Skills 目录（最多返回 5 条摘要与 URI，正文仍走 `read_resource`），并报告同名冲突 |
| `read_file` | `read_only` / `full` | `host, path, offset=1, limit=2000`；带行号读取，支持任意大 `offset`，`limit` 上限 2,000 行；超过 1 MiB 自动改由远端 `awk` 读取 |
| `grep` | `read_only` / `full` | `host, pattern, path=".", glob="", context=0`；优先使用 `rg`，无 `rg` 时回退 `grep -rnE` |
| `glob_files` | `read_only` / `full` | `host, pattern, base="."`；支持 `**`，最多返回 200 条 |
| `exec` | `full` | `host, command, cwd="", timeout=60`（1–86400 秒）；超时自动终止远端进程 |
| `write_file` | `full` | `host, path, content`；原子写入，保留原权限并跟随软链接（兼容 BusyBox/Alpine） |
| `edit_file` | `full` | `host, path, old_str, new_str, replace_all=false`；精确匹配替换（单文件编辑上限 32 MiB） |
| `authenticate_bastion` | 无（需开启远程认证模式） | `code, bastion=""`；仅在开启远程认证模式时可用，用用户实时提供的一次性动态码立即拨号认证跳板机（动态码不落盘、不写入审计日志） |
| `reload_config` | 无 | 热更新 `[host.*]`、`[hosts]`、`[skills]` 与 `[daemon] remote_auth`；其它 `[daemon]` / `[bastion]` 变更会提示需要重启 |
| `reset_connections` | 无 | 关闭全部缓存 SSH 连接并清除拒绝/冷却状态，下次调用按需重连 |

## 5. 常见故障排查

| 现象 | 排查与处理 |
| --- | --- |
| MCP 接入失败或客户端连不上 | 确认服务已启动且端口一致；桌面端点 **工具 → 检查 MCP 接入**（已绕过 `HTTP_PROXY`） |
| 取消密码/验证码弹窗后不再弹窗 | 取消或留空输入会进入 10 分钟防骚扰冷却；在桌面菜单点 **服务 → 重新连接节点** 或节点 **重连选中** 可立即重试 |
| 密码节点输错一次密码 | 交互输入的密码允许连续重试 3 次后才锁定；配置文件中写死的密码拒登 1 次即锁定，防止误锁账号 |
| `host is read-only` | 节点 `access = "read_only"` 仅开放只读工具，需改为 `full` 后 `reload_config` |
| `not in the allowed list` | 将节点加入 `[hosts] allowed`（或关闭白名单）后调用 `reload_config` |
| `hop` 节点报 `ssh to <节点> on the bastion failed` | 在跳板机手动运行 `ssh -o BatchMode=yes <节点> hostname`，检查跳板机私钥、`authorized_keys` 及 `known_hosts` |
| 连接空闲后断线或需要重新验证 | 查看桌面日志中的 `SSH 连接已断开 (存活 ..., 空闲 ...)` 与断线原因提示；系统已对目标机与跳板机同时启用 keepalive，并在空闲超过 120 秒复用前做存活探测 |
| 批量配置 SSH 公钥 | 使用独立工具 `go run ./cmd/setup-ssh-keys nodes.yaml --only <节点>` 安装公钥并校验 SHA-256 主机密钥指纹 |
