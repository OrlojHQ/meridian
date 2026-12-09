# ADR 0079: Agent Sandbox idle TTL and expired-runtime recovery

- Status: Accepted
- Date: 2026-12-07
- Amends: ADR 0010 (Sandbox TTL is an idle lifetime rather than an absolute
  create-time deadline), ADR 0019 (provider TTL for Agent Sandbox advances on
  authenticated activity and active Runs, while pause still does not extend
  it), and ADR 0065 (per-Capsule pod-mTLS certificate validity is decoupled
  from the initial idle `shutdownTime`, and lifetimes stop short of it).

## Context

Under ADR 0010, the Kubernetes Agent Sandbox provider set
`spec.lifecycle.shutdownTime` once at creation (`create time + TTL`, default
`24h`) with `ShutdownPolicyDelete` and never updated it. A Capsule that was
running a session, or that was resumed after sleeping, was deleted by the
Agent Sandbox controller exactly 24 hours after creation, along with its
workspace and home PVCs.

This produced three failures:

1. In-flight Runs failed with an opaque "Capsule runtime no longer knows this
   structured session" error because a missing Sandbox was mapped to the same
   `domain.ErrNotFound` sentinel as an unknown `capsuled` session.
2. Waking a sleeping Capsule after expiry failed reconciliation with the bare
   provider error `provider resource <id> is deleted`, and the retry path
   refused it, leaving no recovery in the UI.
3. ADR 0065 set the immutable `<sandbox>-tls` Secret's certificate `NotAfter`
   to `initial shutdownTime + 1h`, so extending `shutdownTime` past that
   point would expire the pod-mTLS certificate and break all in-cluster
   protocol traffic to the Capsule.

## Decision

### 1. Idle lifetime for `agentSandbox.ttl`

- Treat `--agentsandbox-ttl` / `agentSandbox.ttl` (default `24h`, validated to
  `1m..30d` and strictly greater than `operationTimeout + startTimeout +
  setupTimeout`) as an **idle lifetime** while keeping `ShutdownPolicyDelete`.
- Push `spec.lifecycle.shutdownTime` to `now + TTL` on:
  - `Create` (initial spec),
  - `Resume` (in the same conflict-safe update as `OperatingMode=Running`),
  - authenticated Capsule activity (Run start and finish, Thread messages and
    persisted output, shell, deliveries, and other runtime use), and
  - an **active-run heartbeat**: a daemon loop that extends the runtime of
    every Ready Capsule with a started (Starting, Running, or Cancelling) Run.
    It has no batch limit, runs whether or not the live runtime refresh is
    enabled, runs once at daemon start, and does not move `LastActivityAt`, so
    idle pause still sees only real activity. It runs every minute, or every
    `TTL/8` for short TTLs.
- `ShutdownTime` never moves earlier. Updates go through `Get` +
  `verifySandboxIdentity` + `DeepCopy` + `Update` with exponential-backoff
  retry on conflict and transient errors. This preserves ADR 0010's ownership
  check before every mutation and adds no RBAC verbs.
- Extensions never block a caller. The provider extends single-flight per
  Sandbox: a call made while an extension runs returns at once. One attempt
  takes at most `min(operationTimeout, 10s)`. After a failure the provider
  backs off 30 seconds, or 5 seconds once the Sandbox is near expiry. It
  throttles writes to once every 5 minutes, or `TTL/4` when the TTL is
  shorter, except within the near-expiry window (`min(2 * throttle, TTL/2)`).
  Runtime use extends in the background inside the provider, and the
  application extends in the background with at most one extension per
  resource, so a slow or unavailable Kubernetes API delays no request, Thread
  pump, or lock holder. A failed extension records nothing on the Capsule; the
  next activity or heartbeat retries.
- `Pause` and image upgrades (ADR 0064) do **not** extend `shutdownTime`. A
  quiescent sleeping Capsule still expires `TTL` after its last real activity.

### 2. Per-Capsule pod-mTLS certificate validity

- A new `<sandbox>-tls` Secret's certificates are valid for 365 days from
  creation instead of ADR 0065's `shutdownTime + 1h` (about `TTL + 1h`).
