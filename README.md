# Remote MCP Go 原型

支持 `list_hosts` 和 `read_file`。后者从配置中选择一个经过认证的 SSH 直连节点，通过 SFTP 读取指定文本行。

## 本机运行

Windows 下从仓库根目录运行 [start-go.bat](start-go.bat)。它会优先读取 `config.toml`，文件缺失时使用随仓库提供的 `config.example.toml`。

```powershell
.\start-go.bat
.\start-go.bat 'D:\path with spaces\config.toml' '127.0.0.1:8767'
```

脚本支持工作区里的便携 Go，其他环境可通过 PATH 或 `REMOTE_MCP_GO_EXE` 指定 Go 1.25 或更新版本。也可以从仓库根目录直接编译。

```powershell
go test ./...
go build -o "$env:TEMP/remote-mcp-go.exe" .
& "$env:TEMP/remote-mcp-go.exe" -config .\config.example.toml
```

默认地址为 `http://127.0.0.1:8766/mcp`。可用 `-listen 127.0.0.1:端口` 指定测试端口。命令输出实际监听地址。示例配置使用回环测试节点，读取之前需填入本机测试节点的端口、用户、私钥与受信主机公钥。测试会生成临时密钥并启动独立的回环 SSH/SFTP 服务。

## 配置与行为

- 省略 `hosts.allowed` 可访问已配置的适用节点，显式 `[]` 拒绝全部。白名单支持别名、`*`、`?`，包含字符类和转义的规则会被拒绝。
- `direct` 使用显式私钥和 `known_hosts`。本机相对路径基于 TOML 所在目录。密钥签发证书、带口令的私钥、跳板路由及写入工具留待后续。
- 相对远端路径从 `default_cwd` 开始解析。省略目录时使用远端登录用户的 SFTP 目录。支持 `~` 和 `~/`。
- `read_file` 的 `offset` 从 1 开始，`limit` 默认 2,000。单次最多扫描 1 MiB，响应最多 30,000 字节。默认 SSH/SFTP 超时 20 秒，可用 `-timeout` 调整。
- 服务启动时读入配置，每个请求单独打开并关闭 SSH/SFTP 连接。

[重构方案](design/go-rewrite.md)
