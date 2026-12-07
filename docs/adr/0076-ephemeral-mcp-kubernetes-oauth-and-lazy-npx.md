# ADR 0076: Kubernetes MCP runtime, brokered OAuth, and lazy npx

- Status: Accepted
- Date: 2026-12-07
- Extends: ADR 0075 (ephemeral Station MCP servers), ADR 0050 (verified
  RuntimeClasses), ADR 0036 (daemon OAuth), ADR 0051 (owner-bound connection)
- Amends: ADR 0075 (Kubernetes, interactive OAuth, and the in-Capsule npx
  wrapper were out of scope there)

## Context

ADR 0075 runs Station MCP servers as short-lived Docker containers. A Station
whose provider is Agent Sandbox has no Docker engine. Operators also want to
connect an OAuth provider without pasting a long-lived token into the server's
env map, and some workspace-local npx servers are unauthenticated and only
need a process for a tool call.

A Capsule remains hostile. An MCP credential, including an OAuth refresh
token, must not enter one.

## Decision

### Kubernetes runtime

`ports.MCPRuntime` is implemented for Agent Sandbox in
`internal/provider/agentsandbox`. The daemon uses the implementation that
matches the Station provider. Docker is unchanged.

An MCP workload is a Sandbox, not a Capsule. It has no workspace volume, no
Capsule token, and no service-account token. The pod runs as uid 65534, drops
all capabilities, sets `allowPrivilegeEscalation: false`, uses a read-only
root filesystem, and mounts a 64Mi memory-backed `/tmp`. The RuntimeClass is
the one ADR 0050 already verified for the provider. Launch rejects an image
that is not `name@sha256:…`. A tag is resolved through the registry; a digest
is never pulled. Registry bodies are discarded, and a registry error does not
include the body.

Env and file secrets are one namespace Secret referenced by the sandbox. The
pod spec does not contain the values. The Secret is deleted when the sandbox
stops, when start fails, and by orphan cleanup. It is not mounted into a
Capsule.

The Sandbox `ShutdownTime` is the server's idle timeout plus one minute, or
the Station TTL when the idle timeout is the Capsule's lifetime. Meridian's
idle reaper still deletes the sandbox. If the controller deletes it first, or
the pod is no longer running, the broker drops the warm entry so the next
call starts again instead of writing to a dead stream.

`--mcp-warm-pool` (Helm `agentSandbox.mcpWarmPool`, default 0, maximum 8)
keeps that many secret-free standby sandboxes per digest so the RuntimeClass
has already pulled the image. Helm grants `list` on sandboxes, `get` on pods,
and `create` on `pods/attach`. Secret verbs stay `create`, `get`, and
`delete`. It does not grant `pods/exec` or secret `list`. The Secret's owner
reference removes it when the controller deletes the Sandbox.
`networkPolicy.mcpEgressCIDRs` (default empty) is the only non-DNS egress for
pods labeled `meridian.orloj.io/role: mcp`. Those pods have no ingress rule.
Standby sandboxes are not selected by that policy, so they stay on the
namespace default deny.

Kubernetes has no portable per-pod PID field. The kubelet `podPidsLimit`
still applies. The image user is not read from a registry config; the
sandbox always runs as uid 65534.

### Station-brokered OAuth

An operator connects an OAuth provider for one MCP server from the API, the
CLI, or Settings. The daemon runs the authorization-code flow with PKCE. The
verifier and `state` stay in daemon memory for ten minutes and are not
written to SQLite, logs, or the API. The redirect is chosen by the daemon:
loopback `http://localhost:<port>/mcp-oauth/callback`, or `https://<host>/mcp-oauth/callback`
when the browser is on HTTPS. The client cannot supply a redirect. The
callback page does not echo the code or the tokens.

The refresh token and the current access token are sealed with the
installation credential KEK. The authenticated data binds the server id, the
owner, the server name, and the map name `oauth`, so an env envelope does not
open as a token and one user's ciphertext does not open as another's. The
API returns the status (`disconnected`, `connected`, `needs_reconnect`), the
public client id, and the injection target (`env:NAME` or `file:/path`). It
does not return tokens.

At spawn, a connected server's access token is refreshed when it is within a
minute of expiry and injected only into that MCP workload, as the configured
env var or read-only file. The refresh token is not injected. A refresh
refusal is stored as `needs_reconnect`. Later spawns fail with a fixed error
that does not contain the token, until the operator connects again.
Disconnect deletes the envelope.

The token endpoint must be HTTPS, or HTTP on a loopback address for tests.
Redirects are not followed. A non-success body is reduced to the HTTP status
and, when present, a standard OAuth error code.

### Lazy npx wrapper

`harnesssetup.LazyNpx` runs only when the Project's `lazyNpxMcp` is true.
That flag is off by default. It rewrites imported npx servers that have no
env, headers, or URL so the harness starts `/usr/local/bin/meridian-mcp lazy`
instead of npx. Servers with credentials are left as a direct npx command.

The shim answers `initialize`, `tools/list`, `resources/list`, `prompts/list`,
and `ping` from a catalog file under the setup home. The first `tools/call`,
`resources/read`, `prompts/get`, or any other method starts the npx command,
replays `initialize`, and forwards stdio. The shim exits when that process
has been idle (default five minutes). If the catalog is missing, invalid, or
older than 24 hours, the shim starts npx immediately and records a new
catalog from that process's `initialize` and `tools/list` replies. The
catalog holds tool schemas, not credentials.

## Consequences

- A Station on Agent Sandbox can run the same ephemeral MCP servers as Docker,
  behind the RuntimeClass the provider already verified. This does not claim
  that container, gVisor, or Kata isolation is a multi-tenant boundary.
- An MCP sandbox can open the egress the operator configured. An empty
  `mcpEgressCIDRs` list leaves it with DNS only. That is fail-closed, and an
  operator who wants the server to reach an upstream must set the CIDR.
- A person who can use the installation can spend a connected MCP OAuth grant
  until it is disconnected or the refresh token is refused. Compromise of the
  control plane and the credential KEK reveals the refresh token. Losing the
  KEK makes it unrecoverable.
- The lazy wrapper runs inside the Capsule. It does not hold Station
  credentials. A hostile workspace can still read the npx process once it
  starts, which is the same trust boundary as a direct npx server. The
  wrapper does not apply to servers that carry env credentials, so those
  values are not copied into the shim's command line.

## Rejected alternatives

- Reusing a Capsule Sandbox for MCP. A Capsule has a workspace and a token.
  An MCP server must not receive either.
- Injecting the OAuth refresh token into the MCP container. The access token
  is enough for one spawn, and a refresh stays on the Station.
- Wrapping npx servers that set `env`. Those values would be visible in the
  process arguments or would have to be passed through the shim.
