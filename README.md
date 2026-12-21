# DCU 节点连接池 MCP 工具（remote-linux MCP）

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)


## 背景
为 Claude Code、Codex 等 Agent 提供一个连接池，把 tool call 转发到多个计算节点或客户节点执行，并把远端输出返回给 Agent，用来提高定位、部署的效率，省去每次在远端安装工具、配置环境的时间。


## 工具介绍

本机常驻一个 Daemon（Python + asyncssh + MCP Python SDK v2），Agent 通过 MCP 协议（`http://127.0.0.1:8765/mcp`）连接到它。Agent 不接触登录信息；命令由 Daemon 转发到节点执行，不需要在远端安装任何插件或做额外配置，只用 Linux 自带命令，宿主机和容器内都可以操作。同时内置 **Skills over MCP（SEP-2640 / `io.modelcontextprotocol/skills`）**，可直接向 Agent 分发本地 Skill。

可以在多个节点上同时做环境信息对比、巡检、日志和代码对比、多机部署等。

```
Agent (CC / Codex)
      │  MCP / HTTP  127.0.0.1:8765
      ▼
  Daemon (连接池) ──┬── 跳板机 ──┬── bastion：隧道到节点（本机私钥）
                    │            └── hop：跳板机代跑 ssh（宿主机或 docker 容器）
                    └── direct：本机直连节点
```

### 三种连接方式（`via`）

| via | 适用 | 说明 |
|---|---|---|
| `bastion`（默认） | 本机有私钥，经跳板机访问的节点 | 经跳板机开隧道，默认用本机私钥以 `用户名@节点名` 登录；`auth = "password"` 时改用密码（`password` 留空则启动时弹窗输入）。节点名由跳板机解析，解析不了时填 `address`（IP 或域名）和 `port` 指定隧道目标 |
| `hop` | 只有跳板机能登录的节点（私钥在跳板机上） | 由跳板机执行 `ssh <node>`；可用 `node` 指定 IP 或主机名，用 `port`、`user` 指定端口和用户；加 `container` 可进入已有容器（`docker exec`） |
| `direct` | 本机能直接访问的节点 | 直连 `address:port`，密钥、证书或密码登录，不经过跳板机 |

支持一台或多台并列跳板机：多台时写成 `[bastion.<名字>]`，`bastion` / `hop` 节点用 `bastion = "<名字>"` 指定走哪一台（见下文「多个跳板机」）。

### 工具

| 工具 | 作用 |
|---|---|
| `list_hosts` | 查看跳板机状态、白名单，以及各节点的路由、认证方式和连接状态 |
| `exec` | 执行 shell 命令，默认 60 秒超时（`timeout` 参数可调） |
| `read_file` / `write_file` / `edit_file` | 带行号读取、原子写入、精确替换 |
| `grep` / `glob_files` | 搜索内容、匹配文件 |
| `reload_config` | 热加载 `config.toml` 中的节点、白名单和 `[skills]` 配置，不用重启 |
| `reset_connections` | 关闭所有连接，下次调用时重建 |

相对路径都以节点的 `default_cwd` 为基准。每次 `exec` 是新 shell，`cd` 不保留。

## 使用说明

### 工具安装

获取代码：

```shell
git clone https://github.com/GuIIWen/remote-mcp.git
```

