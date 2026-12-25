---
name: remote-linux-mcp
description: 使用、配置或排障 Remote MCP Go 时调用：包括查 GPU/DCU 实时占用与可用卡、远程执行命令与读写文件、通过远程动态码认证跳板机、按需检索与管理服务端 Skills，或首次部署与编辑 config.toml。
---

# Remote MCP

**让 AI 在你已授权的 Linux 机器上安全干活：随时看清谁在用卡、稳连跳板机、按需取用专业 Skills。**

## 我要做什么 → 先做什么

| 我要做什么 | 先做什么 |
| --- | --- |
| 首次接入核对权限 | `list_hosts` |
| 找可用 GPU / DCU | `fleet_status(refresh=true, include_processes=true)` → 只把 `state=known` 且 `process_probe_complete=true` 的 `candidate_gpu_ids` 当候选卡 |
| 远程查看、搜索或改文件、跑命令 | 只读优先用 `read_file` / `grep` / `glob_files`；写入与执行用 `write_file` / `edit_file` / `exec`（需节点 `access="full"`） |
| 查找非核心专业技能 / 类目总览 | `find_skills(query?, domain?, category?, layer?)` → 用 `read_resource` 读取返回的 `skill://<path>/SKILL.md` 或类目 `skill://<category>/README.md` |
| 跳板机断线需远程认证 | 先确认目标跳板机名与 `auth_mode="remote_mfa"` → 向用户要实时一次性动态码 → `authenticate_bastion(bastion, code)` → 重跑 `fleet_status(refresh=true)` |

## 三条铁律（必须遵守）

1. **绝不泄露静态凭据**：严禁提交 `config.toml`，严禁经对话索取或传递静态密码；仅在开启远程认证模式时允许通过 `authenticate_bastion` 提交用户实时一次性动态码（服务端不落盘、不写审计日志，但动态码仍经过聊天客户端，切勿在未确认目标跳板机前让用户发码）。
2. **绝不凭猜测占卡**：`vram_low_heuristic`（MiB 模式下 `<1024 MiB` 且 `<5%`；百分比回退模式下仅 `<5%`）仅供观测。遇到 `state != known`、`process_probe_complete=false` 或 `unknown_gpu_ids` 不得当成空闲卡，启动任务前先带 `include_processes=true` 确认目标卡无他人进程。
3. **结果未知绝不盲重跑**：命令或写操作中途断线返回结果未知时，先只读核查远端实际状态，禁止盲目重复启动容器或重试写操作。

## 关键边界说明

- **分层 Skills 与只读源**：自动识别技能源根目录的 `registry.json`（`tier` 映射为职责层 `infra`/`methodology`/`benchmark`、`path` 首段映射为类目如 `deploy`/`inference`/`eval`）及各 `<category>/README.md` 类目总览。在 `list_mode="auto"`（默认）或 `"core"` 下配置 `[skills] core`、`core_layers` 或 `core_categories` 后，握手与 `prompts/list`、`resources/list` 仅展开核心技能并按职责层分组（显式设 `list_mode="all"` 时仍展开全量），全量技能及类目 README 仍可通过 `find_skills` + `read_resource` 按需获取；`[[skills.sources]]` 默认 `readonly=true` 且支持 `include`/`layers`/`categories` 过滤，同名冲突会显式报告 `active` 与 `shadowed` 来源。

## 详细参考（按需读取）

使用 `read_resource` 按需加载：
- 部署、首次启动、客户端接入与 `config.toml` 全量配置：`skill://remote-linux-mcp/references/setup-and-config.md`
- 12 个 MCP 工具完整参数与分类排障手册：`skill://remote-linux-mcp/references/tools-and-troubleshooting.md`
