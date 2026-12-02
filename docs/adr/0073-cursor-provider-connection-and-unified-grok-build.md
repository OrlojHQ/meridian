# ADR 0073: Standalone Cursor provider connection and unified Grok Build 2.0 pack

- Status: Accepted; implemented in v0.26.0
- Date: 2026-12-01
- Extends: ADRs 0024, 0030, 0036, 0037, 0038, 0040, 0046, 0063, and 0072

## Context

ADR 0072 added the official `grok` harness pack pinned to `grok 1.0.97` (the
legacy Rust-only Grok Build CLI) together with `xai` API-key and `grok`
(`auth.x.ai`) account connections. That channel serves xAI's `cli-chat-proxy`
model catalog (Grok models) for `auth.x.ai` accounts, and does not authenticate
standalone Cursor subscriptions (such as legacy Cursor Pro or Ultra plans)
without permanently unifying the user's Cursor account into an xAI/X
subscription.

Because unifying a standalone Cursor subscription is irreversible and changes
third-party model billing (moving Claude, OpenAI, and other third-party models
out of legacy bundled allowances into prepaid API-list-price credits), operators
with standalone Cursor accounts need a way to use their Cursor subscription and
full multi-provider model catalog inside Meridian **without unifying accounts**.

Empirical inspection on 2026-12-01 against SpaceXAI's unified Grok Build 2.0
release (`agent-host-2.0.6`, version string
`grok 2.0.6 (945b2101f8a1, public 1.0.97) [unified]`, published at
`https://storage.googleapis.com/grok-build-public-artifacts/cli/unified/`) found:

1. **Unified binary with Cursor `agent-host` runtime.** `agent-host-2.0.6` is a
   single gzip-compressed Linux binary published for both `x86_64` and `aarch64`
   with `.sha256` verification files. When `GROK_AGENT_HOST_BACKEND=1` is set,
   `grok agent --no-leader stdio` speaks ACP v1 backed by the embedded Cursor
   `agent-host` daemon against `https://api2.cursor.sh`, while retaining full
   compatibility with `grok`, `xai`, `openai-compatible`, and
   `anthropic-compatible` connections when `GROK_AGENT_HOST_BACKEND` is unset.
2. **Standalone Cursor authentication (no unification).**
   - **Browser PKCE poll:** generate a 32-byte random `verifier`, its S256
     `challenge`, and a `uuid`, direct the operator to
     `https://cursor.com/loginDeepControl?challenge=<challenge>&uuid=<uuid>&mode=login&redirectTarget=cli`,
     and poll `POST https://api2.cursor.sh/auth/poll` with `{uuid, verifier}`
     until it returns `{accessToken, refreshToken}` (`404` while pending).
     Expired access tokens refresh via `POST https://api2.cursor.sh/oauth/token`
     with `{"grant_type":"refresh_token","client_id":"cli","refresh_token":...}`.
   - **Cursor User API key:** `POST https://api2.cursor.sh/auth/exchange_user_api_key`
     with `Authorization: Bearer <CURSOR_API_KEY>` exchanges a dashboard API key
     for `{accessToken, refreshToken}`.
3. **Gateway-fronted `api2.cursor.sh` with lease-only Capsule credentials.**
   - Both the Rust CLI (`CURSOR_BACKEND_URL`) and the embedded Node `agent-host`
     daemon (`CURSOR_API_ENDPOINT`, `NODE_EXTRA_CA_CERTS`) route all requests
     through an HTTPS gateway origin and refuse server-suggested redirects to
     `api2direct.cursor.sh` when pointed at a non-default endpoint.
   - Because the `agent-host` daemon exchanges `CURSOR_API_KEY` at
     `POST <endpoint>/auth/exchange_user_api_key` and checks the `exp` claim of
     the returned bearer JWT locally, the gateway can intercept
     `POST /auth/exchange_user_api_key` locally, validate the Capsule's
     revocable 64-hex gateway lease, and return a short-lived lease-only JWT
     carrying only the revocable lease (`jti`) and lease expiry (`exp`). Every
     subsequent ConnectRPC call presents that lease JWT; the gateway validates
     the lease and attaches the daemon-held upstream Cursor access token
     (refreshing once on `401`). No upstream Cursor API key, access token, or
     refresh token ever enters a Capsule.
4. **Strict RPC allowlist preventing account mutation or unification.**
   `api2.cursor.sh` serves both inference/agent ConnectRPC services and
   account-management/unification RPCs (such as `FinalizeIndividualUnification`,
   `UpsertUnificationIntent`, `StartUnifyGrokOAuth`, billing/spend mutations,
   and MCP OAuth grant mutations). Fronting `api2.cursor.sh` through Meridian's
   provider gateway with a strict service/method allowlist ensures hostile
   Capsule code cannot trigger account unification, billing changes, or
   credential management even with a valid lease.

## Decision

### 1. Add `cursor` (`providergateway.Cursor`) as an official provider connection

Add `cursor` as a new provider connection type supporting both **Sign in with
Cursor** (daemon-held PKCE poll OAuth against `cursor.com` / `api2.cursor.sh`)
and **Cursor API Key** (daemon-held key exchanged at
`/auth/exchange_user_api_key`):

