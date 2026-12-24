# 部署、首次启动与 `config.toml` 配置参考

## 1. 首次启动与桌面构建

在仓库根目录双击或运行 `start-app.bat`（自动检测 Go 1.25+ 并以 `-ldflags "-H=windowsgui"` 无黑窗启动）：

```powershell
.\start-app.bat
.\start-app.bat 'C:\path\to\config.toml'
.\start-app.bat 'C:\path\to\config.toml' 127.0.0.1:8765 -autostart=false
```

- **首次运行防误改模板**：若同目录尚无 `config.toml`，`start-app.bat` 会以 `-autostart=false` 打开桌面窗口；桌面「配置编辑」以 `config.example.toml` 作为只读模板载入，保存时自动写入独立的 `config.toml`，**绝不回写覆盖 Git 跟踪的示例文件**。
- 省略监听地址时使用 `[daemon].port`（默认 `8765`，仅绑定 `127.0.0.1`）。
- 桌面端顶部直观汇总已连接节点、待认证节点、运行中受管任务与待清理任务；可通过 **工具 → 安装到 Claude Code / Codex / Antigravity / 一键安装到全部客户端** 自动写入客户端 MCP 配置。

命令行与独立二进制：

```powershell
go build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o remote-mcp-go.exe .
.\remote-mcp-go.exe -desktop -config config.toml -autostart
go run -mod=readonly . -config config.toml -listen 127.0.0.1:8765
.\remote-mcp-go.exe -config config.toml -set-port 8765 -install-client all
```

常用参数：`-config`、`-listen`（`127.0.0.1:PORT`）、`-desktop`、`-autostart`（默认 `true`）、`-lazy`（按需建连，跳过预热与首轮查卡，此时 `fleet_status` 初始返回 `state="never_polled"`）、`-timeout`（默认 `60s`）。

手动接入客户端（以实际端口为准）：

```powershell
claude mcp add --transport http --scope user remote-linux http://127.0.0.1:8765/mcp
codex mcp add remote-linux --url http://127.0.0.1:8765/mcp
```

## 2. 三种 SSH 路由模式

- **`via = "bastion"`（默认，跳板隧道）**：维护到跳板机的常驻 SSH 连接，再隧道直连目标机，支持 SFTP 原子文件读写与命令执行。
- **`via = "hop"`（经跳板代跑）**：由跳板机以 `ssh -o BatchMode=yes` 免密登录目标机，可选进入指定 Docker 容器（`container` / `container_user`）。注意：`job_*` 受管任务必须指向宿主机别名而非容器别名。
- **`via = "direct"`（本机直连）**：直接连接 `address:port`，支持密钥/证书或密码认证。

## 3. 路径归属与 `config.toml` 字段说明

- **远端 Linux 路径**：`default_cwd`、`[jobs].remote_state_dir` 及所有远端工具参数路径。
- **本机 Windows 路径**（建议统一正斜杠 `/`）：`key`、`cert`、`known_hosts`、`audit_log`、`skills.dirs`、`skills.sources[].dir`、`[jobs].summary_path`。

| 配置段 / 字段 | 说明 |
| --- | --- |
| `[daemon] port` | 回环监听端口（默认 `8765`；修改后需重启） |
| `[daemon] audit_log` | 审计日志 JSONL 路径，留空关闭（不记录密码与动态码） |
| `[daemon] connect_timeout` | 建连与通道打开超时（秒，默认 `20`） |
| `[daemon] heartbeat_interval` | 跳板机应用层心跳间隔（秒，默认 `60`，`0` 关闭） |
| `[daemon] gpu_poll_interval` | 后台卡状态自动轮询间隔（秒，默认 `300`，`0` 关闭；支持热重载） |
| `[daemon] remote_auth` | 远程认证模式（默认 `false`；桌面主窗口勾选框为本次运行覆盖，永久生效需写入此字段并保存） |
| `[bastion]` / `[bastion.<名>]` | `host`、`port`（默认 `22`）、`user`、`auth`（`key`/`password`）、`key`、`password`、`known_hosts`、`keepalive_interval`（默认 `15`）、`keepalive_count_max`（默认 `8`） |
| `[hosts] allowed` | `fnmatch` 节点白名单：留空或省略（`[]`）表示**全部拒绝**，`["*"]` 表示全部放行 |
| `[host.<别名>]` | `via`、`bastion`（多跳板机必填）、`access`（`full` / `read_only`；桌面端新增默认 `read_only`）、`user`、`address`、`port`、`auth`、`key`、`cert`、`password`、`known_hosts`、`node`、`container`、`container_user`、`default_cwd` |
| `[skills]` | `enabled`、`include_bundled`、`core`（首屏核心技能列表）、`list_mode`（`auto`/`core`/`all`）、`dirs`（兼容旧目录）、`[[skills.sources]]`（`dir`、`readonly` 默认 `true`、`include` 白名单、`domain` 领域标签）、`ttl_ms`、`cache_scope`、`page_size` |
| `[jobs]` | `remote_state_dir`（权威远端租约/状态目录，默认 `${XDG_STATE_HOME:-$HOME/.local/state}/remote-mcp-jobs`；多账号共用同物理机时显式指定统一目录）、`summary_path`（本地 `run-summary.md/.json` 路径） |

### 配置示例

```toml
[hosts]
allowed = ["dev1", "gpu01", "lab-direct"]

[host.dev1]
via         = "bastion"
access      = "full"
user        = "<远端用户名>"
default_cwd = "/home/<远端用户名>"

[host.gpu01]
via         = "hop"
access      = "full"
user        = "<远端用户名>"
default_cwd = "/home/<远端用户名>"

[host.lab-direct]
via         = "direct"
address     = "<节点IP>"
port        = 22
user        = "<远端用户名>"
auth        = "key"
key         = "<本机私钥路径>"
known_hosts = "<本机known_hosts路径>"
access      = "read_only"
default_cwd = "/home/<远端用户名>"

[skills]
core      = ["experiment-manifest", "regression-evidence", "precision-triage", "sglang-pd-deploy"]
list_mode = "auto"

[[skills.sources]]
dir      = "<外部Skill仓库路径>/skills"
readonly = true
domain   = "dcu"
include  = ["gemm-tuning", "hcu-aiter-moe-tuning", "llm-serving-auto-benchmark"]

[jobs]
remote_state_dir = "/var/tmp/remote-mcp-jobs"
summary_path     = "<本地配置目录>/run-summary.md"
```