需要 Python 3.11 及以上。桌面 App 还需要该 Python 环境能初始化 Tcl/Tk。推荐用 [uv](https://docs.astral.sh/uv/)：

```shell
cd <REMOTE_MCP_DIR>        # 本机存放项目文件的目录
uv venv --python 3.11      # 创建虚拟环境（.venv）
uv pip install -r requirements.txt
```

### 修改配置

复制 `config.example.toml` 为 `config.toml`（已加入 `.gitignore`，不会被提交），再修改跳板机和节点信息：

```toml
# 跳板机：host / port / user 必须有，key 可留空（自动读取 ~/.ssh/id_*）
# 全部节点都是 direct 时可以整段省略
[bastion]
host = "bastion.example.com"
port = 22
user = "yourname"
key  = ""
# password = ""            # 可选：自动回答跳板机的密码提示，验证码仍在终端输入

# 监听端口及审计日志，audit_log 留空则不记录
[daemon]
port      = 8765
audit_log = "D:/tools/remote-mcp/audit.jsonl"

# 白名单匹配下方 [host.xxx] 的节点名，支持通配符。省略 allowed 不限制，allowed = [] 拒绝全部
[hosts]
allowed = ["dev1", "nmz01", "hop01", "hop01-ctr", "lab1"]

[host.dev1]               # bastion：经跳板机隧道，用本机私钥以 用户名@dev1 登录
via         = "bastion"   # 省略时默认就是 bastion
user        = "<远端用户名>"
default_cwd = "<远端家目录>"

[host.nmz01]              # hop：私钥只在跳板机上，由跳板机代跑 ssh
via         = "hop"
user        = "<远端用户名>"
default_cwd = "<远端家目录>"

[host.hop01]              # hop，用内网 IP 和端口指定目标
via         = "hop"
node        = "10.0.1.63" # 跳板机实际 ssh 的目标，可以是内网 IP 或主机名
port        = 22          # 选填：跳板机 ssh 到该机器用的 -p
user        = "user"      # 选填：-l
default_cwd = "/workspace"

[host.hop01-ctr]          # hop + 容器：用 docker exec 在已有容器里执行
via            = "hop"
node           = "hop01"  # 容器所在的节点（跳板机 ssh 的目标）
user           = "user"   # 跳板机 ssh 到 node 用的用户（不是容器内用户）
container      = "container-name"
container_user = "root"   # 选填：docker exec -u
default_cwd    = "/workspace"  # 容器内路径

[host.lab1]               # direct：本机直连
via         = "direct"
address     = "192.168.10.23"
port        = 2222
user        = "<远端用户名>"
auth        = "key"       # key | password
default_cwd = "<远端家目录>"
```

`default_cwd` 因集群而异，不一定是 `/home/<用户名>`（有的是 `/public/home/<用户名>`），先在远端执行 `echo $HOME` 确认。完整字段说明见 `config.example.toml` 里的注释。

### 启动服务

**图形界面（推荐）**：安装依赖后双击 `start-app.bat`，点 **服务 → 启动服务**（运行中可点 **服务 → 停止服务**；更新代码或修改启动级配置后可点 **服务 → 重启应用**，会自动关闭旧窗口并用最新代码重新打开，若重启前服务在运行还会自动拉起服务）。启动脚本依次检查项目里的 `.venv` 和 `tools` 虚拟环境，找不到可用环境时会显示错误和安装命令。也可以在已安装依赖的 Python 环境里运行 `python app.py`。验证码和密码通过窗口输入。

- **检查 MCP 接入**：服务开始监听后，App 会自动执行一次 MCP 握手并读取工具列表与 Skills 扩展能力，结果显示在地址栏下方。可通过 **工具 → 检查 MCP 接入** 重测。握手成功表示本地 MCP 地址和协议可用，节点的 SSH 状态在右侧单独显示。
- **Skills 管理**：顶部独立 **Skills** 菜单提供 **Skills 管理…**、**新建 Skill…**、**导入 Skill 文件夹…** 与 **打开本地 Skills 目录**。可在服务端本地 `skills/` 目录新建、导入、编辑或删除 Skill（内置与外部目录只读保护）；保存后立即通过 MCP 对外生效，运行中的服务无需重启，Agent 可直接获取。
- **接入 Codex / Claude Code**：在 **工具** 菜单复制对应的注册命令，命令自动使用当前监听端口。在终端执行后重新打开客户端会话，用 `list_hosts` 确认接入。
- **操作单个节点**：在右侧选中目标节点可查看路由、所属跳板机和状态详情。**测试连接** 会在该节点运行一次 `true`，并显示耗时或失败原因。**重连节点** 会重建该节点的 SSH 连接并复测，复用仍在线的共享跳板机。对 `hop` 节点，重连测试会使用一条新的内层 SSH 连接。全量重连仍可从 **服务 → 重新连接节点** 执行。
- **托盘与恢复**：Windows 上，不论服务是否运行，每次启动 App 后首次点击窗口右上角 `×` 会弹窗询问是否收起到系统托盘（选“是”后本次运行后续点 `×` 直接收起，选“否”直接退出，选“取消”保持窗口打开）。点击托盘图标可打开窗口，右键菜单可 **停止服务** 或 **退出**。某台跳板机掉线时，首页会列出受影响的节点。点 **重新验证** 可单独恢复这台跳板机，出现验证请求时从首页输入密码或验证码。收起期间有验证请求，App 会尝试发送 Windows 托盘通知。
- **AI 权限和最近操作**：在配置编辑器给每个节点选择 **仅查看** 或 **允许执行和写入**。首页记录本次 App 运行中最近的节点调用，显示目标、动作和结果。遇到 **结果未知** 时，可选中该条记录并点 **查看节点状态**，再核查原操作。
- **复制节点配置**：进入 **配置 → 配置编辑**，选中源节点后点 **复制节点…**，会生成一个带 `-copy` 后缀的草稿，继承源节点的路由、目标、账号、已配置的密码等字段。改好名字和地址或目标节点后再保存。使用显式白名单时，按需在 **白名单 [hosts]** 里加入新名字。
- **配置编辑**：支持新增、删除和重命名节点及跳板机。保存前会校验；服务运行中保存会尝试热更节点和白名单，跳板机与服务参数需重启。保存会重写文件，旧版含注释的内容备份为 `config.toml.bak`。
- 日志同时写入项目目录下的 `app.log`；停止后可以再次启动。
- **验证码弹窗**：多个节点都要验证码时一次只弹一个、逐个连接。点“取消”或关掉窗口表示“稍后再说”：该节点 10 分钟内不再弹窗（连接会直接失败并写日志），想马上重试用菜单 服务 → 重新连接节点。弹出后超过连接超时没填，窗口会自动关闭。

**命令行**：

`daemon.py` 默认读取同级目录下的 `config.toml`。在工具目录中启动，并在**这个窗口**里输入跳板机的验证码；如果没有配置免密登录，还需要在这里输入跳板机密码：

```shell
cd <REMOTE_MCP_DIR>
uv run daemon.py
```

> **这个窗口要一直保持在前台、可以输入。** 跳板机断线重连（或调用 `reset_connections`）时会在这里再次要求输入，在此之前所有工具调用都会等待。

### mcp 安装

App 的 **工具** 菜单可复制以下命令。命令行启动或手动配置时，将示例端口替换成服务实际端口。

Claude Code：

```shell
claude mcp add --transport http --scope user remote-linux http://127.0.0.1:8765/mcp
```

Codex：

```shell
codex mcp add remote-linux --url http://127.0.0.1:8765/mcp
```

装好后新开会话，让 Agent 调用一次 `list_hosts`，跳板机显示 `connected` 就说明接通了。其他支持 MCP 的 Agent 同理，填同一个地址即可。

### Skills over MCP 与手动安装

服务端已原生实现 **MCP Skills Extension（SEP-2640 / `io.modelcontextprotocol/skills`）**，提供 `skills/list`、`skills/get`、`resources/directory/read` 与 `resources/read`（附带文件 SHA-256 校验与字节长度），同时兼容 MCP `2026-07-28` 与 `2025-11-25`：

- **支持 Skills over MCP 的客户端（如 Claude Code `v2.1.331+`）**：接入本 MCP server 后，新开会话即可自动发现并拉取服务端发布的 Skill（默认包含内置的 `remote-linux-mcp`，以及你在桌面 App **Skills** 菜单或本地 `skills/` 目录中新增/导入的 Skill），无需手动复制文件。
- **额外目录配置（可选）**：如需把本机其他目录里的 Skill 也经由该服务端分发，可在 `config.toml` 中添加 `[skills]` 段并调用 `reload_config` 热更：

```toml
[skills]
enabled         = true
include_bundled = true
dirs            = []         # 额外扫描的本地 skills 根目录列表
ttl_ms          = 300000
cache_scope     = "private"
```

- **尚未支持 Skills over MCP 的客户端（如 Codex / 旧版客户端）**：仍可手动将内置 skill 复制到对应目录后重启 Agent：

```powershell
# Claude Code 用户级
New-Item -ItemType Directory -Force "$env:USERPROFILE\.claude\skills" | Out-Null
Copy-Item -Recurse -Force .claude\skills\remote-linux-mcp "$env:USERPROFILE\.claude\skills\"

# Codex 用户级
New-Item -ItemType Directory -Force "$env:USERPROFILE\.agents\skills" | Out-Null
Copy-Item -Recurse -Force .claude\skills\remote-linux-mcp "$env:USERPROFILE\.agents\skills\"
```

### 免密登录

多个节点需要配置免密登录时，用仓库里的 `setup_ssh_keys.py` 和 `nodes.example.yaml`：复制为 `nodes.yaml`、填写后运行：

```shell
uv run setup_ssh_keys.py nodes.yaml
```

```yaml
# nodes 中没有写的项会使用 defaults 里的值，同一个集群只需要填 ip
defaults:
  port: 22
  user: yourname
  # password: "shared-password"

nodes:
  lab1:
    ip: 192.168.10.21
  lab2:
    ip: 192.168.10.22
    password: "lab2-password"
  lab3:
    ip: 192.168.10.23
    port: 2222
    user: root
```

该脚本不经过跳板机，只适用于本机能直连、且目前可以用密码登录的机器（`via = "direct"`）。`nodes.yaml` 里是明文密码，已加入 `.gitignore`，配完后建议删掉。

### 多个跳板机

```toml
[bastion.a]
host = "bastion-a.example.com"
user = "yourname"

[bastion.b]
host = "bastion-b.example.com"
user = "yourname"

[host.nmz01]
via     = "hop"
bastion = "a"      # 绑定走哪台跳板机
```

- 原来的单个 `[bastion]` 继续兼容；只有一台跳板机时节点的 `bastion` 可省略。
- 有多台时，`via = "bastion"`（默认）和 `via = "hop"` 的节点必须写 `bastion`；`direct` 节点不经过跳板机，不要写。
- 启动时逐台登录，验证码提示带跳板机名字；某台断线只影响经它连出去的节点。

## 配置热更

运行中改了 `config.toml`，让 Agent 调用 `reload_config` 即可生效，不需要重启：

- `[host.*]`、`[hosts]` 和 `[skills]` 的新增、删除、修改（包括改 `via`）都会热更，变化的节点会重建连接，跳板机连接不受影响，也不会再要验证码；本地 `skills/` 目录内的文件变动实时扫描，无需热更或重启即可生效。
- 修改 `[bastion]` 或 `[daemon]` 后需要重启。新增需要交互输入密码的节点（`auth = "password"` 且 `password` 留空），在 App 里保存后可选中该节点，点 **重连节点** 输入密码。用命令行运行时可在下次启动时输入。

## 注意事项

- 单次命令默认 60 秒超时。耗时较长的任务（编译、训练）请用 `nohup` 或 `setsid` 放到后台，再用 `tail` 查日志。
- 本机等待命令结果超时时会报告超时。收到 SSH 退出状态时保留原始退出码。远端 `timeout` 和命令本身都可能返回 124 或 137。
- 空闲一段时间后又要求输入验证码，是跳板机断开了连接。Daemon 窗口会打印原因提示（`hint:`）。
- 容器模式下，超时只会结束跳板机上的 ssh / docker 客户端，容器里已启动的进程不一定被结束。
- 目前没有命令黑名单，Daemon 也只监听 `127.0.0.1`，没有鉴权。请只把需要的节点放进 `[hosts] allowed`，重要机器谨慎授权。
- 密码只保存在进程内存中，不会出现在审计日志、错误信息和 `list_hosts` 的输出里。`config.toml` 里的明文密码请不要提交到仓库。
- MCP 节点工具只接受 `[host.<名称>]` 中显式配置、且匹配白名单的节点，适用于三种路由。在 `[host.<名称>]` 内配置 `access = "read_only"` 后，仅允许 `read_file`、`grep`、`glob_files`。设为 `"full"` 可使用 `exec`、`write_file`、`edit_file`。App 新建节点默认仅查看，已有节点没写 `access` 时继续使用完整权限。
- 热更节点配置或该节点的有效白名单时，尚未交给 SSH 的旧请求按最新配置检查并拒绝失效请求。已经交给 SSH 的操作可能继续执行。待新的调用确认目标和权限后再提交。
- 连接在提交操作前断开时，服务可恢复连接并重试。提交后失去回执（例如 SSH 通道关闭时没有退出状态）会返回 **结果未知**，请确认进程、服务或文件的实际状态后再决定是否重试。

## 文档与测试

| 文件 | 内容 |
|---|---|
| `config.example.toml` | 配置模板，每个字段都有注释 |
| `design/DEPLOY.md` | 部署指南：环境、完整配置字段、密钥部署、排障 |
| `design/PR2_REVIEW.md` | PR #2 审查记录：认证重试与 GUI 生命周期问题及修复方案 |
| `design/remote-mcp-design.html` | 设计文档 |
| `design/remote-mcp-guide.html` | 图解说明文档 |
| `design/TODO.md` | 待办：局域网访问 |
| `.claude/skills/remote-linux-mcp/` | 内置安装与使用 Skill |
| `skills_ext.py` / `skills_ui.py` | MCP Skills 扩展（SEP-2640）服务端实现与桌面 Skills 管理窗口 |
| `app.py` / `config_editor.py` / `config_io.py` | 图形界面：启动 / 停止服务、重启应用、托盘恢复、节点状态、配置编辑 |
| `tests/` | 单元测试与本地 HTTP 端到端测试（`test_pool.py`、`test_daemon.py`、`test_tools.py`、`test_config_io.py`、`test_app.py`、`test_skills_ext.py`），不连真实 SSH |

在项目根目录运行单元测试：

```shell
python -m unittest discover            # 全部
python -m unittest tests.test_pool -v  # 单个文件
```

## 许可协议

本项目采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)（SPDX: `LicenseRef-MITNC-1.0`）。
