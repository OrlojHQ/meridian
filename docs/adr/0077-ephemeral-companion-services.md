# ADR 0077: Ephemeral companion services

- Status: Accepted
- Date: 2026-12-07
- Amends: ADR 0001 (product boundary), ADR 0004 (workspace Moments),
  ADR 0006 (credential boundary)
- Extends: ADR 0046 (per-user identity), ADR 0050 (verified RuntimeClasses),
  ADR 0075 (ephemeral Station MCP servers), ADR 0076 (Kubernetes MCP runtime)

## Context

Coding agents and developers regularly need backing services — PostgreSQL,
Redis, MinIO, or a custom TCP service — to run migrations, integration tests,
and full-stack development servers. Running Docker-in-Docker (DinD) or mounting
a host Docker socket inside a Capsule violates Meridian's core security
boundary (`docs/threat-model.md`). Maintaining per-repository Dockerfiles or
shared external test databases also creates cross-run state collisions between
parallel subagent Capsules.

Meridian already manages ephemeral Station-owned companion workloads for MCP
servers (ADR 0075, ADR 0076). Extending the same Station-managed ephemeral
companion primitive lets `meridiand` boot hardened backing services alongside
each Capsule without exposing any container runtime API to the Capsule.

## Decision

A Project may declare up to `--max-capsule-services` (default 4) ephemeral
companion services. Each service is either a hardened built-in preset
(`postgres`, `redis`, `minio`) or a bounded `custom` image.

### Image pinning and validation

On create or update of a Project service, `meridiand` resolves the supplied
image reference to an immutable `name@sha256:…` digest using the provider's
existing image resolver (`ResolveImage` on Docker; `resolveRegistryDigest` via
`dialpolicy.PublicClient()` on Kubernetes) and stores both the user-entered
`image` and `resolved_image`. Companion containers launch strictly from
`resolved_image`; unpinned references are rejected at launch.

Service names are DNS-1123 labels (`[a-z0-9-]{1,32}`) that start with a
letter, excluding `localhost`, `capsule`, `capsuled`, and `meridian`, unique per
Project. A name also derives Capsule variable prefixes (`my-db` → `MY_DB_HOST`),
so names whose prefix lands in a reserved or sensitive variable family
(`meridian-*`, `docker`, `git`, `ld`, ...) are refused. Declared ports must be in
`1024–65535`, unique per Project and per Capsule, and must not collide with
`capsuled` ports (`7777`, `7778`). Memory limits are bounded to `64–2048` MiB
(default `512` MiB).

On Docker, `--max-companion-containers` (default 32) bounds total Station-wide
companion service containers. Create, Resume, and Reset count and start
companions under one provider lock, so concurrent Capsules cannot together
exceed it. On Kubernetes the flag is not enforced: companion sidecars are part
of each Capsule Pod and are bounded by the Pod's per-container limits, the
per-Project service cap, and the operator's namespace `ResourceQuota`.

### Built-in presets and container hardening

Every companion container runs non-root with `CapDrop: ALL`,
`no-new-privileges`, `ReadonlyRootfs: true`, bounded `tmpfs` (or memory-backed
`EmptyDir` on Kubernetes), memory/CPU/PID limits, zero host-published ports,
and no Docker socket or workspace mount:

Built-in presets listen on the service's declared port (`-c port=`,
`--port`, `--address :`), so two services of one preset never collide on a
Kubernetes Pod's shared loopback. Writable data tmpfs mounts are `noexec`.

- `postgres` (`postgres:16-alpine`): `70:70`, `PGDATA=/var/lib/postgresql/data/pgdata`,
  `-c unix_socket_directories=/tmp`, bounded tmpfs at `/var/lib/postgresql/data`
  (512 MiB, owned by `70:70`) and `/tmp` (64 MiB). Running directly as `70:70`
  skips `docker-entrypoint.sh`'s root `chown`/`gosu` step. Optional `init_sql`
  (up to 64 KiB) is mounted read-only at `/docker-entrypoint-initdb.d/01-init.sql`.
- `redis` (`redis:7-alpine`): `999:999`, `redis-server --save "" --appendonly no --dir /tmp`,
  bounded tmpfs at `/tmp` (128 MiB).
- `minio` (`minio/minio`): non-root (`65534:65534`), `server /data`, bounded
  tmpfs at `/data` (512 MiB) and `/tmp` (64 MiB).
- `custom`: non-root (`65534:65534`; on Docker the image's own user only when
  it is a numeric non-zero UID and, if given, GID — a user name could map to
  UID 0), bounded `/tmp` tmpfs plus up to 2 declared writable tmpfs paths
  (custom services only), non-secret
  env vars, optional sealed custom secret env vars, and optional Capsule env
  templates with `<host>`/`<port>` substitution.

