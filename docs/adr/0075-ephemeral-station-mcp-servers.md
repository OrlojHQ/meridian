# ADR 0075: Ephemeral Station MCP servers

- Status: Accepted
- Date: 2026-12-07
- Amends: ADR 0001 (product boundary), ADR 0006 (credential boundary),
  ADR 0014 (credential broker), ADR 0024 (personal harness setups),
  ADR 0045 (profile MCP tools skip harness prompts)
- Extends: ADR 0037 (local provider gateway), ADR 0046 (per-user identity),
  ADR 0054 (Station git gateway), ADR 0058 (renew stale session connections)

## Context

Operators want MCP tools (mail, issue trackers, internal APIs) available to
every coding harness without a container that runs all day, and without
putting those credentials inside a Capsule. A Capsule is hostile (ADR 0006).
A profile-registered MCP server such as `meridian-coord` is trusted image
metadata and skips harness permission prompts (ADR 0045, ADR 0063). A server
an operator configures is not that. It must not inherit the bypass, and its
secrets must stay on the Station.

Workspace-local MCP servers stay inside the Capsule. This ADR does not mount
a Capsule's `/workspace` into a Station MCP container, and it does not let
that container reach a Capsule's loopback dev servers.

## Decision

`meridiand` manages ephemeral MCP servers for the installation's users.

### Registration and the cached catalog

A user registers a server once: a name (`[a-z0-9-]{1,48}`, unique for that
user), an image reference, an optional command, an idle timeout, and sealed
secrets. On save, and on an explicit refresh, meridiand resolves the image
tag to an immutable `name@sha256:…` digest and stores both the reference the
user typed (`image`) and the pinned digest (`resolved_image`). Every probe
and every later container starts from `resolved_image` only. A reference
that is not pinned is rejected at launch.

The probe is one container. It speaks MCP `initialize` and `tools/list`, and
`resources/list` and `prompts/list` when the server offers them. The catalog
snapshot is stored in SQLite. The container is then removed. At rest, zero
MCP containers are running.

### What a Capsule sees

Servers are authorized per Project. Creating a Capsule pins that Project's
authorized servers (minus any the operator turns off for that Capsule) into
`capsule_mcp_servers`. The pin does not change if the Project's list changes
later.

The Station serves `/mcp-gateway/{serverName}` on the same listener as the
provider gateway and the git gateway (ADR 0037, ADR 0054), and on the API
listener when `--provider-gateway-url` is set. The protocol is MCP
Streamable HTTP. A Capsule authenticates with a memory-only bearer lease
bound to its owner, Capsule, Project, and the pinned server ids. The lease
lives 24 hours and is revoked when the Capsule pauses, stops, or is deleted.
A renewed session (ADR 0058) is a new session start, which mints a new lease.

`initialize`, `tools/list`, `resources/list`, `prompts/list`, and `ping` are
answered from the stored catalog. No container starts. Hidden tools are
omitted. The first `tools/call`, `resources/read`, or `prompts/get` starts
one container for the key below, coalesced with `singleflight`, replays
`initialize`, and forwards the call. While it is starting, the gateway emits
`notifications/progress` (`Starting <name> MCP server…`) so the harness
client stays alive. A sliding idle timer then stops and removes the
container. `idle_timeout_seconds = 0` ties the container to the Capsule
instead of the timer.

Warm containers are keyed by `(owner, project, server)` or, when the timeout
is the Capsule's lifetime, by `(owner, capsule, server)`. They are never
shared across users or Projects. `--max-warm-mcps` (default 16) caps how
many may run at once.

### Credentials

Env and mount-path file secrets are sealed with the installation credential
KEK. The authenticated data binds the server id, the owner's user id, the
server name, and which map it is, so a ciphertext moved to another user or
another server does not open. The API returns key names and mount paths, never
values.

Env values are placed only in the ephemeral container's process environment.
File secrets are written to a private directory under the Docker state dir
(`0700` directory, `0400` files), bind-mounted read-only, and removed when
the container stops or fails to start. Nothing is written into the Capsule
filesystem except a short-lived gateway lease (`0600`, outside `/workspace`)
and the gateway CA bundle already used for the provider gateway.

Audit records and events store ids, the tool name, whether the call woke a
container, the duration, and the outcome. They do not store arguments,
outputs, or secret values.

### Container hardening

MCP containers run with `CapDrop ALL`, `no-new-privileges`, a read-only root
filesystem, a bounded `/tmp` tmpfs, memory, CPU, and PID limits, and no
Docker socket. The image user is kept when it is not root; otherwise the
container runs as uid 65534. Containers are labeled
`meridian.managed=true` and `meridian.kind=mcp` (under the provider label
prefix) so meridiand can reap orphans on startup and shutdown.

### Harness prompts

`--mcp-server` stays trusted and still skips harness permission prompts for
official profile servers such as `meridian-coord` (ADR 0045). Station
servers are registered with `--untrusted-mcp-server` and `Trusted: false`.
`trustedMCPServer`, `trustedClaudeTool`, and `trustedACPToolCall` match only
`Trusted == true`. Untrusted servers are still wired into Claude Code, Codex,
and ACP the same way, and their tool calls still raise a harness permission
prompt unless the operator turned on general auto-approve (ADR 0068).

Per-tool policy is `allow`, `ask`, or `hidden`. Hidden tools are absent from
`tools/list` and a direct call is rejected with JSON-RPC `-32601`. `allow`
and `ask` are both forwarded. `ask` is the harness permission prompt, because
the server is untrusted. `allow` records that the operator expects the tool
to run when that prompt (or general auto-approve) permits it. It does not
mark the server trusted.

Pi has no MCP client. `meridian-mcp list` and `meridian-mcp call` are the
same bridge, and the Pi pack ships a skill that describes them. The other
harnesses use `meridian-mcp stdio <name>`, which forwards stdio to the
gateway. `agy`'s `server/discover` is answered with method-not-found and does
not wake a container.

### Out of scope

- A Kubernetes runtime. `ports.MCPRuntime` is the seam; only Docker implements
  it here.
- Interactive OAuth for MCP providers. Phase 1 seals env vars and mount-path
  files.
- A lazy in-Capsule wrapper for imported `npx` MCP servers.

## Consequences

- An idle Station runs no MCP containers. A Capsule's first `tools/list` does
  not start one either.
- A hostile Capsule holds a revocable lease and a tool catalog. It does not
  hold the operator's MCP credentials, and it cannot see another user's
  servers or share their warm containers (ADR 0046).
- A tool the operator marked hidden cannot be invoked by naming it.
- `meridian-coord` still skips harness prompts. A Station MCP server does not.
- An MCP container can open outbound connections. That is the point of a
  mail or tracker server, and it is also an egress path from a process that
  holds the operator's sealed secret. The container is not a Capsule, has no
  workspace mount, and is not a multi-tenant boundary. Operators who do not
  want that egress do not register the server.
- Resolving a tag needs the Docker engine (and, for a missing image, the
  registry) at save time. A later launch does not re-resolve the tag.