- **Daemon-held credentials (`internal/cursorauth`):**
  - `StartCursorSignIn` generates the PKCE verifier/challenge/UUID on
    `meridiand`, returns only the verified `https://cursor.com/loginDeepControl`
    URL and poll state to the caller (never the verifier), and polls
    `POST https://api2.cursor.sh/auth/poll` in the background.
  - `PutProviderConnection` with `provider: "cursor"` and an `apiKey` validates
    and exchanges the key via `POST https://api2.cursor.sh/auth/exchange_user_api_key`
    and seals the key + token set under the owner-bound credential-KEK envelope
    tied to `CredentialGeneration`.
  - Token refreshes (via `POST /oauth/token` for browser sign-ins, or
    re-exchange via `POST /auth/exchange_user_api_key` for API keys) are
    serialized per connection under a daemon mutex. A `shouldLogout: true`
    response marks the connection `needsSignIn`.
  - Best-effort display identity (`email` / `sub`) is extracted from the JWT
    payload or `POST /aiserver.v1.DashboardService/GetMe`.
- **Bounded `api2.cursor.sh` provider gateway route:**
  - Fixed upstream: `https://api2.cursor.sh` (HTTP/2-capable TLS transport, no
    redirects).
  - `POST /provider-gateway/cursor/auth/exchange_user_api_key` is handled
    locally by the gateway after verifying the revocable lease and live
    connection authorization; it returns a lease-only JWT and never forwards the
    lease upstream.
  - Subsequent `POST` requests accept either the raw lease or the lease JWT in
    `Authorization: Bearer`, verify the lease is live and authorized, swap in
    the daemon-held upstream Cursor access token (retrying once on `401` for
    buffered unary requests), and allow only:
    - `/agent.v1.AgentService/*` (agent turns, model catalog, conversation blobs)
    - `/aiserver.v1.InferenceService/*` (inference streaming)
    - `/aiserver.v1.ChatService/*` (chat streaming and summaries)
    - `/aiserver.v1.BidiService/BidiAppend`
    - `/aiserver.v1.AiService/*` except `UpdateVscodeProfile`
    - `/aiserver.v1.HealthService/*`
    - `/aiserver.v1.RepositoryService/*` and `/aiserver.v1.FileSyncService/*`
    - `/aiserver.v1.McpToolService/ListMcpTools`, `CallMcpTool`, and
      `RespondToMcpElicitation`
    - `/aiserver.v1.DashboardService/GetMe` and `/aiserver.v1.DashboardService/GetTeams`
  - Every other route (including all `Unify*`, `Unification*`, billing, spend,
    API key, admin, and MCP mutation RPCs, as well as query parameters) is
    rejected with `404`.
- **Capsule wiring (`internal/capsuleproto`):**
  - When a `grok` Capsule is granted a `cursor` connection, `capsuled` sets
    `GROK_AGENT_HOST_BACKEND=1`, `CURSOR_API_KEY=<lease>`,
    `CURSOR_API_ENDPOINT=<gateway>`, `CURSOR_BACKEND_URL=<gateway>`, and
    `CURSOR_API_BASE_URL=<gateway>`, removes any stale `.grok/auth.json`, and
    disables `auto_update` and `remote_fetch` in `$GROK_HOME/config.toml`.
  - When granted `grok`, `xai`, `openai-compatible`, or `anthropic-compatible`,
    `GROK_AGENT_HOST_BACKEND` is unset and existing behavior from ADR 0072 is
    unchanged.

### 2. Upgrade the official `grok` pack to Grok Build 2.0.6 unified (`agent-host`)

- Update `images/capsule-grok/pack.env` to pin `agent-host-2.0.6` for Linux
  `x86_64` and `aarch64` with verified `.gz` SHA-256 checksums (matching
  SpaceXAI's published binary `.sha256` checksums after decompression).
- Add `cursor` to `images/capsule-grok/manifest.yaml` under
  `connection.providers`, and include Grok Build's `[compat.cursor]` personal
  configuration paths (`.cursor/mcp.json`, `.cursor/hooks.json`, and shared
  `.cursor/{skills,commands,rules,agents,hooks}`) so both `meridian harness
  import grok` and the browser importer bring over portable Cursor setup
  without reading `.cursor/chats/`, `.cursor/projects/`, or credentials.
- Extend `grokProfileMCPTool` in `internal/harnessadapter` to recognize both
  Grok's `use_tool` (`UseTool`) and Cursor `agent-host`'s structured
  `CallMcpTool` permission shape for profile-registered `--mcp-server` servers.

## Consequences

- Operators with standalone Cursor subscriptions (including legacy Cursor Pro
  and Ultra plans) can run Grok Build Threads and terminals with their Cursor
  model catalog (Claude, OpenAI, Composer, Grok, etc.) without unifying their
  Cursor account into an xAI/X subscription.
- Both "Sign in with Cursor" and "Cursor API Key" keep upstream credentials off
  Capsules and on the control plane behind revocable 24-hour gateway leases.
- Hostile Capsule code cannot invoke Cursor account-unification, billing, or
  API-key management RPCs through the gateway.
- The `capsule-grok` image grows to include the embedded `agent-host` runtime
  (~283 MiB uncompressed binary), comparable to other bundled runtimes.
