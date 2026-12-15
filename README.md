# Remote MCP Go

Windows 与 Linux 上的 Remote MCP 服务，通过现有 TOML 配置访问已授权的 Linux 节点。支持 SSH 直连、跳板隧道和 `hop` 路由（Windows 提供无黑窗桌面应用，Linux 提供无头 CLI / `systemd --user` 常驻守护进程）。

## 启动（Windows）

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

## 启动与常驻运行（Linux）

Linux 下直接以无头守护进程 / CLI 模式运行（不依赖 CGO 或 `libc6-dev`），推荐使用 `CGO_ENABLED=0` 构建静态二进制，或直接运行仓库根目录的 `start-linux.sh`：

```bash
# 一键静态编译到 .build/remote-mcp-go 并启动（默认读取 config.toml）
./start-linux.sh
./start-linux.sh /path/to/config.toml 127.0.0.1:8765 -log-file ~/.local/state/remote-mcp/daemon.log

# 手动静态编译与检查
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 go build -mod=readonly -trimpath -o .build/remote-mcp-go .
CGO_ENABLED=0 go build -mod=readonly -trimpath -o .build/setup-ssh-keys ./cmd/setup-ssh-keys

# 查看版本 / 快捷安装 MCP 客户端配置
./.build/remote-mcp-go -version
./.build/remote-mcp-go -config config.toml -install-client all
```

### Linux 守护进程参数、信号与健康检查

- **运维参数**：
  - `-version`：打印 `remote-mcp-go <version> (<GOOS>/<GOARCH>)` 并退出。
  - `-log-file <path>`：在输出到 `stderr` 的同时追加写入指定日志文件（自动创建父目录，权限 `0600`）。
  - `-remote-auth`：即使在交互终端（TTY）下也强制开启远程认证模式。
  - `-gpu-poll`：CLI 模式下默认关闭后台 GPU 状态轮询（无头模式无 UI 展示卡状态，避免无谓轮询），传入 `-gpu-poll` 时按 `[daemon].gpu_poll_interval` 开启。
- **Unix 信号**：
  - `SIGTERM` / `SIGINT`：优雅关闭 HTTP 服务与 SSH 连接池并以退出码 `0` 退出（`setup-ssh-keys` 同样捕获 `SIGTERM`）。
  - `SIGHUP`：触发配置热重载（等价于 `reload_config`），不中断现有正常 SSH 会话并输出重载与告警日志。
- **健康检查**：`GET` / `HEAD` `http://127.0.0.1:<port>/healthz` 返回 `200 OK` 与 `{"status":"ok","version":"0.3.0"}`（保留 `Host` / `Origin` 回环校验，不泄露任何节点或凭据信息；非 `GET`/`HEAD` 返回 `405`）。

### 无头（非 TTY）认证策略与 `ssh-agent`

在 Linux 后台进程、`systemd`、`nohup` 或容器等非 TTY 环境下运行（或显式传入 `-remote-auth`）时，服务不会尝试从本地终端读取密码或验证码：

- **自动强制远程认证**：启动时检测到标准输入非 TTY，自动开启 `remote_auth = true`，并在 `reload_config` / `SIGHUP` 热重载后保持 `remote_auth = true`（即使 `config.toml` 未显式设置）。跳板机 MFA 一次性动态码通过 MCP 工具 `authenticate_bastion` 远程提交。
- **静态凭据必须由配置或密钥提供**：
  - 推荐使用无口令 SSH 私钥、OpenSSH 证书（`cert`）或 `ssh-agent`（`auth = "key"`）。
  - 若节点使用 `auth = "password"`（非 `hop`），必须在 `config.toml` 中配置明文 `password`，否则连接时立即快速失败（`ErrStaticPasswordRequired`）；启动及热重载时也会对白名单内缺少明文密码的节点和跳板机输出告警日志（不会阻塞其他正常节点）。
  - 跳板机静态凭据同样需通过 SSH 密钥/证书/`ssh-agent` 或 `[bastion] password` 配置，MFA 动态码走 `authenticate_bastion`。
- **Linux `ssh-agent`（`SSH_AUTH_SOCK`）支持**：
  - 配置了显式 `key` 且私钥带口令时，自动通过 `SSH_AUTH_SOCK` 向 `ssh-agent` 查找匹配 `key + ".pub"`（或配置 `cert` 时匹配证书公钥）的 signer，支持复用 agent 中已加载的证书 signer 或用 `ssh.NewCertSigner` 包装；未加载时提示使用 `ssh-add` 或改用无口令私钥。
  - 未配置 `key`（默认发现）时，除 `~/.ssh/id_{ed25519,ecdsa,rsa,dsa}`（含 `-cert.pub`）外，也纳入 `ssh-agent` 中的 signer（按公钥字节去重）；存在 `-cert.pub` 且私钥加密时同样支持从 `ssh-agent` 包装证书。

### `systemd --user` 常驻部署

推荐使用一键安装管理脚本 `install-linux.sh`（自动 `CGO_ENABLED=0` 静态编译、按当前仓库实际路径生成并安装 `systemd --user` 单元、尝试开启 `loginctl linger`、探测 `/healthz` 并可选注册本机客户端）：

```bash
# 一键编译、安装并启动 systemd --user 常驻服务，同时接入 Claude Code / Codex / Antigravity
./install-linux.sh install --config ./config.toml --install-client all

# 带 ssh-agent 环境变量安装（适合带口令私钥）
./install-linux.sh install --config ./config.toml --ssh-auth-sock auto

# 日常管理：查看状态与健康检查 / SIGHUP 热重载 / 重新编译重启 / 查看日志 / 卸载
./install-linux.sh status
./install-linux.sh reload
./install-linux.sh restart
./install-linux.sh logs -f
./install-linux.sh uninstall
```

也可以手动基于模板 [deploy/systemd/remote-mcp.service](deploy/systemd/remote-mcp.service)（含 `ExecStart`、`ExecReload=/bin/kill -HUP $MAINPID`、`KillSignal=SIGTERM`、`Restart=on-failure`）部署：

```bash
mkdir -p ~/.config/systemd/user ~/.local/state/remote-mcp
cp deploy/systemd/remote-mcp.service ~/.config/systemd/user/remote-mcp.service
# 按实际仓库与配置路径编辑 ~/.config/systemd/user/remote-mcp.service 后：
systemctl --user daemon-reload
systemctl --user enable --now remote-mcp.service

# 无头服务器/SSH 退出后保持常驻并开机自启：
loginctl enable-linger "$USER"

# 热重载配置 / 查看日志 / 健康检查：
systemctl --user reload remote-mcp.service
journalctl --user -u remote-mcp.service -f
curl -sf http://127.0.0.1:8765/healthz
```

若私钥带口令，可在 unit 中配置 `Environment=SSH_AUTH_SOCK=...`、在 `install-linux.sh` 传入 `--ssh-auth-sock auto`，或运行 `systemctl --user import-environment SSH_AUTH_SOCK`。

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
