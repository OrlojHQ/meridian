# ADR 0075: Agent Sandbox idle TTL and expired-runtime recovery

- Status: Accepted
- Date: 2026-12-07
- Amends: ADR 0010 (Sandbox TTL is an idle lifetime rather than an absolute
  create-time deadline), ADR 0019 (provider TTL for Agent Sandbox advances on
  authenticated activity and active Runs, while pause still does not extend
  it), and ADR 0065 (per-Capsule pod-mTLS certificate validity is decoupled
  from the initial idle `shutdownTime`).

## Context

Under ADR 0010, the Kubernetes Agent Sandbox provider set
`spec.lifecycle.shutdownTime` once at creation (`create time + TTL`, default
`24h`) with `ShutdownPolicyDelete` and never updated it. In production, a
Capsule that was actively running a session or resumed after sleeping was
deleted by the Agent Sandbox controller exactly 24 hours after creation, along
with its workspace and home PVCs.

This produced three failures:

1. In-flight Runs failed with an opaque "Capsule runtime no longer knows this
   structured session" error because a missing Sandbox was mapped to the same
   `domain.ErrNotFound` sentinel as an unknown `capsuled` session.
2. Waking a sleeping Capsule after expiry failed reconciliation with the bare
   provider error `provider resource <id> is deleted`, leaving no recovery path
   in the UI.
3. Because ADR 0065 set the immutable `<sandbox>-tls` Secret's certificate
   `NotAfter` to `initial shutdownTime + 1h`, simply extending `shutdownTime`
   past 25 hours would expire the mounted pod-mTLS certificate and break all
   in-cluster protocol traffic to active Capsules.

## Decision

### 1. Idle lifetime for `agentSandbox.ttl`

- Treat `--agentsandbox-ttl` / `agentSandbox.ttl` (default `24h`, validated to
  `1m..30d` and strictly greater than `operationTimeout + startTimeout +
  setupTimeout`) as an **idle lifetime** while keeping `ShutdownPolicyDelete`.
- Push `spec.lifecycle.shutdownTime` to `now + TTL` on:
  - `Create` (initial spec),
  - `Resume` (in the same conflict-safe update as `OperatingMode=Running`),
  - authenticated Capsule activity (Run start/finish, Thread messages and
    persisted output, shell, git, file access, previews, deliveries), and
  - a throttled heartbeat while any non-terminal Run is active (driven by
    background runtime refresh and active Thread pumps).
- Throttle lifetime updates per Sandbox to at most once every 5 minutes (or
  `TTL/4` when `TTL` is shorter), bypassing the throttle if the Sandbox is
  within the near-expiry lead window (`min(2 * throttle, TTL/2)`) so active
  work is never expired by the controller.
- Perform updates via `Get` + `verifySandboxIdentity` + `DeepCopy` + `Update`
  with exponential-backoff retry on conflict and transient API errors. This
  preserves ADR 0010's ownership verification before every mutation and adds no
  new RBAC verbs (`get` and `update` on `sandboxes` already exist).
- `Pause` and background idle image upgrades (ADR 0064) do **not** extend
  `shutdownTime`. A quiescent sleeping Capsule still expires `TTL` after its
  last real activity.

### 2. Per-Capsule pod-mTLS certificate validity

- Decouple the immutable `<sandbox>-tls` Secret's `NotAfter` from the initial
  idle `shutdownTime`, setting it to 365 days from creation (or
  `shutdownTime + 1h` if larger).
- Security properties from ADR 0065 remain intact: each Sandbox still gets
  unique ECDSA P-256 server and client pairs pinned to
  `<sandbox-name>.capsule.meridian.invalid`, `client.key` never enters the pod,
  and the Secret remains owner-referenced to the Sandbox and deleted by
  `Provider.Delete` and Kubernetes garbage collection when the Sandbox is
  removed.

### 3. Explicit expired/removed runtime handling and "Start fresh"

- Introduce `domain.ErrRuntimeDeleted` (wrapping `ErrIllegalTransition`) so a
  missing or `Expired` Sandbox is distinguished from an unknown session on a
  live `capsuled` (`ErrNotFound`).
- When reconciliation observes a non-deleted Capsule's provider resource as
  `ProviderDeleted`, `ErrNotFound`, or `ErrRuntimeDeleted`, fail any active
  Runs with a clear sentence, pause their Threads, stop reconcile retries
  immediately, and mark the Capsule `Failed` with a canonical user-readable
  reason (e.g. `"Capsule runtime expired after 24 idle hours; workspace was
  removed."` for idle-TTL providers, or `"Capsule runtime was removed
  externally; workspace is no longer available."` otherwise). Controller and
  kubelet text is never copied into the failure.
- Surface `failureCode: "runtime_gone"` (derived from the canonical failure
  sentence at the API boundary, requiring no database migration) and optional
  `expiresAt` (from the provider's cached `shutdownTime` or
  `lastActivityAt + TTL`) on the public `Capsule` resource so sleeping Capsules
  near expiry are visible across Capsule, Thread, sidebar, and board views.
- Allow `POST /capsules/{capsuleId}/retry` on a `runtime_gone` Capsule as an
  explicit operator-triggered **Start fresh** action: after re-checking Project
  acceptance and isolation floor (ADR 0050), it clears `ProviderResourceID`,
  resets preparation state, records a `capsule.runtime_recreated` event, and
  enqueues creation of a fresh runtime and workspace for the same Capsule and
  Thread(s). When the Thread next starts/resumes, `capsule.runtime_recreated`
  after the last harness resume record forces a fresh harness session
  (`KindStart`) rather than pretending old harness state or workspace files
  survived.

## Consequences

- Active Capsules and long-running Runs are no longer silently killed 24 hours
  after creation, while idle Capsules are still garbage-collected automatically
  by the Agent Sandbox controller after `agentSandbox.ttl` of inactivity.
- A Capsule that remains continuously active for more than 24 hours retains
  cluster compute/storage until it becomes idle or is explicitly deleted;
  namespace `ResourceQuota`, `LimitRange`, `MaxLiveCapsules`, and operator
  deletion remain the hard capacity bounds.
- A compromised per-Capsule pod-mTLS certificate now has a 365-day upper bound
  instead of 25 hours, though it remains valid only for that single Sandbox's
  pinned identity and is destroyed with the Sandbox. Rotating a suspected
  compromise still follows the existing guidance: delete and recreate the
  Capsule.
- Expired sleeping Capsules fail honestly with a clear message and recover in
  one click without losing encrypted Thread history.