### Portable networking across Docker and Kubernetes

- **Docker:** When a Capsule has pinned services, `meridiand` creates an
  `internal: true` bridge network `meridian-<hash>-services` (`role=services-network`)
  in addition to the Capsule's egress network. The Capsule container connects to
  both networks. Each companion container connects **only** to
  `meridian-<hash>-services` with network alias `<serviceName>`, zero published
  host ports, and zero internet egress.
- **Kubernetes (`agentsandbox`):** Companion services run as Kubernetes native
  sidecars (`initContainers` with `restartPolicy: Always`) inside the Capsule's
  `Sandbox` PodTemplate, sharing the Sandbox's verified `RuntimeClass` (ADR
  0050), `automountServiceAccountToken: false`, and Pod `NetworkPolicy`.
  `PodSpec.HostAliases` maps `127.0.0.1` to every declared `<serviceName>` so
  `postgres:5432` and `redis:6379` resolve identically inside the Capsule.

### Ephemeral credentials, environment delivery, and preview filtering

Creating a Capsule snapshots its enabled Project services (or a caller-selected
subset via `serviceNames`) into `capsule_services`. Random per-Capsule
credentials (`PGPASSWORD`, `AWS_SECRET_ACCESS_KEY`, etc., 24 random bytes) are
generated with `crypto/rand` and sealed under the installation credential KEK
(never plaintext in SQLite, never written to `/workspace`, never captured in
Moments, and never emitted in logs or audit records).

Without an installation key a Station refuses to pin credentialed presets or
sealed custom secrets, and refuses to launch a pin whose envelope it cannot
open: a service never boots with an empty password. The startup key check
counts sealed service rows, so a missing key file is never silently replaced.

`meridiand` delivers the computed Capsule service environment map and reserved
service ports to `capsuled` over the authenticated supervisor channel. Service
variables never override harness secrets, setup, Git, or gateway variables:
`capsuled` layers them underneath. Both `meridiand` and `capsuled` refuse
service variables in the `MERIDIAN_` namespace (any case) and loader, shell,
path, proxy, TLS trust, Docker, and Git variables (`PATH`, `HOME`, `LD_*`,
`BASH_ENV`, `DOCKER_*`, `GIT_*`, `HTTP_PROXY`, `SSL_CERT_FILE`, ...).
`capsuled` probes only service-name targets (never IP addresses or URLs) on
non-capsuled ports, without any ambient proxy.
`capsuled` injects that environment into workspace Setup/Preparation,
Structured Runs, legacy PTY Runs, Interactive Terminal shells, and Project
Checks, and excludes reserved service ports from `discoverListeningPorts()` so
backing services are never offered as HTTP preview ports on Kubernetes.

### Lifecycle, scale-to-zero, and fast reset

- **Create / Resume:** Companion services start alongside Capsule boot
  (`PhaseStartingServices`) and are verified ready from inside the Capsule's
  network namespace before Setup/Preparation runs. A Create that fails removes
  the companions it started. A Resume retry starts any pinned service that is
  not ready, even after the runtime itself came back.
- **Fork / Rewind:** A descendant pins its source Capsule's service selection
  (or the Project's enabled services) with fresh credentials.
- **Image upgrade:** The replacement `capsuled` joins the services network and
  is handed the service environment again once the upgrade is recorded.
- **Pause:** Companion containers on Docker are stopped and removed, reclaiming
  100% of companion RAM/CPU/tmpfs. On Kubernetes, suspending the `Sandbox`
  terminates the Pod and all sidecars automatically.
- **Seal / Delete:** All companion containers, `services-network`, init SQL
  staging directories, and Kubernetes service Secrets are deleted; `meridiand`
  also reaps orphaned companion resources on startup and shutdown.
- **Reset (`POST /api/v1/capsules/{id}/services/{name}/reset`):** On Docker,
  stops and recreates a single companion container fresh without rebuilding the
  Capsule. The reset holds the Capsule's `service_reset` maintenance state, so
  Pause, Delete, and Seal wait for it. On Kubernetes, returns clear guidance to pause and resume the
  Capsule so its Pod sidecars restart cleanly.

### Out of scope

- Persistent multi-Capsule shared databases or including database state inside
  workspace Moments (Moments remain strictly `/workspace` archives per ADR 0004).
- Arbitrary Docker Compose file parsing.

## Consequences

- Real integration tests and migrations run inside Capsules without DinD or a
  Docker socket, and parallel subagent Capsules never share database state.
- At rest (paused, sealed, or idle), zero companion containers consume host
  memory or CPU.
- Companion services on Docker have zero internet egress and zero host ports;
  on Kubernetes they inherit the Capsule Pod's verified RuntimeClass and
  NetworkPolicy.
