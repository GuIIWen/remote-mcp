# 部署指南

方案是"架构 A"：`daemon.py` 常驻在你的 Windows 本机上，跳板机和内网目标 Linux 机器上**不需要安装任何东西**，你自己的 SSH 私钥也始终留在本机，不会上传到跳板机或目标机。

（唯一的例外是 `via = "hop"` 节点：这种节点本来就只有跳板机能免密登录，私钥在跳板机上而不是本机——daemon 不去碰这把私钥，只是让跳板机用它自己已有的 ssh 配置代跑命令，详见第 3、4 节。）

## 1. 本机环境

- Windows 上安装 [uv](https://docs.astral.sh/uv/)（免管理员权限的 Python 包管理器）：

  ```powershell
  irm https://astral.sh/uv/install.ps1 | iex
  ```

- Python 版本要求 **3.10 以上**（推荐 3.11+，因为 3.11 起 `tomllib` 是标准库，不用再装 `tomli`；本项目的超时/断线判定逻辑也依赖 3.11 之后 `TimeoutError` 与 `OSError` 的继承关系）。用 uv 拉一个：

  ```powershell
  uv python install 3.11
  ```

- 在项目目录下建虚拟环境并装依赖：

  ```powershell
  cd <REMOTE_MCP_DIR>
  uv venv --python 3.11
  uv pip install -r requirements.txt
  ```

### pywin32 的坑

`mcp[cli]` 在 Windows 上依赖 `pywin32`。如果用 `pip install --target <dir>` 这种方式装依赖（不经过标准的 venv 安装流程），pywin32 的安装后脚本 `pywin32_postinstall.py` 不会被执行，`pythoncomXX.dll` / `pywintypesXX.dll` 不会被复制到位，运行时会报：

```
ModuleNotFoundError: No module named 'pywintypes'
```

`uv pip install -r requirements.txt` 装进一个真正的 venv 通常不会踩这个坑；如果确实遇到，手动补跑一次安装后脚本即可：

```powershell
& ".venv\Scripts\python.exe" ".venv\Scripts\pywin32_postinstall.py" -install
```

（跑完可能会看到一条"You do not have the permissions to install COM objects"的警告——这是正常的，不影响 daemon 需要的 DLL 注册，可以忽略。）

## 2. 目录

项目文件放在本机任意目录即可，下文用 `<REMOTE_MCP_DIR>` 代表这个路径（例如 `D:\tools\remote-mcp`、`C:\Users\<you>\remote-mcp`，自己选一个稳定不会被误删的位置）。目录下应该有：

```
<REMOTE_MCP_DIR>\
├── config.toml
├── requirements.txt
├── pool.py
├── tools.py
├── daemon.py
├── setup_ssh_keys.py  # 可选：批量给直连节点配免密，见第 4 节
├── nodes.example.yaml # setup_ssh_keys.py 的节点列表模板
└── audit.jsonl        # 首次运行后自动生成（如果配置了 audit_log）
```

## 3. config.toml 填法

把 `config.example.toml` 复制一份改名成 `config.toml`，再按自己的环境填值（`config.example.toml` 里每个字段都有中文注释，`.gitignore` 已经排除了 `config.toml` 本身，放心填真实凭据）：

```powershell
cd <REMOTE_MCP_DIR>
copy config.example.toml config.toml
notepad config.toml
```

`config.toml` 里的节点分三类，用每个 `[host.x]` 段的 `via` 字段区分（省略 `via` 时默认是 `"bastion"`）：

```toml
[bastion]
host = "bastion.example.com"   # 跳板机地址，换成你实际的跳板机域名/IP
port = 22
user = "<跳板机用户名>"            # 你在跳板机上的登录用户名
key  = ""                      # 私钥路径；留空则用默认密钥对 (~/.ssh/id_*)
password = ""                  # 可选：填了就自动回答 keyboard-interactive 里的“密码”提示，验证码仍在终端输入；留空则全部手动输入
# keepalive_interval  = 15     # 可选：SSH 层保活间隔（秒），0 关闭；所有连接共用。默认 15
# keepalive_count_max = 8      # 可选：连续多少次保活无响应才判定断线。默认 8

[daemon]
port            = 8765         # daemon 监听的本地端口，仅 127.0.0.1
audit_log       = ""           # 留空不记录；填绝对路径（如 "D:/tools/remote-mcp/audit.jsonl"）则写 JSONL 审计日志
connect_timeout = 20           # 目标机建连超时（秒）；跳板机固定 120 秒（含输入 TOTP 的时间）
# heartbeat_interval = 60      # 可选：跳板机心跳间隔（秒），0 关闭。默认 60

[hosts]
allowed = ["dev1", "lab3", "lab4"]   # 支持 fnmatch 通配符；省略 allowed 不限制，allowed = [] 拒绝全部

# 走跳板机的节点：省略 via，或写 via = "bastion"
[host.dev1]
user        = "<远端用户名>"
default_cwd = "<远端家目录>"   # exec/read_file/grep/glob_files/write_file/edit_file 的默认工作目录
# hop 节点：目标机只有跳板机能免密登录，本机没有它的私钥（比如某些计算节点，私钥一直
# 留在跳板机上）。daemon 不会给这种节点开一条直连的隧道，而是让跳板机自己代跑
# `ssh <节点名> '<命令>'`，即执行的是跳板机上的 ssh，不是本机的。
[host.nmz01]
via         = "hop"
user        = "<远端用户名>"          # 选填：跳板机 ssh 到 nmz01 时用的 -l；留空则用跳板机自己的 ~/.ssh/config
port        = 22                    # 选填：跳板机 ssh 到 nmz01 时用的 -p；留空同上
default_cwd = "<远端家目录>"
# hop + 容器：命令在 nmz01 的 docker 容器里执行；段名 nmz01-ctr 是 MCP 里的节点名（也要写进 allowed）
[host.nmz01-ctr]
via            = "hop"
node           = "nmz01"            # 选填：跳板机实际 ssh 的目标；省略则等于段名
user           = "<远端用户名>"      # 跳板机 ssh 到 node 的 -l（不是容器内用户）
container      = "<容器名>"          # 容器名或 ID 前缀
container_user = "root"             # 选填：docker exec -u；省略则不传
default_cwd    = "/workspace/proj"  # 容器内路径
# 直连节点（密钥认证）：不经过跳板机，daemon 直接和这台机器的 sshd 建立连接
[host.lab3]
via         = "direct"
address     = "192.168.10.23"                # 必填：这台机器的地址（域名或 IP）
port        = 2222                           # 选填，默认 22
user        = "<远端用户名>"
auth        = "key"                          # "key" 或 "password"
key         = "C:/Users/<本机用户名>/.ssh/lab3_ed25519"  # 留空则回退到 [bastion] key，再回退到默认密钥对
cert        = ""                             # 如果用 OpenSSH 用户证书，填证书路径，和 key 配对使用
default_cwd = "<远端家目录>"

# 直连节点（密码认证）：password 留空则 daemon 启动时用 getpass 提示输入，不会明文写在这里
[host.lab4]
via         = "direct"
address     = "192.168.10.24"
port        = 22
user        = "<远端用户名>"
auth        = "password"
password    = ""                             # 留空 = 启动时交互输入；填了就直接用（仅一次机会，错了不重试）
default_cwd = "<远端家目录>"
```

字段说明：

| 字段 | 含义 |
|---|---|
| `bastion.host`/`port`/`user` | 跳板机地址和你的登录账号 |
| `bastion.key` | 留空则用 `~/.ssh/id_*` 默认密钥对；如果专门为这个 daemon 生成了一对独立的密钥，填这个私钥的绝对路径 |
| `bastion.password` | 选填，跳板机登录密码。跳板机总是先发密钥，然后在 keyboard-interactive 里逐条提示；填了这个字段后，提示文字像“密码”（含 password / passwd / 密码 / 口令，且不含 code / OTP / token / 验证码 / 动态 等字样）的那一条自动用它回答，其余（TOTP 验证码等）仍在 daemon 窗口输入，先问验证码还是先问密码都行。每次连接只自动发一次，服务端再问就说明密码错了，转为在窗口手动输入，不会反复用错密码去撞锁定策略。留空则和以前一样全部手动输入。改了要重启 daemon |
| `daemon.port` | daemon 的 HTTP 端口，只监听 `127.0.0.1`，不会暴露到局域网 |
| `daemon.connect_timeout` | 建立 SSH 连接（目标机）的超时时间，跳板机不受这个字段约束，固定 120 秒；命令执行超时是单独在每次工具调用里指定的，与这个字段无关 |
| `bastion.keepalive_interval` / `keepalive_count_max` | 选填，默认 15 / 8：SSH 层保活（每 15 秒一次，连续 8 次无响应判定断线）。跳板机和所有目标机连接共用这两个值。SSH 保活不算 channel 活动，防“空闲被踢”靠下面的心跳 |
| `daemon.heartbeat_interval` | 选填，默认 60，0 关闭：每隔这么多秒，在**已有**的跳板机连接上开一个真实 channel 跑 `true` 再关掉，制造 channel 活动。跳板机没连上时跳过，绝不会自己重连（不会凭空弹 TOTP）；失败只打印 `heartbeat failed`，不会断开连接。成功时只在第 1 次和之后约每小时各打印一行 |
| `hosts.allowed` | 目标机白名单，防止误操作连到没打算连的机器 |
| `host.<name>.user` | 该目标机上的登录用户名 |
| `host.<name>.default_cwd` | 该目标机的默认工作目录；`exec` 的 `cwd` 参数、`read_file`/`grep`/`glob_files`/`write_file`/`edit_file` 的相对路径参数，都会以这个目录为基准解析 |
| `host.<name>.via` | 省略或 `"bastion"`：通过跳板机连接（原有行为不变）。`"direct"`：daemon 直接连这台机器，不经过跳板机、不占用跳板机连接。`"hop"`：这台机器只有跳板机能免密登录，daemon 没有它的私钥；每次操作都是让跳板机自己执行 `ssh <节点名> '<命令>'`，命令实际跑在跳板机的 ssh 进程里 |
| `host.<name>.node` | 仅 hop 节点，选填：跳板机实际 `ssh` 的目标主机名；省略则等于段名。缓存、锁、并发限制仍按段名区分，所以多个段可以共用同一个 `node`（各配不同容器） |
| `host.<name>.container` | 仅 hop 节点，选填：容器名或 ID 前缀；设了就用 `docker exec -i` 在该容器里执行命令，`default_cwd` 变为容器内路径。字符集限字母、数字、`.`、`_`、`-` |
| `host.<name>.container_user` | 仅 hop 节点且已配 `container`，选填：`docker exec -u` 的值；省略则不传 `-u`。与 `user`（跳板机 ssh 到 node 的 `-l`）是两个不同字段 |
| `host.<name>.address` | direct 节点**必填**：这台机器的地址（域名或 IP）。bastion 路由的节点**可选**：隧道目标默认是节点名（由跳板机解析），跳板机解析不了时（日志里 `Temporary failure in name resolution`）在这里填 IP / 域名，端口用 `port`。hop 路由的节点不需要（用 `node` 字段），误填会打印警告并忽略 |
| `host.<name>.port` | direct 节点：SSH 端口，默认 22。hop 节点：选填，跳板机 ssh 到目标机时用的 `-p`；留空则由跳板机自己的 `~/.ssh/config` 或 ssh 默认值决定 |
| `host.<name>.auth` | direct 和 bastion 路由的节点：`"key"`（默认）或 `"password"`。bastion 路由用密码时，密码经跳板机隧道发给目标机。hop 路由的节点不支持（由跳板机上的 ssh 认证，用的是跳板机自己的私钥） |
| `host.<name>.key` / `cert` | direct / bastion + `auth="key"`：私钥路径（和可选的 OpenSSH 用户证书路径）。留空时的回退顺序是 `[host.x] key` → `[bastion] key` → 本机默认密钥对（`~/.ssh/id_*`） |
| `host.<name>.password` | `auth = "password"` 的 direct / bastion 路由节点才会使用：留空则 daemon 启动时弹窗（或终端 `getpass`）输入，提示里带节点名；填了就只用这一份密码尝试一次，认证失败不重试（避免触发远端账号锁定），也绝不会出现在日志、错误信息或 `list_hosts` 输出里。`auth` 是 key 时填了也不会使用（启动时会警告）；hop 节点不支持 |
| `host.<name>.known_hosts` | 选填，direct 节点：一个 `known_hosts` 文件路径，用来校验目标机的 host key。direct 节点不在跳板机后面，建议至少对密码认证的 direct 节点配置这个字段；留空则不校验（等同现在 bastion 路由节点的行为） |

**注意**：`<远端家目录>` 因集群而异，不一定是 `/home/<远端用户名>`（有的集群是 `/public/home/<远端用户名>` 这类形式）。请在远端执行 `echo $HOME` 确认后原样填入 `default_cwd`，写错会导致所有相对路径解析到不存在的目录。

`via = "hop"` 节点如果同时填了 `address`/`password`/`auth`/`key`/`cert`，daemon 启动时会打印警告并忽略这些字段——它们属于"daemon 直接连这台机器"的场景，hop 节点从头到尾都是跳板机在连，本机根本用不上这些字段。没有配置 `[bastion]` 却给某个节点写了 `via = "hop"` 是致命配置错误，daemon 会在启动时直接报错退出。

**hop 容器模式**：hop 节点配了 `container` 后，所有工具的命令都改为在目标节点的 docker 容器里执行（跳板机上实际跑的是 `ssh <node> 'timeout ... docker exec -i [-u <容器用户>] <容器名> bash -c <命令>'`）。要求：跳板机上的 ssh 用户在 `<node>` 上能直接运行 `docker`（无需 sudo），容器里有 `bash`、`stat`、`readlink`、`base64`、`timeout`（coreutils）。此时 `default_cwd` 和所有路径参数都是**容器内**路径。`node`/`container`/`container_user` 只在 `via = "hop"` 时有效，其它路由配了会打印警告并忽略；`container_user` 没配 `container` 同样警告；`container`/`container_user` 含字母、数字、`.`、`_`、`-` 以外的字符（或以 `-` 开头）是致命配置错误。容器不存在或没运行时，docker 的报错（`No such container` / `is not running`，退出码 125/126/127）会作为普通命令失败原样返回，daemon 不重试；`exec` 超时只会终止跳板机上的 ssh/docker 客户端，容器里已起的前台进程不一定被杀。

## 4. 密钥部署

daemon 用同一对本机私钥分别认证跳板机和目标机（目标机认证是通过 `tunnel=` 直接在跳板机连接上打隧道完成的，跳板机本身不会经手你的私钥，也不需要开 agent forwarding）。你需要：

1. 确认本机有一对可用的密钥（没有就 `ssh-keygen -t ed25519` 生成一对）。
2. 把**公钥**内容分别追加到跳板机和目标机的 `authorized_keys`：
   - 跳板机：`<远端家目录>/.ssh/authorized_keys`
   - 目标机（每台要访问的目标机都要做一遍，不管是走跳板机还是直连）：`<远端家目录>/.ssh/authorized_keys`
3. 权限要求（sshd 对权限过松的文件会直接拒绝，即使公钥内容正确）：
   ```bash
   chmod 700 <远端家目录>/.ssh
   chmod 600 <远端家目录>/.ssh/authorized_keys
   ```
4. 私钥**只放在本机**，不上传、不复制到跳板机或目标机。

跳板机额外要求开启 TOTP（keyboard-interactive）登录——这个通常是跳板机侧已有的策略，本文档不涉及配置它，只是 daemon 在连接时会走这个交互流程。

**direct 节点（`via = "direct"`，`auth = "key"`）同样要把公钥放到这台机器自己的 `authorized_keys`，路径同上——`<远端家目录>/.ssh/authorized_keys`（这台机器登录账号自己的家目录）。因为 direct 节点不经过跳板机，这一步是这台机器独立要做的，和跳板机、其它节点的 `authorized_keys` 互不影响。密码认证的 direct 节点（`auth = "password"`）不需要这一步。**

### 批量配置直连节点免密（setup_ssh_keys.py）

direct 节点多的时候，不用一台台手动追加公钥：只要这些机器目前能用**密码**直接登录，就可以用 `setup_ssh_keys.py` 一次配好，之后把它们改成 `auth = "key"`。它只连 YAML 里写的 `ip:port`，**不经过跳板机**，所以只适用于本机能直连的机器；走跳板机的节点和 hop 节点仍按上面的方式处理。

对每个节点，脚本依次做四步，哪一步失败就在结果里标出哪一步：

1. **登录**：只用密码登录（不先试本机密钥，免得失败次数被算进远端的锁定策略）。
2. **记录主机指纹**：把对方的 host key 自动写进本机 `~/.ssh/known_hosts`，之后脚本和手动 `ssh` 都不会再问 "Are you sure you want to continue connecting?"。如果这台机器之前记录过**不同**的指纹，旧记录保留、追加新的，并在结果里提示"指纹与旧记录不同"——确认是机器重装过，而不是连错了机器。
3. **安装公钥**：把本机公钥追加到对方的 `~/.ssh/authorized_keys`，顺带把 `.ssh` 和 `authorized_keys` 的权限设成 700 / 600（有 SELinux 时还会 `restorecon`）。已经有这把公钥就跳过，重复运行不会重复添加。
4. **免密验证**：只用密钥重新登录一次，并按 `known_hosts` 校验指纹，确认以后 `ssh` 真的不需要密码。

**用法：**

1. 依赖：`pyyaml` 已在 `requirements.txt` 里，按第 1 节 `uv pip install -r requirements.txt` 装过即可。
2. 本机要有密钥对，默认用 `~/.ssh/id_ed25519`（和同名 `.pub`）；没有就先 `ssh-keygen -t ed25519`。
3. 复制模板并填写：

   ```powershell
   copy nodes.example.yaml nodes.yaml
   ```

   ```yaml
   defaults:              # 节点里没写的字段从这里取
     port: 22
     user: yourname
     # password: "共用密码"

   nodes:
     lab3:
       ip: 192.168.10.23
       port: 2222
       password: "lab3 的密码"
     lab4:
       ip: 192.168.10.24  # 没写 password：运行时会逐个提示输入
   ```

   `nodes.yaml` 里是明文密码，已加入 `.gitignore`；配完建议直接删掉，或至少把密码删掉。

4. 运行：

   ```powershell
   uv run setup_ssh_keys.py nodes.yaml
   uv run setup_ssh_keys.py nodes.yaml --only lab3,lab4   # 只处理部分节点
   ```

   | 参数 | 说明 |
   |---|---|
   | `--only a,b` | 只处理这些节点（名字必须在 YAML 里，否则直接报错退出） |
   | `--key <路径>` | 换一把私钥，公钥取同名 `.pub`；默认 `~/.ssh/id_ed25519`。私钥有口令时会提示输入 |
   | `--concurrency N` | 同时处理几个节点，默认 5 |
   | `--retries N` | 每个节点最多尝试几次，默认 3（间隔 2s、4s……递增） |
   | `--timeout 秒` | 单次建连 / 远端命令超时，默认 15 |

   网络超时、连接断开之类的失败会自动重试；**密码被拒绝不重试**，只试一次，避免触发 `pam_faillock` 之类的账户锁定。

5. 看结果：运行中逐个打印进度，最后输出汇总：

   ```
   ==== 汇总：成功 1，失败 1，用时 3.2s ====
     OK    lab3         yourname@192.168.10.23:2222  指纹已记录；公钥已安装；免密验证通过
     FAIL  lab4         yourname@192.168.10.24:22
           第 1 次：登录失败（PermissionDenied: ...）
           密码被拒绝，不再重试（避免触发账户锁定）
   ```

   退出码：`0` 全部成功；`1` 有节点失败；`2` YAML 格式不对或本机密钥读不出来（这种情况一台都不会连）。修好失败的节点后直接用 `--only` 重跑即可，已经配好的节点会显示"已存在"。

6. 改 `config.toml`：把成功的节点改成 `auth = "key"`、删掉 `password`。主机指纹已经记在本机 `known_hosts` 里，可以顺手给这些节点配上 `known_hosts = "C:/Users/<you>/.ssh/known_hosts"` 开启 host key 校验。

注意：指纹是按 YAML 里的 `ip`（非 22 端口时是 `[ip]:port`）记录的，`config.toml` 里这个节点的 `address` 要和 YAML 里的 `ip` 写成一样，校验才能匹配上。

**hop 节点（`via = "hop"`）完全不涉及本机密钥**——本机既没有、也不需要它的私钥。需要的是跳板机自己能免密 `ssh` 到这台机器：私钥放在跳板机上（不是本机），且跳板机上已经把它的公钥加进了这台机器的 `authorized_keys`。这套配置通常是集群内网已经有的（跳板机到计算节点互信），本项目不负责生成或分发这把私钥。部署前建议登录跳板机手动自检一次：

```bash
ssh -o BatchMode=yes nmz01 hostname
```

能直接打印出 `nmz01` 的 hostname、不弹密码或密钥口令提示，才说明 daemon 这边能正常工作；如果这一步本身就卡住或报错，要先在跳板机上把它解决，而不是去改 daemon 的配置。

## 5. 启动 daemon

**推荐：图形界面。** 双击 `start-app.bat`（或 `python app.py`）打开窗口，点菜单 服务 → 启动服务；跳板机验证码 / 直连节点密码改为弹窗输入，日志显示在窗口里。功能都在顶部导航栏：服务（启动 / 停止 / 退出）、配置（配置编辑）、工具（复制 MCP 地址 / claude 注册命令、清空日志）。窗口右侧是可折叠、可拖动的节点状态面板，连接失败的节点会直接显示原因。配置编辑是图形化编辑器：可改 `[bastion]` / `[daemon]` / `[hosts]` 和每个节点的全部字段，新增、删除、重命名节点和跳板机；保存时先校验再写回 `config.toml`（注释不会保留，旧版备份为 `config.toml.bak`）；服务运行中保存，节点和白名单的改动会立即热更新，跳板机和 daemon 的改动需停止后重新启动。窗口日志同时写入项目目录的 `app.log`。下面的命令行方式仍然可用，二者跑的是同一套服务，不要同时开（同一个端口）。

命令行方式：

```powershell
cd <REMOTE_MCP_DIR>
uv run daemon.py
```

daemon 启动时会立即连接跳板机，并在**这个窗口**里提示输入 TOTP 验证码（或密码，取决于跳板机的 keyboard-interactive 挑战内容；配置了 `bastion.password` 时密码提示会自动回答，只剩验证码要输）。输入一次后，这次进程运行期间不需要再输入，除非：

- 手动调用了 `reset_connections` 工具，或
- 跳板机连接因为网络问题 / 空闲超时被断开，下一次工具调用触发重连时。

以上两种情况都会**再次在 daemon 窗口弹出 TOTP 提示**，而且是阻塞式的——重连协程会一直等在那里，直到有人在这个窗口里输入验证码为止。这意味着：

> **daemon 必须运行在一个你能随时切回去、保持前台可交互的窗口里**（一个独立的 PowerShell 窗口、或者 Windows Terminal 的一个常驻标签页）。不要把它扔进看不到输出、也没法输入的后台任务里，否则一旦触发重连，所有工具调用会一直卡住直到有人发现并去那个窗口输入 TOTP。

**验证码弹窗的行为**：需要验证码的节点（跳板机、`auth = "password"` 的节点）一次只弹一个窗口，逐个连接，每个节点的连接超时从轮到它时才开始计时；取消 / 关闭弹窗视为“稍后再说”，该节点（跳板机）10 分钟内不再弹窗，期间的重试和后台重连会直接失败并写日志；菜单 服务 → 重新连接节点会清除这个冷却并重新连接全部节点；弹窗弹出后若超过连接超时没填，窗口会随连接放弃而自动关闭。

**启动后会主动连接所有已配置的节点**（bastion / direct / hop，不再等第一次调用）：跳板机登录完成后，daemon 在后台并发连接每个节点，日志里每个节点一行 `[connect] <节点> ok (0.8s)` 或 `failed: <原因>`，状态面板里失败的节点会显示原因。不影响服务启动，连不上的节点之后调用时仍会按需重试。运行中通过 `reload_config` 或配置编辑保存新增 / 修改的节点，也会立刻主动连接。

**如果配置了 direct + `auth = "password"` 的节点，且对应的 `password` 字段留空，daemon 启动过程中还会额外弹出一次或多次密码提示**（提示文字里带节点名，比如 `[lab4] password:`），同样在这个窗口里输入，输入不回显。这一步和跳板机的 TOTP 提示是独立的、顺序发生的（先处理密码节点，再连跳板机），都发生在同一次 `uv run daemon.py` 启动过程中。如果交互输入的密码连续错误达到 3 次，或者配置文件里写的密码本身就是错的，daemon 会打印一条提示、跳过这台机器，不会阻塞其它节点或跳板机的启动；也不会因为个别 direct 节点一时连不上（网络不通/超时）而卡住启动——这种情况只打印警告，等第一次调用这个节点时再按需重连。

### 配置热更（reload_config）

`config.toml` 只在启动时读一次；运行中改了 `[host.*]` / `[hosts]`（加节点、改白名单、改字段），调用 MCP 工具 `reload_config`（无参数）即可生效，不用重启 daemon：

- 重新读取并校验 `config.toml`。文件不存在、TOML 语法错、校验报错时，保留旧配置不变，返回错误信息。
- 成功时返回摘要：新增的节点、删除的节点、配置变化的节点、白名单是否变化，以及校验产生的警告。
- 被删除或有变化的节点，缓存的连接和状态会被关闭，下次调用按新配置重建；没变化的节点连接保持不动。跳板机连接不会因热更断开，也不会再要 TOTP。
- `[bastion]` / `[daemon]` 不会被热更应用（继续沿用启动时的值），有变化时返回里会提示需要重启 daemon。
- `password` 留空的 direct + `auth = "password"` 节点：热更时不会弹提示（工具调用里没有终端），返回里会点名“需要重启 daemon 后输入密码”；重启前调用该节点会以空密码认证并报 `PermissionDenied`。密码写在配置文件里的节点则直接生效。
- `reset_connections` 只是断开重连，不会重新读配置。
- 安全：`reload_config` 对客户端开放，客户端如果能编辑 `config.toml`，就能自行放宽 `[hosts] allowed`。

## 6. 接入 Claude Code / Codex

**Claude Code：**

```powershell
claude mcp add --transport http --scope user remote-linux http://127.0.0.1:8765/mcp
```

`--scope user` 让本机所有项目都能直接用这个 MCP server。

**Codex：**

编辑 `~/.codex/config.toml`，加入：

```toml
[mcp_servers.remote-linux]
url = "http://127.0.0.1:8765/mcp"
```

（如果用的是不支持 `url` 字段的旧版 Codex，需要用 `mcp-remote` 做 stdio→HTTP 桥接，具体写法参考设计文档第 8 节。）

## 7. 验证接入

daemon 启动、TOTP 输入完成后，依次验证：

1. **`list_hosts`**：确认跳板机状态是 `connected`，`configured hosts` 里能看到 `dev1`；hop 节点会显示成 `hop via bastion`，连接状态跟着跳板机走（跳板机 `connected` 时它也是 `connected`，不是单独一条连接）。
2. **`exec(host="dev1", command="pwd")`**：预期返回该节点配置的 `default_cwd`（即 `<远端家目录>`，因为没传 `cwd` 参数时 `exec` 会先 `cd` 进 `default_cwd` 再执行命令）。
3. **`read_file(host="dev1", path="一个已知存在的文件")`**：确认能读到内容，行号格式正确。
4. 如果要验证路径解析的一致性，可以试 `exec(host="dev1", command="ls some_dir")` 之后再 `read_file(host="dev1", path="some_dir/some_file")`——两者应该指向同一个文件。
5. 配置了 hop 节点的话，额外用它跑一遍 `exec`/`read_file`/`write_file`/`edit_file`——这几个工具对 hop 节点的外部行为应该和 bastion 节点完全一致，区别只在内部是跳板机代跑 ssh 还是 daemon 自己直连/打隧道。

## 8. 排障

| 现象 | 可能原因 / 处理 |
|---|---|
| 启动后 daemon 窗口没有 TOTP 提示，卡住不动 | 检查 `config.toml` 里 `bastion.host`/`port`/`user` 是否正确；也可能是网络不通，等 120 秒后超时；启动时会重试 3 次，之后 daemon 照常运行，而不是一直卡着——如果一直卡着超过这个时间还没反应，说明连接本身没有建立（比如端口被防火墙拦截），检查网络连通性 |
| 连接超时（`connect_timeout` 报错） | 检查跳板机地址/端口是否可达（`Test-NetConnection <host> -Port 22`）；如果跳板机本身响应慢，适当调大 `config.toml` 里的 `connect_timeout`（只适用于目标机，跳板机固定 120 秒） |
| 报错提示 `MaxSessions` 相关，或者并发调用工具时偶尔失败 | sshd 默认限制单条连接最多 10 个并发 channel，daemon 对每台目标机限制了 8 个并发（留 2 个余量给 SFTP），如果还是触发，检查是不是有其它进程也在用同一条连接，或联系跳板机管理员确认 `MaxSessions` 配置 |
| 空闲一阵后 daemon 又要 TOTP | 跳板机连接被断了。daemon 窗口会打印一行 `[bastion] connection lost: ...`，带上连接存活时长、距上次使用的空闲时长，以及若干 `hint:` 行：`age ~1h` 之类整数时长 = 固定会话时长上限；`idle ... 整数` = 空闲超时策略；`exc=None` = 对端主动关闭（策略踢人）；`keepalive failure` / `connection lost without a DISCONNECT` = 网络问题。心跳（`heartbeat_interval`）防的是“channel 无活动被踢”，对固定时长上限无效 |
| 改了 `config.toml` 但没生效 | 调用 `reload_config`（`[host.*]` / `[hosts]` 不用重启）；改 `[bastion]` / `[daemon]` 或需要交互输入密码的节点要重启 daemon |
| 报错 `Host '...' is not in the allowed list` | `config.toml` 的 `[hosts] allowed` 白名单里没有这台机器，按需加上（支持 `fnmatch` 通配符），或者确认没有手滑写错主机名 |
| daemon 启动报端口被占用 | `config.toml` 里的 `daemon.port` 和本机其它程序冲突，改成一个空闲端口，同时同步更新 `claude mcp add` / Codex 里配置的 URL |
| TOTP 输错 / 认证失败 | 启动时最多可重试 3 次；仍失败时 daemon 照常运行并打印“尚未登录”，第一次需要跳板机的调用会在 daemon 窗口再次要求验证码，无需重启 |
| 配了 `bastion.password` 还是让手动输密码 | 说明那条提示的文字没被识别成密码提示（比如不含 password/密码，或者同时含 code/OTP 等字样），或者自动发送的密码被拒、服务端又问了一次。看窗口里的提示原文：自动回答时会打印 `... (using [bastion] password from config)`；没有这行就是没识别，有这行之后又被问，就是密码写错了 |
| 直连密码错误或被锁 | 交互输入的密码连续错 3 次，或配置文件里 `password` 字段本身就是错的，daemon 会打印提示并跳过这台机器，不阻塞启动；确认密码正确后重新 `uv run daemon.py`，或者手动调用 `reset_connections` 后重试该节点。如果远端账号已经因为多次失败被锁，需要先在目标机上解锁（这不是本工具能处理的） |
| direct 节点连不上 | 先确认 `config.toml` 里这个节点的 `address`/`port` 正确、网络可达（`Test-NetConnection <address> -Port <port>`）；direct 节点不经过跳板机，所以跳板机状态正常不代表 direct 节点能连上。密钥认证失败会报 `PermissionDenied`，检查公钥是否已经放到这台机器的 `authorized_keys`（见第 4 节）；网络不可达或超时只在启动时打印警告，不影响其它节点，下一次调用这个节点时会按需重连并把真正的错误返回 |
| `setup_ssh_keys.py` 报“免密验证失败” | 前三步都成功、只有最后的纯密钥登录失败：多半是远端 sshd 的 StrictModes 嫌家目录权限过松（家目录本身不能是 group/other 可写，`chmod go-w ~`），或 `sshd_config` 里 `PubkeyAuthentication no` / `AuthorizedKeysFile` 指向了别的路径，需要在目标机上处理；如果报的是 host key 不匹配，检查本机 `known_hosts` 是否被别的工具改过 |
| `setup_ssh_keys.py` 报“登录失败（超时）” | 和 direct 节点连不上一样，先 `Test-NetConnection <ip> -Port <port>` 确认可达；网络慢可以加大 `--timeout` |
| hop 节点报 `ssh to <节点> on the bastion failed: ...`（对应 ssh 退出码 255） | 说明跳板机上的 `ssh <节点名>` 本身失败了，跟 daemon/本机配置无关，daemon 也不会重试这类失败。先登录跳板机手动跑 `ssh -o BatchMode=yes <节点名> hostname` 复现：常见原因是跳板机上没有这台机器的私钥、这台机器的 `authorized_keys` 没加跳板机的公钥、host key 变了，或者 `user`/`port` 填得跟跳板机 `~/.ssh/config` 里的不一致 |
| `ConfigError: [host.x] via="hop" 有 ... 需要 [bastion] 段` | hop 节点必须有 `[bastion]` 配置（所有命令都要经跳板机代跑）；补上 `[bastion]`，或者如果这台机器本机能直连，改成 `via = "direct"` |
| hop 节点并发调用偶尔失败、或报跟 session 数量有关的错误 | 所有 hop 节点共用同一条跳板机连接，daemon 对全部 hop 流量合计限制了 8 个并发 session（留给跳板机自己 sshd `MaxSessions` 一点余量）；如果同时有大量 hop 调用在跑，属于预期的排队等待，不是错误 |

## 9. 远端机器的要求

**跳板机和目标机不需要安装任何组件，也不需要在 `<远端家目录>` 下建立任何服务目录。** 唯一需要的远端改动是第 4 节里的 `authorized_keys` 配置——除此之外，所有逻辑（连接池、超时控制、命令拼接、审计日志）都跑在本机的 daemon 进程里，远端只是被 SSH/SFTP 到的普通目标。

## 10. 多跳板机

`[bastion]` 可以换成多张 `[bastion.<名字>]` 表（字段相同），节点用 `bastion = "<名字>"` 绑定走哪一台：

```toml
[bastion.a]
host = "bastion-a.example.com"
user = "yourname"

[bastion.b]
host = "bastion-b.example.com"
user = "yourname"

[host.nmz01]
via     = "hop"
bastion = "a"
```

- 原来的单个 `[bastion]` 继续兼容，当作名为 `default` 的那一台。
- 只配置一台跳板机时，节点的 `bastion` 字段可省略；配置了多台时，所有 `via = "bastion"`（默认）和 `via = "hop"` 的节点**必须**写 `bastion`，漏写或名字不存在会在启动 / 保存时报错。`via = "direct"` 的节点不经过跳板机，不需要也不应该写。
- 启动时逐台登录，验证码弹窗和提示里会带上跳板机名字（如 `[a] Verification code:`）。
- 每台跳板机有自己的连接、锁和心跳；某台断线只会清掉经它连出去的节点，其它跳板机和 direct 节点不受影响。
- `list_hosts` 和图形界面的节点状态面板会显示每台跳板机的状态，以及节点走的是哪一台。
