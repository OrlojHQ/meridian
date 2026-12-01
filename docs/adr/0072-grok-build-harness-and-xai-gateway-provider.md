# ADR 0072: Grok Build harness pack and xAI provider gateway route

- Status: Accepted; implemented in v0.25.0
- Date: 2026-11-30
- Extends: ADRs 0024, 0030, 0037, 0040, 0041, 0046, and 0063

## Context

On 2026-11-30, SpaceXAI merged Cursor into **Grok Build** (`xai-org/grok-build`,
Apache-2.0). The terminal agent is now the Rust-based Grok Build CLI/TUI
(`grok`, also linked as `agent`), which runs Cursor's upgraded agent harness
and speaks standard Agent Client Protocol (ACP v1) over stdio via
`grok agent --no-leader stdio`.

Previously, supporting Cursor CLI posed two unresolved questions (issue #201):
whether a proprietary binary could be redistributed in an official pack image,
and whether Cursor's backend could be fronted by Meridian's provider gateway so
upstream credentials never enter a Capsule.

An empirical check against `grok 1.0.97` (`945b2101f8a1`) resolved both:

1. **Distribution and license.** `xai-org/grok-build` and `@xai-official/grok`
   are Apache-2.0. Prebuilt single Linux binaries compressed with gzip are
   published at
   `https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-{version}-linux-{arch}.gz`
   for both `x86_64` and `aarch64`.
2. **Gateway-held xAI API keys.** Setting `XAI_API_KEY` (to a revocable
   Meridian gateway lease) and `GROK_XAI_API_BASE_URL=<gateway>/v1` routes
   100% of API-key inference to `POST <gateway>/v1/responses` with
   `Authorization: Bearer <lease>`. Grok's built-in catalog (`grok-4.6`,
   `grok-4.5`) and reasoning-effort options (`low`, `medium`, `high`, `xhigh`)
   work even though the gateway allows only `POST` inference routes and rejects
   `GET /v1/models`.
3. **Custom OpenAI- and Anthropic-compatible endpoints.** Writing a
   `[model.meridian]` block in `$GROK_HOME/config.toml` with
   `env_key = "MERIDIAN_PROVIDER_TOKEN"`, `base_url = "<gateway>/v1"`, and
   `api_backend = "chat_completions"` or `"messages"` routes inference through
   Meridian's existing `openai-compatible` and `anthropic-compatible` gateway
   connections, and setting `allowed_models = ["meridian"]` hides unauthenticated
   built-in models.
4. **ACP and profile MCP tools.** `grok agent --no-leader stdio` implements
   ACP v1 (`initialize`, `session/new`, `session/load`, `session/prompt`,
   `session/request_permission`, `session/cancel`, `available_commands_update`,
   `configOptions` with categories `model` and `thought_level`). It honors
   `session/new` `mcpServers` and exposes MCP tools through its `use_tool`
   dispatcher, emitting permission requests with structured
   `toolCall.rawInput = {"variant":"UseTool","tool_name":"<server>__<tool>"}`
   and `toolCall._meta["x.ai/tool"].name == "use_tool"`.
5. **Startup, telemetry, and headless sign-in.** Without
   `[remote_settings] remote_fetch = false`, `initialize` waits ~5 seconds
   trying to fetch remote settings from `cli-chat-proxy.grok.com`. Telemetry,
   trace uploads, Mixpanel, and feedback can be disabled via environment
   variables. In interactive terminal sessions, `GROK_LOGIN_DEVICE_FLOW=1`
   switches `grok login` to the RFC 8628 device-code flow so users on unified
   X/Grok/Cursor subscriptions can sign in inside a headless Capsule terminal.

## Decision

### 1. Add a `gzip` pack layout and the official `grok` pack

Extend `images/harness-pack/install` with a `gzip` layout for single
gzip-compressed HTTPS binaries (`.gz`), verified by SHA-256 checksum per
architecture before decompression and checked with `--version` and
`PACK_IDENTITY` (`Grok Build TUI`).

