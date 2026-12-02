---
name: remote-linux-mcp
description: Operate configured Linux nodes through the local Remote MCP service.
---

# Remote Linux MCP

Use `list_hosts` to find node aliases, routing, and access modes. Use `read_file`, `grep`, and `glob_files` for inspection. A node must grant full access before `exec`, `write_file`, or `edit_file` can be used.

Resolve relative paths against the node's configured working directory. When a tool reports an unknown result after connection loss, inspect remote state before reissuing the operation.

The Windows launcher is `start-go.bat`. The MCP endpoint is on the local loopback address shown at startup. Credentials and jump-host verification prompts stay in the local application.
