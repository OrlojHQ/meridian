# ADR 0078: Ephemeral VM screen and proof-of-work artifacts

- Status: Accepted
- Date: 2026-12-07
- Amends: ADR 0001 (product boundary), ADR 0009 (Capsule previews)
- Extends: ADR 0045 (profile MCP trust), ADR 0046 (per-user identity),
  ADR 0050 (verified RuntimeClasses), ADR 0065 (pod-IP mTLS transport),
  ADR 0075 (ephemeral Station MCP servers), ADR 0076 (Kubernetes MCP runtime)

## Context

Operators building web applications want two capabilities that plain terminal
logs and cookie-stripped host-browser previews (ADR 0009) cannot deliver:

1. **Live interactive browser view & takeover:** watching an agent drive a
   real browser against the Capsule's dev server (including login sessions,
   `Set-Cookie`, `3xx` redirects, and WebSocket HMR) and taking over mouse and
   keyboard input when needed, without letting untrusted Capsule JavaScript or
   cookies touch the operator's host browser.
2. **Visual proof-of-work:** bounded PNG/WebP screenshots and short WebM
   recordings captured by the agent or operator and displayed beside diffs in
   Meridian's Review and PR panels.

Bloating every Capsule image into a multi-gigabyte desktop VM would penalize
backend/CLI Capsules and widen the attack surface. Instead, Meridian extends
the Station-managed ephemeral companion container primitive (ADRs 0075–0077)
with a separate, scale-to-zero `meridian-screen` workload.

## Decision

### Scale-to-zero screen workload (`meridian-screen` + `meridian-screend`)

Zero screen containers run at rest. A Capsule's screen wakes via `singleflight`
only when either:

- An agent invokes a tool on the built-in `meridian-browser` Station MCP
  server, or
- The operator starts or attaches to the Capsule's **Screen** tab.

After an idle timeout (`10m` with no active viewer WebSocket and no in-flight
browser tool call), or immediately when the Capsule pauses, seals, or is
deleted, `meridiand` stops and removes the screen workload. `--max-warm-screens`
(default `4`) bounds concurrent warm screens across the Station.

`images/screen/Dockerfile` packages a hardened non-root image (`10002:10002`,
`CapDrop: ALL`, `NoNewPrivileges`, `ReadonlyRootfs: true`, bounded tmpfs for
`/tmp`, `/home/screen`, and `/dev/shm` `256Mi`, `1.5 GiB` memory, `2` CPUs,
`256` PIDs) containing TigerVNC `Xvnc` (virtual framebuffer + RFB on
`127.0.0.1:5900`), `openbox`, Chromium (`--remote-debugging-port=9222` on
`127.0.0.1` with an ephemeral profile), `ffmpeg`, and the Go supervisor binary
`meridian-screend`.

`meridian-screend` authenticates `meridiand` with a per-instance 256-bit bearer
token (and pod-IP mTLS on Kubernetes) and exposes narrow internal endpoints:
- `WS /v1/screen/rfb?mode=view|control`: bridges WebSocket binary frames to
  `127.0.0.1:5900`. In `mode=view`, a server-side RFB protocol state machine
  parses client-to-server messages and drops `KeyEvent` (type 4),
  `PointerEvent` (type 5), and `ClientCutText` (type 6) so a read-only viewer
  cannot interfere with an active agent.
- `POST /v1/browser/action`: drives Chromium directly over CDP (pure Go, no
  Node.js/Playwright inside the image) for `navigate`, `snapshot` (accessibility
  tree with stable element refs `e1`, `e2`, …), `click`, `type`, `press_key`,
  `scroll`, `back`, `reload`, `viewport`, `screenshot`, `console_logs`, and
  `network_errors`.
- `POST /v1/recording/start` & `POST /v1/recording/stop`: runs
  `ffmpeg -f x11grab` encoding VP8/WebM capped strictly at 60 seconds and
  15 MiB, returning the WebM bytes to `meridiand` and deleting local temp files.
- Local loopback preview forwarder: listens on `127.0.0.1:<port>` inside the
  screen container for discovered Capsule preview ports and tunnels HTTP and
  WebSocket traffic through `meridiand`'s authenticated Capsule screen-preview
  bridge.

