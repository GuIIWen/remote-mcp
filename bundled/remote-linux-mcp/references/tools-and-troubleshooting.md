# MCP 工具参数与分类排障参考

相对路径均以目标节点 `default_cwd` 为基准，支持 `~` 与 `~/...`。命令与文件检索类输出按 30,000 字符截断；`fleet_status` 与 `find_skills` 返回结构化 JSON。

## 1. 12 个 MCP 工具速查

| 分类 | 工具 | 权限要求 | 关键参数与行为 |
| --- | --- | --- | --- |
| 节点与认证 | `list_hosts` | 无 | 列出跳板机状态、白名单、所有节点路由、权限与连接状态 |
| 节点与认证 | `authenticate_bastion` | 无（需开启远程认证） | `code, bastion=""`；用用户实时一次性动态码拨号认证指定跳板机 |
| 节点与认证 | `reload_config` | 无 | 热更新 `[host.*]`、`[hosts]`、`[skills]` 与 `[daemon] remote_auth`/`gpu_poll_interval`，显式报告同名 Skill 冲突 |
| 节点与认证 | `reset_connections` | 无 | 关闭全部缓存 SSH 连接并清除拒绝/冷却状态 |
| 资源查卡 | `fleet_status` | 无（只读） | `hosts?, refresh=false, include_processes=false`；按物理宿主机归一化输出 `state`（`known`/`stale`/`error`/`never_polled`）、`candidate_gpu_ids`/`blocked_gpu_ids`/`unknown_gpu_ids`、`process_probe_complete`、每卡显存/进程与容器归属以及 `auth_required`/`next_action` |
| Skills 检索 | `find_skills` | 无（只读） | `query?, domain?, category?, layer?`；中英文关键词与领域/类目/职责层多维检索（最多返回 5 条摘要、层级元信息与 URI，并附类目 `README.md` 的 `overview_uri`，正文走 `read_resource`），附同名冲突告警 |
| 文件与命令 | `read_file` | `read_only` / `full` | `host, path, offset=1, limit=2000`；带行号读取，超过 1 MiB 自动远端 `awk` 读取 |
| 文件与命令 | `grep` | `read_only` / `full` | `host, pattern, path=".", glob="", context=0`；优先 `rg`，无则回退 `grep -rnE` |
| 文件与命令 | `glob_files` | `read_only` / `full` | `host, pattern, base="."`；支持 `**`，最多返回 200 条 |
| 文件与命令 | `exec` | `full` | `host, command, cwd="", timeout=60`（1–86400s）；超时终止远端进程 |
| 文件与命令 | `write_file` | `full` | `host, path, content`；原子写入并保留权限 |
| 文件与命令 | `edit_file` | `full` | `host, path, old_str, new_str, replace_all=false`；精确匹配替换（上限 32 MiB） |

## 2. 分类故障排查

### 连接与认证
- **MCP 服务连不上**：确认服务已启动且端口一致；桌面端点 **工具 → 检查 MCP 接入**（已绕过 `HTTP_PROXY`，验证本地服务发现与工具列表）。
- **返回 `bastion MFA verification code required` 或 `auth_required=true`**：核对目标 `bastion` 名称与 `auth_mode`；若为 `remote_mfa`，向用户索取实时一次性动态码 → 调 `authenticate_bastion(bastion, code)` → 重跑 `fleet_status(refresh=true)`；若为 `local_interactive`，在桌面窗口本地完成认证。
- **取消凭据弹窗后 10 分钟不再弹窗**：在桌面点 **服务 → 重新连接节点** 或节点 **重连选中** 立即重试。
- **密码节点锁定**：交互输入密码允许重试 3 次；配置文件写死的密码拒登 1 次即锁定，防止误锁账号。
- **`hop` 节点报 `ssh to <节点> on the bastion failed`**：在跳板机运行 `ssh -o BatchMode=yes <节点> hostname`，核对跳板机私钥、`authorized_keys` 与 `known_hosts`。
- **批量配置公钥**：运行 `go run ./cmd/setup-ssh-keys nodes.yaml --only <节点>` 并核对 SHA-256 主机密钥指纹。

### 权限与白名单
- **`host is read-only`**：节点 `access = "read_only"` 仅开放只读工具，需改为 `full` 并调用 `reload_config`。
- **`not in the allowed list`**：将节点别名或匹配模式加入 `[hosts] allowed` 后调用 `reload_config`（注意留空 `[]` 表示全部拒绝）。

### 查卡与 GPU 占用监控
- **`fleet_status` 出现 `never_polled`、`stale` 或 `unknown_gpu_ids`**：`-lazy` 首次查询为 `never_polled`，轮询间隔超过阈值则为 `stale`，传 `refresh=true` 即可重新探测；`process_probe_complete=false` 或存在未归属卡号的 GPU 进程时，相应卡会 fail-closed 归入 `unknown_gpu_ids`，请先按 `warnings` 排查后再决定是否用卡。

### Skills 分层与只读保护
- **同名 Skill 冲突**：按 `reload_config` / `find_skills` 中的冲突告警调整 `[[skills.sources]]` 的 `include` 白名单或移除重复本地目录。
- **只读 Skill 无法编辑或删除**：`readonly = true` 外部源（含任何包含只读子源的父目录）在桌面 UI 与全部变更接口均受写保护。
