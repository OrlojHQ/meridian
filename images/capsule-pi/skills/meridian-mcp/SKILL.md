---
name: meridian-mcp
description: Call Station MCP tools from Pi with meridian-mcp. Use it when a tool lives on the Station rather than in this Capsule.
---

# Station MCP tools

This Capsule can call MCP servers the operator registered on the Station.
Those servers are not running until a tool is called, and their credentials
never enter the Capsule. Pi has no MCP client, so use the `meridian-mcp` CLI.

1. List the tools of a server:

   ```sh
   meridian-mcp list SERVER
   ```

   `SERVER` is the name the operator chose, such as `mail`.

2. Call a tool. Arguments are JSON on stdin or after `--json`:

   ```sh
   printf '%s' '{"query":"inbox"}' | meridian-mcp call mail list
   ```

A hidden tool is absent from `list` and a direct call is rejected. The
harness still asks before a tool runs unless the operator turned on general
auto-approve.
