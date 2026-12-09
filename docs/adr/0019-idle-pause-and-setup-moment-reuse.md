# ADR 0019: Pause idle Capsules and reuse setup Moments

- Status: Accepted; amended by ADR 0079 (Agent Sandbox `ttl` is an idle lifetime extended on activity and active Runs, not on pause)
- Date: 2026-08-24

## Context

Thread-first sessions always receive a fresh Capsule, but keeping inactive
compute running wastes local or cluster capacity and repeating deterministic
clone and setup work increases startup latency. Runtime idleness, provider
lifetime, artifact retention, and prepared-workspace reuse are different
clocks and must not be collapsed into one TTL.

## Decision

- Maintain a durable Capsule activity clock from authenticated user and
  session use: Thread mutations, Run or adapter progress, PTY traffic, preview
  traffic, sync, file access, and delivery activity. Health probes,
  reconciliation polls, and passive status reads do not keep a Capsule active.
- After the configured idle interval, reconcile a quiescent Capsule to the
  provider's pause or suspend operation. Active setup, archive transfer, Run,
  delivery, PTY, or preview work blocks pausing. Providers without the required
  pause semantics fail that policy explicitly rather than simulating it by
  destroying the workspace.
- Wake a paused Capsule on an authenticated operation that needs its runtime or
  filesystem. Resume is asynchronous and idempotent; the requested operation
  waits for readiness or returns observable pending state instead of bypassing
  the provider boundary.
- After clone and successful setup, capture an explicitly preparation-only
  Meridian Moment eligible for reuse. A fresh Capsule may restore that Moment
  and still remains a new Capsule with new runtime credentials, Thread, and
  mutable lineage.
- Key setup reuse by a versioned prepare hash over every input that can affect
  prepared bytes, including canonical repository identity and exact source
  revision, immutable image identity, setup argument array, relevant Project
  configuration, platform, and preparation-protocol version. A mismatch or
  unverifiable input runs preparation normally.
- Never include broker grants, resolved harness secrets, runtime tokens,
  transcripts, local overlays, session state, or post-setup user work in a
  reusable setup Moment. Verify the archive and manifest before every restore.
- Keep separate policy values and audit reasons for idle pause, absolute
  provider or Capsule lifetime, setup-cache retention, ordinary Moment
  retention, and ticket or credential expiry. Pause does not renew or defeat an
  absolute deletion TTL; cache expiry does not delete a live Capsule or a
  user-created Moment.

## Consequences

Idle compute can stop while durable workspace state remains available, and
fresh Thread startup can skip deterministic preparation without sharing a
mutable session. Waking adds latency and active tunnels terminate on pause.
Repository setup that depends on undeclared time, network, mutable package
indexes, or external state may produce a technically matching but stale cache,
so policy may disable reuse and cache identity must remain visible.

This ADR defines target behavior; existing provider TTL and preparation-marker
behavior do not by themselves implement the activity clock or setup-Moment
cache.

## Prepared-workspace implementation revision

Native and structured Capsules use staged preparation when supported by the
provider: allocate the approved image and clone source, inspect the exact checkout
and running image, then restore matching workspace artifacts or execute setup.
The initial implementation still clones on cache hits, keeping source resolution
inside the Capsule and avoiding a second privileged repository resolver.

Preparation v2 freezes repository, image selection, clone-secret reference and setup
arguments durably before runtime creation. Reuse binds exact source HEAD, actual
image digest, OS/architecture, setup arguments and protocol version; repository
script contents are covered by the exact commit. Personal setup is applied only
after preparation. Legacy cache entries are invalidated by migration. Entries are
project-scoped, bounded, and expire after 72 hours. Providers without staged
preparation prepare fresh and do not reuse the old insufficiently keyed cache.

Workspace artifacts do not capture installed system packages or private homes.
This change does not imply whole-machine snapshots or a microVM backend.

### Pre-clone revision resolution addendum

When a Project already has at least one unexpired preparation-v2 setup cache
entry and reuse is enabled, staged preparation may start the Capsule without
cloning and call `POST /v1/preparation/resolve` on `capsuled`. The supervisor
runs `git ls-remote -- <repositoryUrl> HEAD` inside the Capsule using the same
ephemeral `/run/meridian-session` `GIT_ASKPASS` helper (wiping credentials
immediately) and returns `{sourceRevision, platform}`. Meridian computes the
exact v2 `CacheKey` from `{sourceRevision, platform, imageDigest, setup}`: on a
cache hit it restores the verified workspace archive directly without running
`git clone`; on a cache miss, a missing/empty remote `HEAD`, or an older
Capsule image that does not expose `/v1/preparation/resolve` (`404`), it falls
back transparently to cloning inside the Capsule via `POST /v1/prepare`,
inspecting `HEAD`, running `FinishPreparation`, and publishing a fresh setup
cache entry. Projects with no unexpired cache entries skip `ls-remote` and
clone directly.