- Extensions and `Resume` never set `shutdownTime` later than the earliest
  certificate `NotAfter` minus one hour. The Secret is immutable and never
  rotated, so a Sandbox that outlived its certificate would stay alive and keep
  being extended while every handshake failed. With the cap, a Sandbox created
  before this ADR, whose certificates expire an hour after its first
  `shutdownTime`, keeps that deadline and is then deleted and reported as
  `runtime_gone` like any expired runtime. A new Sandbox used continuously for
  a year is deleted an hour before its certificate expires.
- ADR 0065's other properties are unchanged: each Sandbox gets unique ECDSA
  P-256 server and client pairs pinned to
  `<sandbox-name>.capsule.meridian.invalid`, `client.key` never enters the pod,
  and the Secret is used only while the Sandbox controls it, and is deleted
  with it.

### 3. Expired and removed runtimes, and Start fresh

- `domain.ErrRuntimeDeleted` (wrapping `ErrIllegalTransition`) distinguishes a
  missing or `Expired` Sandbox from an unknown session on a live `capsuled`
  (`ErrNotFound`).
- When reconciliation finds a non-deleted Capsule's provider resource
  `ProviderDeleted`, `ErrNotFound`, or `ErrRuntimeDeleted`, including during
  preparation, setup, and Moment restore, it fails the Capsule's started Runs
  with a clear sentence, pauses their Threads, stops retrying, and marks the
  Capsule `Failed` with failure code `runtime_gone` and a fixed sentence:
  `Capsule runtime expired after 24 idle hours; workspace was removed.` for a
  provider with an idle lifetime, or `Capsule runtime was removed; workspace is
  no longer available.` otherwise. Controller and kubelet text is never copied.
- `runtime_gone` is stored in `capsules.failure_code` (migration 0056). The
  API emits it, and clients and the retry path read the code, never the text.
  The failure text is not a stable interface, and three clients parsing
  prefixes would drift from the server. Migration 0056 widens the column's
  `CHECK` and gives Capsules that failed on the old raw
  `provider resource <id> is deleted` text the code and the neutral sentence,
  so Capsules lost before this change can start fresh.
- A Capsule that already failed for another reason is rewritten to
  `runtime_gone` when a reconcile finds its runtime gone, because Start fresh
  is then its only recovery. The failure names the resource the reconcile
  observed and is recorded only while the Capsule still names it, so a
  reconcile that began before Start fresh cannot fail the new runtime.
- `POST /capsules/{capsuleId}/retry` on a `runtime_gone` Capsule is an explicit
  operator **Start fresh**. It re-checks that the Project accepts work and the
  Project isolation floor (ADR 0050), clears `ProviderResourceID`, resets
  preparation, and records a `capsule.runtime_recreated` event naming the
  replaced resource. Before creating the new runtime, the reconciler deletes
  what is left of the replaced one: a Docker Capsule's named workspace and home
  volumes outlive its container and would otherwise be mounted again. The next
  Thread start after the event begins a fresh harness session instead of
  resuming state that lived in the old home directory. Retry of any other
  failure is unchanged.
- Capsule reads include `expiresAt` for a Ready or Paused Capsule on a provider
  with an idle lifetime. It is the `shutdownTime` the provider last observed or
  wrote. Before the provider has seen the runtime since the daemon started, it
  is estimated as `LastActivityAt + TTL`, which is early for a runtime the
  heartbeat extended. The daemon reconciles every Capsule and runs the
  heartbeat at startup, which replaces the estimate.

## Consequences

- Active Capsules and long-running Runs are no longer deleted 24 hours after
  creation, while idle Capsules are still deleted by the Agent Sandbox
  controller after `agentSandbox.ttl` of inactivity.
- A Capsule that stays active retains cluster compute and storage until it
  becomes idle or is deleted, for at most the certificate lifetime. Namespace
  `ResourceQuota`, `LimitRange`, `MaxLiveCapsules`, and operator deletion
  remain the hard capacity bounds.
- A leaked per-Capsule pod-mTLS key is usable for up to 365 days instead of
  about `TTL + 1h`. It is accepted only by that one Sandbox's `capsuled`,
  under its pinned name, and it is destroyed with the Sandbox. A suspected
  compromise is still handled by deleting and recreating the Capsule.
- Sandboxes created before this ADR keep their original deadline. They expire
  cleanly and offer Start fresh.
- Expired Capsules fail with a clear message and recover in one click without
  losing encrypted Thread history.