### Safe Capsule preview tunnel and SSRF-guarded egress

`capsuled` adds an internal-only route `/v1/screen-preview/{port}/{path...}`,
callable only by `meridiand` over the authenticated supervisor channel (never
exposed directly to operator browsers). It enforces the discovered loopback
port allowlist (`>= 1024`, excluding `7777`, `7778`, and reserved companion
service ports), path bounds, header bounds, and a 16 MiB body cap, while
preserving `Cookie`, `Set-Cookie`, `Authorization`, `Location` redirects, and
WebSocket upgrades strictly inside the Capsule's own throwaway Chromium
container.

Each Project configures `screenEnabled` and `screenEgress`:
- `public` (default): Chromium may reach both the Capsule's discovered preview
  ports (`http://localhost:<port>`) and public internet hosts (CDNs, fonts,
  test sandboxes). On Docker, the screen container stays on an `internal: true`
  network and routes outbound HTTP/HTTPS through a Station egress proxy guarded
  by `internal/dialpolicy.Blocked(...)` (blocking host loopback, RFC1918
  private networks, link-local / cloud metadata `169.254.169.254`, and
  `100.64.0.0/10`, checking redirects per hop). On Kubernetes, egress is
  governed by the `-screen` `NetworkPolicy` (`networkPolicy.screenEgressCIDRs`
  plus DNS) and Station proxy checks.
- `capsule_only`: disables outbound internet proxy access completely so
  Chromium reaches only the Capsule's own discovered preview ports.

### Built-in `meridian-browser` MCP server

When a Project enables Browser Screen and the Station has `--screen-image`
configured, `meridiand` registers a virtual built-in Station MCP server named
`meridian-browser` on the Capsule's MCP lease. `mcpgateway.Broker` routes
`meridian-browser` calls to `internal/screengateway.Manager`, emitting MCP
`notifications/progress` (`Starting browser screen…`) during cold start and
publishing live `agentDriving` / `currentUrl` status updates.

Per ADR 0045 and ADR 0075, `meridian-browser` is registered with
`Trusted: false` (`--untrusted-mcp-server`) so it never bypasses harness
permission prompts unless general auto-approve (ADR 0068) is enabled.

### Authenticated live view & takeover

Live streaming uses `@novnc/novnc` over Meridian's existing authenticated API
server with 30-second, single-use, SHA-256-digest-backed tickets bound to
`{Principal, CapsuleID, Mode}` (`POST /capsules/{capsuleId}/screen/ticket` and
`GET /capsules/{capsuleId}/screen/attach?ticket=...`), requiring zero WebRTC,
UDP, or STUN configuration. Up to 4 concurrent `view` sessions may watch at
once, while at most 1 `control` session holds interactive input. All active
screen WebSockets are revoked immediately on Capsule Pause, Seal, Delete,
Sleep, or member disable.

### Proof-of-work media artifacts

Screenshots (`image/png`, `image/webp`, max 4 MiB) and recordings
(`video/webm`, max 15 MiB, max 60s) are stored in Meridian's existing
`internal/artifacts` content-addressed store and indexed in
`capsule_media_artifacts` (capped at 32 items and 64 MiB per Capsule).
`GET /capsules/{capsuleId}/media/{mediaId}` enforces owner auth (ADR 0046),
validates magic bytes match the declared MIME type (never SVG or HTML), and
serves with `Content-Security-Policy: default-src 'none'`,
`X-Content-Type-Options: nosniff`, and `Cache-Control: private, no-store`.

Proof-of-work galleries render directly in Meridian's Changes, Delivery
Decision, and Create PR panels with one-click Copy / Download actions; Meridian
never embeds unreachable `127.0.0.1` URLs into GitHub PR descriptions or
commits binary videos to git.

## Consequences

- Capsules stay lean at rest; browser memory and CPU are allocated only while
  an agent or operator actively uses the Screen.
- Full web app flows (cookies, auth redirects, HMR WebSockets) work end-to-end
  without exposing the operator's host browser origin to untrusted Capsule JS.
- Live Screen and Browser MCP work identically on localhost, HTTPS reverse
  proxies, Team Mode, Docker, Kubernetes Agent Sandbox, and Meridian Desktop.
