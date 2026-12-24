---
name: remote-linux-mcp
description: 使用、配置或排障 Remote MCP Go 时调用：包括查 GPU/DCU 占用与租约、启动/恢复/停止单机受管 Docker 实验、通过远程动态码认证跳板机、按需检索与管理服务端 Skills，或首次部署与编辑 config.toml。
---

# Remote MCP

**让 AI 在你已授权的 Linux 机器上干活：随时看清谁在用卡、断线后能接着做、停服后能确认资源已经归还。**

## 我要做什么 → 先做什么

| 我要做什么 | 先做什么 |
| --- | --- |
| 首次接入核对权限 | `list_hosts` |
| 找可用 GPU / DCU | `fleet_status(refresh=true, include_processes=true)` → 只把 `state=known`、`process_probe_complete=true`、`lease_state=none` 的 `candidate_gpu_ids` 当候选卡 |
| 启动受管实验 | 先确认候选卡与占用，再调用 `job_start`（默认要求远端 TTL 自动回收保障，启容器前自动再验一次实时进程与显存） |
| 断线或换 Agent 接手 | 有 `job_id`：`job_status(host, job_id)`（纯查看传 `inspect_only=true`）；**没有 `job_id`**：先 `job_list(include_finished=true)` 按时间/卡号/实验问题定位 |
| 停止实验并归还卡 | `job_stop(host, job_id)` → 确认返回 `lease_state="released"` 且 `cleanup_status="verified"` |
| 查找非核心专业技能 | `find_skills(query, domain?)` → 用 `read_resource` 读取返回的 `skill://<name>/SKILL.md` |
| 跳板机断线需远程认证 | 先确认目标跳板机名与 `auth_mode="remote_mfa"` → 向用户要实时一次性动态码 → `authenticate_bastion(bastion, code)` → 重跑 `fleet_status(refresh=true)` |

## 四条铁律（必须遵守）

1. **绝不泄露静态凭据**：严禁提交 `config.toml`，严禁经对话索取或传递静态密码；仅在开启远程认证模式时允许通过 `authenticate_bastion` 提交用户实时一次性动态码（服务端不落盘、不写审计日志，但动态码仍经过聊天客户端，切勿在未确认目标跳板机前让用户发码）。
2. **绝不凭猜测占卡**：`vram_low_heuristic`（MiB 模式下 `<1024 MiB` 且 `<5%`；百分比回退模式下仅 `<5%`）仅供观测。遇到 `lease_state` 为 `unchecked` / `stale` / `unknown` / `cleanup_pending`，或 `process_probe_complete=false`，不得占卡。
3. **结果未知绝不盲重跑**：命令或 `job_start` 中途断线返回结果未知时，先只读核查或调 `job_status` / `job_list`，禁止盲目重复启动容器或重试写操作。
4. **绝不误杀、绝不假释卡**：受管任务停服必须校验 `container_id + StartedAt` 与定向卡释放三重断言（绝不用全局 `kfd=0`）。遇到 `ownership_mismatch` 或 `cleanup_pending` 时禁止强杀非自有容器，也不得假标空闲。

## 关键边界说明

- **合作式租约共享范围**：同物理机租约依赖远端共享状态目录（`[jobs] remote_state_dir`）。若同一台物理机通过不同 SSH 账号访问且使用各自默认 `$HOME`，或经不同路由配置，**不会自动共享同一份租约**；多账号共用物理机时必须在 `[jobs] remote_state_dir` 显式配置统一共享目录。
- **无人值守自动回收**：`job_start` 默认 `require_auto_reclaim=true`。若宿主机既无开启 lingering 的 `systemd-run`，也无法拉起 detached sentinel，会在启容器前直接拒绝；仅在人工明确接管清理责任时传 `require_auto_reclaim=false`。
- **查询副作用**：`job_status` 默认在检测到容器已退出或 TTL 已到期时自动执行定向释卡验收；若仅需只读查看不改动远端状态，请传 `inspect_only=true`。
- **分层 Skills 与只读源**：在 `list_mode="auto"`（默认）或 `"core"` 下配置 `[skills] core` 后，握手与 `prompts/list`、`resources/list` 仅展开核心技能（显式设 `list_mode="all"` 时仍展开全量），全量技能仍可通过 `find_skills` + `read_resource` 按需获取；`[[skills.sources]]` 默认 `readonly=true`，同名冲突会显式报告 `active` 与 `shadowed` 来源。

## 详细参考（按需读取）

使用 `read_resource` 按需加载：
- 部署、首次启动、客户端接入与 `config.toml` 全量配置：`skill://remote-linux-mcp/references/setup-and-config.md`
- 17 个 MCP 工具完整参数与分类排障手册：`skill://remote-linux-mcp/references/tools-and-troubleshooting.md`
