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
`256` PIDs) built from digest-pinned bases, containing TigerVNC `Xvnc`,
`openbox`, Chromium, `ffmpeg`, and the Go supervisor `meridian-screend`. An
init process reaps the browser's children: Docker's `Init`, or the pod's
shared process namespace on Kubernetes.

Inside the workload, nothing listens on a TCP port that another process could
reach in place of its owner: `Xvnc` serves RFB on a Unix socket only
(`-rfbport -1`, desktop resizing refused), Chromium's DevTools listens on
loopback for `meridian-screend` alone, and each child gets a minimal
environment (`PATH`, `HOME`, `LANG`, `DISPLAY`, `TMPDIR`, and `XDG_*` under a
private `0700` directory). `meridian-screend` removes every `MERIDIAN_*`
variable from its own environment at start. Chromium runs with
`--no-sandbox`: the screen workload is itself the sandbox (no capabilities,
seccomp, read-only root, no network on Docker, deny-all egress on
Kubernetes), and Chromium's namespace sandbox cannot start without
privileges the workload deliberately lacks.

### One tunnel per screen

`meridiand` and a screen share exactly one connection, which `meridiand`
opens:

- **Docker:** the screen container has network mode `none`, so it has no
  interface besides loopback. `meridiand` attaches to its stdio before
  starting it; stdout carries the tunnel and stderr carries diagnostics.
