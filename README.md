# Remote MCP Go

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)

Windows 上的 Remote MCP 服务，通过现有 TOML 配置访问已授权的 Linux 节点。支持 SSH 直连、跳板隧道和 `hop` 路由。

## 启动

从仓库根目录双击或运行 `start-app.bat`。脚本接受可选的配置路径和监听地址：省略配置路径时优先读取根目录的 `config.toml`（找不到时回退到 `config.example.toml`），省略监听地址时直接使用配置中的 `[daemon].port`（默认 `8765`）。

```powershell
.\start-app.bat
.\start-app.bat 'D:\work\note\remote-mcp\config.toml'
.\start-app.bat 'D:\work\note\remote-mcp\config.toml' 127.0.0.1:8766 -autostart=false
```

`start-app.bat` 会自动以 Windows GUI 子系统（`-ldflags "-H=windowsgui"`）构建 `.build\remote-mcp-desktop.exe` 并以后台独立进程启动桌面窗口，**不会残留黑色 cmd / PowerShell 窗口**；若已有旧实例占用主可执行文件，会自动回退到临时文件名启动并在下次运行时清理。

桌面窗口打开后**默认自动启动 MCP 服务**（如不想自动启动可传入 `-autostart=false`），需要登录跳板机或节点时在凭据弹窗输入密码或验证码。客户端继续使用 Streamable HTTP，并行验收时将 URL 指向 `http://127.0.0.1:8766/mcp`。

脚本使用 Go 1.25 或更新版本，自动识别本工作区的便携工具链，也可用 PATH 或 `REMOTE_MCP_GO_EXE` 指定。可构建无黑窗独立桌面可执行文件，或直接以命令行模式运行：

```powershell
go test ./...
go vet ./...
# 构建无黑窗 Windows 桌面程序
go build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o remote-mcp-go.exe .
.\remote-mcp-go.exe -desktop -config 'D:\work\note\remote-mcp\config.toml' -listen 127.0.0.1:8766

# 或使用命令行模式（在当前终端读取交互凭据）
go run -mod=readonly . -config 'D:\work\note\remote-mcp\config.toml' -listen 127.0.0.1:8766

# 快捷修改监听端口 / 一键安装 MCP 配置到 Claude Code、Codex、Antigravity
.\remote-mcp-go.exe -config config.toml -set-port 8767
.\remote-mcp-go.exe -config config.toml -install-client all
```

直接执行 EXE 时，省略 `-listen` 会使用 TOML 的 `[daemon].port`，缺省为 8765。桌面窗口默认开启 `-autostart=true` 自动启动服务（传 `-autostart=false` 可仅打开窗口）；`-lazy` 可关闭启动及热更后的后台连接，适合单独核对配置和 MCP 协议。若以同一配置文件并行运行，只应通过其中一个实例编辑配置或本地 Skills。

## MCP 功能

| 工具 | 行为 |
| --- | --- |
| `list_hosts` | 列出节点、路由、授权和连接情况 |
| `exec` | 在具备完整访问权限的节点执行命令，支持目录和超时 |
| `read_file` | 按行读取文本 |
| `write_file` / `edit_file` | 原子覆盖或替换文本 |
| `grep` / `glob_files` | 搜索文本或查找匹配路径 |
| `authenticate_bastion` | 开启远程认证模式后，用用户实时提供的一次性 MFA 动态码立即拨号认证跳板机（不落盘、不记录明文） |
| `reset_connections` | 关闭缓存的 SSH 连接 |
| `reload_config` | 热更节点、白名单、Skills 及 `daemon.remote_auth`，应用其余跳板及 daemon 设置需要重启 |

白名单 `hosts.allowed` 按 Python `fnmatch` 模式匹配节点别名：**留空或省略（`[]`）表示全部拒绝，`["*"]` 表示全部放行**。`read_only` 节点仅开放读取和搜索。连接复用涵盖直连、隧道和共用跳板。`hop` 通过跳板已有的 SSH 配置访问目标，也可进入配置中指定的 Docker 容器。

沿用 TOML 的 `known_hosts` 行为。配置路径时严格核对主机密钥，省略时沿用 Python 服务的兼容行为。相对本机文件路径按配置文件所在目录解析。Go 的 HTTP 请求上限为 32 MiB，读取上限为每次 2,000 行。

桌面支持节点测试与重连、状态和日志、TOML 编辑、托盘与 Skills 管理。支持 Skills 扩展的客户端可发现、列出、按 URI 读取 Skills。当前配置文件所在目录下的 `skills/` 保存本地 Skills。

启动服务后，右侧显示跳板机及每个节点的连接状态。**测试全部**逐个探测白名单内的节点，保留现有连接，并汇总通过、失败和白名单外的数量。选中节点可单独测试、重连或查看最近一次通过的时间和失败原因。经跳板的节点在自身探测通过之前显示「节点待验证」。

## 配置 SSH 免密登录

将 [nodes.example.yaml](nodes.example.yaml) 复制为 `nodes.yaml`，填写有权管理的节点，再显式运行独立命令。它会安装本机公钥并验证公钥登录。首次接入的节点需要管理员提供的 SHA-256 主机密钥指纹，已有指纹不匹配时会拒绝连接。

```powershell
go run ./cmd/setup-ssh-keys nodes.yaml --only lab1
```

迁移行为、测试证据和待验收项见[迁移方案](design/go-parity.md)。

## 许可协议

本项目采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)（SPDX: `LicenseRef-MITNC-1.0`）。
