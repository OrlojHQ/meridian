# ADR 0067: Show Claude plan usage observed at the provider gateway

- Status: Accepted; implemented in v0.21.0
- Date: 2026-11-27
- Extends: ADRs 0027, 0036, 0037, and 0059

## Context

A Claude subscription (Pro or Max) has rolling usage windows: a five-hour
session window and a weekly window. When a window is used up, Claude Code
stops until it resets. Claude Code shows this in its own `/usage` view.
Inside a Capsule that view does not help: the harness talks to Meridian's
provider gateway, not to `api.anthropic.com`, and an operator running
several Threads on one sign-in has no single place to see how close the
plan is to its limit.

With "Sign in with Claude" (ADR 0036) the gateway attaches the login to
every request, so every response from Anthropic passes through
`meridiand`. Captured `/v1/messages` responses for a subscription login
carry these headers:

| Header | Value |
| --- | --- |
| `anthropic-ratelimit-unified-5h-utilization` | fraction used, for example `0.62` |
| `anthropic-ratelimit-unified-5h-reset` | Unix seconds when the window resets |
| `anthropic-ratelimit-unified-5h-status` | `allowed`, or another state when limited |
| `anthropic-ratelimit-unified-7d-*` | the same three fields for the weekly window |
| `anthropic-ratelimit-unified-status` | overall state |
| `anthropic-ratelimit-unified-representative-claim` | the window that currently binds, for example `five_hour` |

Anthropic does not document these headers. They are what Claude Code itself
reads, and third-party tools read them the same way. The gateway copies only
`Content-Type` back to the Capsule, so today they are discarded.

Other routes were considered and rejected:

- **Calling Claude's usage endpoint** (`/api/oauth/usage`) from the daemon
  with the stored login is a second, undocumented use of the token that
  no request from the operator asked for.
- **Reading the harness's own rate-limit events** (Claude Code's
  `rate_limit_event`) puts the number on the hostile side of the boundary.
  A Capsule could report any value.

## Decision

### The gateway records the headers it already receives

For an official `anthropic` connection whose credential kind is `oauth`,
the gateway reads the unified rate-limit headers from each upstream
response, including a `429`, before relaying it. Nothing changes about the
request, the response body, or the headers the Capsule receives.

- Only a fixed allowlist is read: the 5h and 7d utilization, reset, and
  status headers, the overall status, and the representative claim.
- Values are parsed strictly. Utilization must be a finite number from 0 to
  10. A reset must be a whole number of Unix seconds within 60 days of now.
  A status or claim must be a short lowercase token. A window whose
  utilization does not parse is dropped; an invalid reset or status is left
  out of that window. A response with no valid window records nothing.
- API-key, custom-endpoint, and ChatGPT connections record nothing. An
  API-key response carries per-request token limits, not plan usage.

### Usage is in memory, per connection, and marked with its time

The latest snapshot per connection is held in gateway memory with the time
it was observed. It is never written to SQLite, logs, events, audit
records, or Moments. A restart loses it until the next request.

- A snapshot is replaced only by a newer observation.
- Revoking or deleting a connection forgets its snapshot. Saving a new
  credential on it (a new sign-in, a setup token, or an API key) forgets it
  too, and a request that started before that save cannot record afterwards.
  The numbers then never describe a different account.

### The API reports it on the connection

`GET /provider-connections` adds an optional `planUsage` to each connection
that has a snapshot: `observedAt`, an optional overall `status` and
`representativeWindow`, and a list of `windows`, each with a `kind`
(`five_hour` or `seven_day`), `utilization` (a fraction), and optional
`resetsAt` and `status`. The list is already scoped to the caller's
connections (ADR 0046), so a team member never sees another user's plan.
The shape is provider-neutral so other connection types can add windows
later without a new field.

### Where the UI shows it

- **Status bar:** a "Usage" button, shown only when some connection has a
  snapshot. It stays neutral below 80% on every window. At 80% or more it
  turns amber and names the connection and its highest window; when a window
  is used up it turns red. It opens a popover with each connection's windows,
  reset times, and when they were observed.
- **Harness settings:** the connection card shows the same windows under
  the sign-in it describes.
- **Claude Threads:** the Thread toolbar shows a warning beside the context
  meter only when the Project's Claude connection is at 80% or more.

Every view says when the numbers were observed. They change only when a
request goes through the gateway, so they are never presented as live.

## Consequences

- Operators see their Claude plan usage across all Capsules in one place,
  with no new credential use and no new outbound requests.
- The headers are undocumented. If Anthropic renames or removes them, the
  gateway records nothing and the UI hides the meter instead of showing 0%.
- Numbers go stale between requests and after a restart. The UI shows their
  age, leaves out a window whose reset time has passed (its number no longer
  applies), and hides a connection with no window left.
- Codex plan usage and Antigravity are out of scope. ChatGPT plan responses
  go to the public Responses API, which may not carry Codex's usage headers.
  Antigravity's login never passes through the gateway (ADR 0062).
- A compromised Capsule can affect the numbers only by spending against the
  plan, which it can already do. It cannot write a snapshot directly.