Add `images/capsule-grok/` with:

- `pack.env` pinning `grok 1.0.97` for Linux `x86_64` and `aarch64` with
  verified SHA-256 checksums;
- a `grok` launcher script that disables telemetry, trace uploads, Mixpanel,
  and feedback (`GROK_TELEMETRY_ENABLED=false`,
  `GROK_TELEMETRY_TRACE_UPLOAD=false`, `GROK_TELEMETRY_MIXPANEL_ENABLED=false`,
  `GROK_FEEDBACK_ENABLED=false`), disables Grok's nested OS sandbox inside the
  Capsule (`GROK_SANDBOX=off`), and enables device-code login for headless
  terminals (`GROK_LOGIN_DEVICE_FLOW=1`);
- trusted native (`pty: true`, `/usr/local/bin/grok`) and structured
  (`acp --mcp-server meridian-coord=/usr/local/bin/meridian-coord,mcp -- /usr/local/bin/grok agent --no-leader stdio`) profiles;
- `manifest.yaml` importing `~/.grok` (`$GROK_HOME`) configuration files
  (`config.toml`, `pager.toml`, `lsp.json`), instructions (`AGENTS.md`),
  `skills/`, `agents/`, and shared `.agents/skills`.

Add `mcp_credentials.json` to the fixed setup deny list alongside `auth.json`,
and add Grok's approval/auth/update override keys (`permission_mode`,
`defaultmode`, `auto_update`, `auth_provider_command`, `deployment_key`) to
the setup sanitizer's excluded override keys.

### 2. Add `xai` as an official provider gateway connection type

Add `xai` (`providergateway.XAI`) to the provider gateway, OpenAPI contract,
daemon, CLI (`meridian harness connect xai`), and UI:

- Fixed official upstream: `https://api.x.ai`.
- Wire family: `OpenAI` (`POST /v1/responses` and `POST /v1/chat/completions`,
  upstream `Authorization: Bearer <XAI_API_KEY>`).
- Stored encrypted and owner-bound under the existing credential KEK envelope
  (ADR 0014 / ADR 0046). The upstream xAI API key never enters a Capsule.

In `capsuled`, `grok` supports `xai`, `openai-compatible` (with default model),
and `anthropic-compatible` (with default model):

- For `xai`, `capsuled` sets `XAI_API_KEY=<lease>` and
  `GROK_XAI_API_BASE_URL=<gateway>/v1`, and sets `[cli] auto_update = false`
  and `[remote_settings] remote_fetch = false` in `$GROK_HOME/config.toml`.
- For `openai-compatible` and `anthropic-compatible`, `capsuled` writes
  `[model.meridian]` pointing at `<gateway>/v1` with
  `env_key = "MERIDIAN_PROVIDER_TOKEN"` and `api_backend` set to
  `"chat_completions"` or `"messages"`, pins `[models] default = "meridian"`
  and `allowed_models = ["meridian"]`, and sets `[cli] auto_update = false`
  and `[remote_settings] remote_fetch = false`.

Native terminal users may also run `grok login` inside a Capsule; the resulting
`~/.grok/auth.json` stays ephemeral in the Capsule's private home tmpfs and is
never imported or persisted by Meridian.

### 3. Add `grok` daemon-held OAuth2 sign-in (Sign in with Grok)

To let users on unified Grok / Cursor / X subscriptions sign in once from
Settings or `meridian harness connect grok` without an xAI API key—and without
copying single-use refresh tokens into Capsules—add a `grok`
(`providergateway.Grok`) provider connection type following the daemon-held
OAuth + gateway pattern of ADR 0036 and ADR 0038:

- **Why not copy `~/.grok/auth.json` into Capsules (ADR 0062)?** Grok Build's
  `auth.x.ai` refresh tokens are single-use (rotating). Copying `auth.json`
  into multiple Capsules would both expose the refresh token to Capsule code
  and cause concurrent Capsules to invalidate each other's refresh token.
