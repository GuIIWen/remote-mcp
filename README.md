# Remote MCP Go

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)

Windows 上的 Remote MCP 服务与桌面应用：**让 AI 在已授权的 Linux 机器上查资源、跑实验、断线恢复并确认资源归还**。支持 SSH 直连、跳板隧道和 `hop` 路由，目标机无需安装常驻服务端。

## 启动

从仓库根目录双击或运行 `start-app.bat`。脚本接受可选的配置路径和监听地址：首次运行尚无 `config.toml` 时会以 `-autostart=false` 打开桌面窗口，并以 `config.example.toml` 作为只读模板载入（保存时自动写入独立 `config.toml`，绝不覆盖示例文件）；省略监听地址时直接使用配置中的 `[daemon].port`（默认 `8765`）。

```powershell
.\start-app.bat
.\start-app.bat 'C:\path\to\config.toml'
.\start-app.bat 'C:\path\to\config.toml' 127.0.0.1:8766 -autostart=false
```

`start-app.bat` 会自动以 Windows GUI 子系统（`-ldflags "-H=windowsgui"`）构建 `.build\remote-mcp-desktop.exe` 并以后台独立进程启动桌面窗口，**不会残留黑色 cmd / PowerShell 窗口**；若已有旧实例占用主可执行文件，会自动回退到临时文件名启动并在下次运行时清理。

桌面窗口打开后**默认自动启动 MCP 服务**（如不想自动启动可传入 `-autostart=false`），需要登录跳板机或节点时在凭据弹窗输入密码或验证码。客户端使用 Streamable HTTP，默认地址为 `http://127.0.0.1:8765/mcp`（若显式传入 `-listen 127.0.0.1:8766` 并行启动第二实例，再将客户端指向 `http://127.0.0.1:8766/mcp`）。

脚本使用 Go 1.25 或更新版本，自动识别本工作区的便携工具链，也可用 PATH 或 `REMOTE_MCP_GO_EXE` 指定。可构建无黑窗独立桌面可执行文件，或直接以命令行模式运行：

```powershell
go test ./...
go vet ./...
# 构建无黑窗 Windows 桌面程序
go build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o remote-mcp-go.exe .
.\remote-mcp-go.exe -desktop -config 'C:\path\to\config.toml'

# 或使用命令行模式（在当前终端读取交互凭据；需要并行实例时再显式指定 -listen）
go run -mod=readonly . -config 'C:\path\to\config.toml' -listen 127.0.0.1:8766

# 快捷修改监听端口 / 一键安装 MCP 配置到 Claude Code、Codex、Antigravity
.\remote-mcp-go.exe -config config.toml -set-port 8767
.\remote-mcp-go.exe -config config.toml -install-client all
```

直接执行 EXE 时，省略 `-listen` 会使用 TOML 的 `[daemon].port`，缺省为 8765。桌面窗口默认开启 `-autostart=true` 自动启动服务（传 `-autostart=false` 可仅打开窗口）；`-lazy` 可关闭启动及热更后的后台连接，适合单独核对配置和 MCP 协议。若以同一配置文件并行运行，只应通过其中一个实例编辑配置或本地 Skills。

## MCP 功能（共 17 个工具）

| 工具 | 行为 |
| --- | --- |
| `list_hosts` | 列出节点、路由、授权和连接情况 |
| `fleet_status` | 只读全集群 GPU/DCU 查卡：按物理机归一化输出显存、进程归属、受管租约、`candidate_gpu_ids`/`blocked_gpu_ids`/`unknown_gpu_ids` 与新鲜度状态（绝不触发交互弹窗） |
| `job_start` / `job_status` / `job_tail` / `job_stop` / `job_list` | 单机受管 Docker 实验生命周期：合作式 `flock` 租约、启动前实时占卡复核、远端 TTL 自动回收兜底（默认要求，可按需降级）、独立 exit watcher、`inspect_only` 纯查看模式、三条释卡铁律（防误杀同名容器 + 定向卡/PID/端口三重断言 + `cleanup_pending` 保底）与本地 `run-summary.md/.json` 交接摘要 |
| `find_skills` | 中英文关键词与领域检索全量 Skills 目录（最多返回 5 条摘要与 URI，配合 `[skills] core` 与 `[[skills.sources]]` 控制握手与列表上下文开销，显式告警同名冲突） |
| `exec` | 在具备完整访问权限的节点执行命令，支持目录和超时 |
| `read_file` | 按行读取文本（单次上限 2,000 行，大文件自动远端 `awk` 读取） |
| `write_file` / `edit_file` | 原子覆盖或替换文本（编辑上限 32 MiB） |
| `grep` / `glob_files` | 搜索文本或查找匹配路径 |
| `authenticate_bastion` | 开启远程认证模式后，用用户实时提供的一次性 MFA 动态码立即拨号认证跳板机（不落盘、不记录明文） |
| `reset_connections` | 关闭缓存的 SSH 连接 |
| `reload_config` | 热更节点、白名单、Skills、Jobs 及 `daemon.remote_auth` / `gpu_poll_interval`，应用其余跳板及 daemon 设置需要重启 |

白名单 `hosts.allowed` 按 Python `fnmatch` 模式匹配节点别名：**留空或省略（`[]`）表示全部拒绝，`["*"]` 表示全部放行**。`read_only` 节点仅开放读取和搜索。连接复用涵盖直连、隧道和共用跳板。`hop` 通过跳板已有的 SSH 配置访问目标，也可进入配置中指定的 Docker 容器。

沿用 TOML 的 `known_hosts` 行为。配置路径时严格核对主机密钥，省略时沿用 Python 服务的兼容行为。相对本机文件路径按配置文件所在目录解析。Go 的 HTTP 请求上限为 32 MiB，读取上限为每次 2,000 行。

桌面主窗口顶部展示已连接/待认证节点、运行中与待清理的受管任务表（支持刷新任务、查看原因、停止并验卡），右侧展示跳板机与各节点连接/卡状态，并支持配置编辑（含 Skills 核心分层与只读来源保护）、卡占用监控、托盘常驻与 Skills 管理。支持 Skills 扩展的客户端可发现、列出、按 URI 读取 Skills。当前配置文件所在目录下的 `skills/` 保存本地 Skills。

启动服务后，右侧显示跳板机及每个节点的连接状态。**测试全部**逐个探测白名单内的节点，保留现有连接，并汇总通过、失败和白名单外的数量。选中节点可单独测试、重连或查看最近一次通过的时间和失败原因。经跳板的节点在自身探测通过之前显示「节点待验证」。

## 配置 SSH 免密登录

将 [nodes.example.yaml](nodes.example.yaml) 复制为 `nodes.yaml`，填写有权管理的节点，再显式运行独立命令。它会安装本机公钥并验证公钥登录。首次接入的节点需要管理员提供的 SHA-256 主机密钥指纹，已有指纹不匹配时会拒绝连接。

```powershell
go run ./cmd/setup-ssh-keys nodes.yaml --only lab1
```

迁移行为、测试证据和待验收项见[迁移方案](design/go-parity.md)。

## 许可协议

本项目采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)（SPDX: `LicenseRef-MITNC-1.0`）。