- **Kubernetes:** `meridiand` writes a per-screen certificate pair into an
  owner-referenced Secret (the client key stays in `meridiand`'s memory),
  waits for the pod its Sandbox controls (`IsControlledBy` plus role and
  screen-id labels), and dials the pod IP on TCP `7790` (or a port-forward
  out of cluster) with mutual TLS pinned to that screen's certificate. The
  Helm chart's `-screen` NetworkPolicy admits only the control plane on
  `7790` and gives screen pods no egress at all, DNS included; the chart sets
  `--screen-image` (digest-pinned) and `--max-warm-screens` from
  `agentSandbox.screenImage` and `agentSandbox.maxWarmScreens`.

The connection carries a `yamux` session. `meridiand` opens streams to the
screen API (`/healthz`, `/v1/browser/action`, `/v1/recording/*`,
`/v1/preview-ports`, `WS /v1/screen/rfb?mode=view|control`). The screen opens
streams whose first line names their purpose: `preview <port>` for one of its
Capsule's preview ports, or `egress` for the public-egress proxy. The stream's
origin is its credential: there is no bearer token, bridge URL, or preview
token, and nothing in the screen can reach any other screen's tunnel or any
`meridiand` listener. Streams are capped at 128 per screen. Closing the tunnel
ends every preview WebSocket and CONNECT tunnel that crossed it.

### RFB view enforcement

In `mode=view`, `meridian-screend` requires the RFB 3.8 handshake with
security type None (an RFB 3.3 client has no security-type byte and would
desynchronize the filter), forces `ClientInit` shared, and removes from
`SetEncodings` every pseudo-encoding that would make the client send
messages the filter does not frame (continuous updates, fences, extended
clipboard, QEMU key and audio events, xvp, GII). It drops `KeyEvent`,
`PointerEvent`, `ClientCutText` (refusing extended-clipboard lengths), and
`SetDesktopSize`, and closes the session on any other message type. View
sessions are limited to 4 per screen, plus one controller.

### Browser tools

`POST /v1/browser/action` drives Chromium over CDP (pure Go, no
Node.js/Playwright) for `navigate`, `snapshot`, `click` (and double click),
`type`, `press_key`, `scroll`, `screenshot`, `console_logs`, and
`network_errors`. A `navigate` target must be `http` or
`https` without userinfo, and is checked against the browser proxy's policy
(below) so the agent gets a clear refusal. Screenshots are capped at 4 MiB
and recordings at 60 seconds and 15 MiB; a recording that is never stopped
stops counting as activity at its cap plus 30 seconds, so it cannot pin a
warm slot.

### The browser proxy

Chromium's only route out is `meridian-screend`'s loopback proxy. Chromium
sends it every request, loopback included (`--proxy-bypass-list=<-loopback>`
removes the implicit loopback bypass), so one policy covers every tab, frame,
subresource, and WebSocket, whether the agent, the operator, or a page
started it:

- a loopback host (any spelling: `localhost`, `*.localhost`, `127.1`,
  `2130706433`, `0x7f000001`, `0x7f.0.0.1`, `[::1]`, `0.0.0.0`) on a forwarded Capsule preview port goes
  to that preview;
- any other loopback target (DevTools, the proxy itself, `7777`/`7778`, ports
  below `1024`, unforwarded ports) is refused;
- any other host goes to the Station egress proxy on a `public` screen and is
  refused on a `capsule_only` screen.

### Capsule previews

For each preview port `meridiand` reports, `meridian-screend` marks the port
forwarded. The browser proxy carries each request for it over a
`preview <port>` stream; Chromium never dials that port itself
(`--proxy-server` with `--proxy-bypass-list=<-loopback>`). `meridiand` serves that
stream only for the screen's own Capsule, through `capsuled`'s internal route
`/v1/screen-preview/{port}/{path...}`. Paths are validated on their escaped
form (no dot segments, encoded or hidden behind an encoded slash, no
backslash or control characters), bodies and WebSocket messages are capped at
16 MiB, and redirects are never followed. `capsuled` drops the supervisor's
`Authorization` header before calling an app; a page's own `Authorization`
crosses as `X-Meridian-Preview-Authorization` and is restored only on the
app request. `Cookie`, `Set-Cookie`, `Location`, and WebSocket subprotocols
are preserved inside the throwaway browser.

### Egress (`public` vs `capsule_only`)

Each Project configures `screenEnabled` and `screenEgress`.

- `public` (default): the browser proxy carries public requests over
  `egress` streams to `meridiand`'s egress proxy. That proxy admits ports 80
  and 443 only, resolves
  and dials through `internal/dialpolicy.Blocked(...)` (refusing loopback,
  RFC 1918, link-local and cloud metadata, and CGNAT addresses at dial time),
  never follows redirects, bounds request and response bodies, and limits a
  CONNECT tunnel to one hour and to the life of its stream. WebRTC is limited
  to proxied connections. On Kubernetes, `networkPolicy.screenEgressCIDRs`
  scopes the control plane's own egress for this traffic.
- `capsule_only`: the browser proxy refuses every public request, and
  `meridiand` gives the screen's tunnel no egress handler, so it refuses any
  `egress` stream from it too.

An unknown or missing egress setting fails closed to `capsule_only`. A
start re-reads policy before the screen becomes warm, so a change during
startup does not publish a screen the new policy refuses. `meridiand`
re-checks it whenever the screen is used and stops the screen when the
Capsule leaves Ready, the Project disables Browser Screen or changes egress,
or the Capsule's owner changes or is disabled (ADR 0046). A tunnel that
closes (the workload exited, was OOM-killed, or hit its shutdown time) drops
the warm entry immediately, so the next use starts a new screen.

### Built-in `meridian-browser` MCP server

When a Project enables Browser Screen and the Station has `--screen-image`
configured, `meridiand` registers a virtual built-in Station MCP server named
`meridian-browser` on the Capsule's MCP lease. `mcpgateway.Broker` routes
`meridian-browser` calls to `internal/screengateway.Manager`, emitting MCP
`notifications/progress` (`Starting browser screen…`) during cold start and
publishing live `agentDriving` / `currentUrl` status updates.

Per ADR 0045 and ADR 0075, `meridian-browser` is registered with
`Trusted: false` (`--untrusted-mcp-server`) so it never bypasses harness
permission prompts unless general auto-approve (ADR 0068) is enabled. The
name is reserved: a member cannot create an MCP server called
`meridian-browser`. A tool error of a known class reaches the agent as
Meridian's own message, stripped of control characters and bounded to 240
bytes; any other error (a transport failure inside `meridiand`, say) reaches
it only as a generic failure.

### Authenticated live view & takeover

Live streaming uses `@novnc/novnc` over Meridian's existing authenticated API
server with 30-second, single-use, SHA-256-digest-backed tickets bound to
`{Principal, CapsuleID, Mode}` (`POST /capsules/{capsuleId}/screen/ticket` and
`GET /capsules/{capsuleId}/screen/attach?ticket=...`), requiring zero WebRTC,
UDP, or STUN configuration. Up to 4 concurrent `view` sessions may watch at
once, while at most 1 `control` session holds interactive input. All active
screen WebSockets are revoked immediately on Capsule Pause, Seal, Delete,
Sleep, Project deletion, subagent removal, or member disable, and a session
that ends in error closes with a code and a fixed reason the viewer can show.
The Web UI accepts an attach path only on its own origin and only for the
Capsule it asked about, and it renders `currentUrl`, `lastError`, captions,
and URL paths as inert, control-stripped text.

### Proof-of-work media artifacts

Screenshots (`image/png`, `image/webp`, max 4 MiB) and recordings
(`video/webm`, max 15 MiB, max 60s) are stored in Meridian's existing
`internal/artifacts` content-addressed store and indexed in
`capsule_media_artifacts` (capped at 32 items and 64 MiB per Capsule). The
store is configured on every provider, with or without workspace snapshots.
The caps are checked again in the transaction that inserts the row, so
concurrent captures cannot both pass them. A capture holds the artifact
store's collection lock (shared) from publishing its blob until its row
commits, and a collector holds it exclusively from its reference check
through removal, so a blob shared with another row is never collected in
between. Magic bytes must match the declared type: a PNG must open with its
`IHDR` chunk, a WebP with a `VP8` chunk, and a WebM with an EBML header whose
`DocType` is `webm` (Matroska and truncated headers are refused). A
screenshot has no duration, and captions and URL paths are valid UTF-8, cut
on rune boundaries. `GET /capsules/{capsuleId}/media/{mediaId}` enforces owner
auth (ADR 0046), answers `Range` requests (browsers seek recordings this
way), and serves with `Content-Security-Policy: default-src 'none'`,
`X-Content-Type-Options: nosniff`, `Content-Disposition: inline`, and
`Cache-Control: private, no-store`. The Web UI's own policy adds
`media-src 'self'` so it can play recordings.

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