- **RFC 8628 device-code sign-in on `meridiand`:** `internal/grokauth`
  initiates `POST https://auth.x.ai/oauth2/device/code` with Grok Build's
  public client ID (`b1a00492-073a-47ea-816f-4c329264a828`) and scopes
  (`openid profile email offline_access grok-cli:access api:access`), validates
  that the returned `user_code` contains only `[A-Za-z0-9-]` and that
  `verification_uri` / `verification_uri_complete` are `https://` URLs on
  `auth.x.ai` or `accounts.x.ai`, and polls `POST https://auth.x.ai/oauth2/token`
  in the background on the daemon (respecting `interval`, `slow_down`, expiry,
  and explicit cancellation). The device code and tokens never leave the
  daemon.
- **Sealed storage and single-flight refresh:** The resulting `TokenSet`
  (access token, refresh token, expiry, subject, email) is sealed in the
  owner-bound credential-KEK envelope tied to `CredentialGeneration`. Token
  refreshes are serialized per connection under a daemon mutex so concurrent
  Capsules never race on a single-use refresh token. A terminal
  `invalid_grant` or `invalid_client` marks the connection `needsSignIn`.
- **Sign-out revocation:** Revoking a `grok` connection calls
  `POST https://auth.x.ai/oauth2/revoke` with bounded retries and clears the
  sealed envelope; if upstream revocation is not confirmed, the connection
  sets `revocationUnconfirmed` and the UI instructs the user to disconnect at
  `accounts.x.ai`.
- **Bounded gateway proxy and lease-only Capsule auth:** The provider gateway
  fronts fixed upstream `https://cli-chat-proxy.grok.com` for `grok` leases,
  allowing only `GET /v1/models` (bounded response) and `POST` to
  `/v1/responses`, `/v1/chat/completions`, and `/v1/messages` with no query
  parameters, attaching the fresh upstream access token as
  `Authorization: Bearer` and refreshing once on upstream `401`. In each
  authorized `grok` Capsule, `capsuled` writes a mode `0600`
  `$GROK_HOME/auth.json` containing only the revocable 24-hour gateway lease
  (no refresh token) and points `GROK_CLI_CHAT_PROXY_BASE_URL` and
  `[endpoints] cli_chat_proxy_base_url` at `<gateway>/v1`.

### 4. Extend ADR 0063 structured MCP auto-approval to Grok's `use_tool`

Extend the `acp` driver's profile-MCP permission check (ADR 0063) to also
recognize Grok Build's structured `use_tool` request when:

1. `toolCall._meta["x.ai/tool"].name == "use_tool"`, and
2. `toolCall.rawInput.variant == "UseTool"` and
   `toolCall.rawInput.tool_name` begins with `<server>__` for a server passed
   to `--mcp-server` (with a non-empty tool name after `__`).

As in ADR 0063, free-form titles are never matched, and every other tool or
MCP server still prompts the operator.

## Consequences

- Operators can run Grok Build in both native terminals and structured Threads
  (including lead/subagent coordination, model selection, and reasoning effort
  selection) with zero upstream API keys or OAuth refresh tokens inside
  Capsules—using either an `xai` API key, a `grok` account sign-in, or an
  `openai-compatible` / `anthropic-compatible` endpoint.
- Because both `xai` and `grok` use the provider gateway rather than copying
  upstream credentials or OAuth refresh tokens into Capsules (unlike ADR 0062),
  concurrent Capsules cannot race on single-use refresh tokens and no upstream
  credential enters a Capsule.
- Native terminal users may still run `grok login` manually in an unattached
  Capsule; that login stays ephemeral in the Capsule's tmpfs home.
- `grok`'s read-only install directory plus `[cli] auto_update = false` keeps
  pinned Capsule images immutable.
