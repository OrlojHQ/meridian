# Meridian threat model

## Status and scope

This threat model establishes security requirements for Meridian's intended
architecture, including single-user release operations, backup/restore,
content-free observability, and supply-chain policy.
Docker is trusted single-user local development. Agent Sandbox orchestrates
pod/PVC lifecycle but does not itself provide an isolation boundary or justify
an untrusted multi-tenant claim.

The initial deployment assumption is one trusted human operator on a dedicated or personally controlled host. The code, repositories, dependencies, and agent actions executed in a future Capsule remain untrusted even under that assumption.

ADRs 0014 through 0022 are requirements for this architecture. API
authentication, brokered named secrets, private clone, local sync, file
browsing, idle pause, setup cache, and delivery are implemented. Agent Sandbox
Moments and previews remain unimplemented (ADR 0018). Where current behavior
differs, it is called out explicitly and must fail closed.

ADR 0046 adds a team mode: one installation per team, with per-user identity
and ownership. It is implemented: ownership on every row, authorization in
`internal/app`, owner-bound credential envelopes, the audit log, OIDC sign-in,
user sessions, the installation claim, personal access tokens, membership
administration, and the break-glass installation bearer with departed-member
transfer and delete. An installation that is not claimed stays in single-user
mode, where the installation bearer and its browser cookie act as the one
user, the bootstrap owner. "Team mode and per-user identity" below states the
team-mode threats and controls.

ADR 0049 adds per-user workstation profiles: one import of a
laptop's harness setups and git identity, a default connection per harness,
and a computed diagnostic. "Workstation profiles" below states its threats
and controls.

ADR 0050 adds provider isolation classes. Every provider advertises the
isolation class it actually verified — `container`, `sandbox`, or `microvm` —
and a Project may require a class, enforced fail-closed before Capsule
creation. The Kubernetes Agent Sandbox provider grounds a `sandbox` or
`microvm` claim in the node's RuntimeClass handler, read through a
one-resource ClusterRole, rather than in configuration text. Per-user scoping
(ADR 0046) already restricts object visibility at the API: team admins manage
membership and audit without reading other users' objects, and the break-glass
installation bearer is refused on object endpoints. Isolation-class
requirements bind Capsule placement, not API visibility. "Host escape and
cross-Capsule access" below states the class vocabulary and its limits.

## Assets

Assets requiring protection include:

- host files, devices, processes, credentials, and network identity;
- the installation API bearer, credential and transcript KEKs, encrypted named
  secrets, control-plane signing keys, provider credentials, database, and
  configuration;
- source repositories, uncommitted work, private dependencies, and Git identity;
- temporary clone, harness, push, pull-request, model-provider, cloud, and
  package-registry credentials;
- Capsule filesystems, Moments, lineage, explicit structured Thread
  transcripts and installation transcript keys, logs, events, terminal data,
  and artifacts;
- API, terminal, preview, and provider control channels; and
- availability, compute, storage, network quotas, and billing authority.

## Trust boundaries

The principal boundaries are between:

1. a client (browser, desktop shell, CLI, or TUI) and the authenticated
   control-plane APIs: in single-user mode the one operator with the
   installation bearer, in team mode each signed-in member;
2. the control plane and its SQLite database/local artifact storage;
3. the control plane and the credential broker;
4. the control plane and a Capsule provider;
5. the provider/host and each Capsule;
6. `capsuled` and untrusted processes inside its Capsule;
7. a Capsule and external networks, source hosts, registries, and model services;
8. authenticated ingress and terminal or preview services inside a Capsule; and
9. Capsule-originated coordination requests, pulled by the control plane from
   `capsuled`, and the control plane's delegated actions on other Capsules
   (ADR 0029).
10. in team mode (ADR 0046), one user's clients and another user's objects,
    and the control plane and the operator's OIDC identity provider.

Crossing a boundary requires authenticated identity, explicit authorization,
bounded input, and auditable outcomes. In single-user mode the API has one
principal, the bootstrap owner. Team mode adds members with private ownership
on one installation; it is not a tenant boundary between mutually untrusted
organizations. A provider's
advertised isolation class is a security property and must not be silently
downgraded.

## Hostile inputs and actors

Meridian assumes the following may be malicious or compromised:

- a repository, its history, submodules, hooks, setup scripts, build tools, and devcontainer metadata;
- agent-generated source, shell commands, tool calls, configuration, and output;
- package dependencies, compiler plugins, language servers, and development servers;
- web content, issues, pull requests, documentation, logs, and other prompt-injection sources;
- coding-agent harnesses, MCP servers, plugins, browser automation, and tools installed in a Capsule;
- files, archives, terminal escape sequences, HTTP headers, event payloads, and generated diffs returned by a Capsule;
- local-sync archives and remote metadata, browsed filenames and file bytes,
  setup-cache archives, and pull-request fields;
- coordination requests from any process in a lead or subagent Capsule,
  agent-authored subagent names and prompts, subagent reports returned to a
  lead, bounded git patch series a lead fetches from a subagent Capsule, and
  the files under `$HOME/.meridian/coord` that hold them on request;
- working notes written by any member of a lead tree, Project note
  proposals from a lead or subagent Capsule, and approved Project notes that
  began as one (ADR 0060, proposed);
- external services reached over the network and credentials returned by integrations;
- in team mode, another authenticated teammate who must not reach your
  objects, and OIDC callback parameters, ID tokens, and claims; and
- another tenant or operator in deployment modes that exceed the initial single-user assumption.

Compromise of the host, control plane, provider control plane, browser, or the trusted operator is outside the protection offered by Capsule isolation, but deployments must still minimize blast radius and support recovery.

## Threats and required controls

### Host escape and cross-Capsule access

Untrusted code may exploit the kernel, container runtime, `capsuled`, mounted filesystems, device access, or provider APIs to reach the host or another Capsule. Capsules must run non-root where possible, without privileged mode, host namespaces, host paths, broad Linux capabilities, or direct runtime control. Apply explicit CPU, memory, process, disk, and time limits. Provider conformance tests must verify teardown and cross-Capsule isolation.

Container isolation is acceptable only for trusted single-user development where the human accepts that a container escape can compromise the host. It is not a multi-tenant security boundary. Multi-user, internet-exposed, sensitive, or mutually untrusted workloads require stronger isolation such as microVMs, Kata Containers, gVisor or another appropriately hardened sandbox, dedicated nodes/accounts, and independently evaluated network and storage boundaries.

### Docker socket consequences

Mounting `/var/run/docker.sock` into a Capsule, forwarding an unprotected Docker API, or granting equivalent container-runtime credentials gives Capsule code host-level control in ordinary Docker deployments. An attacker can create privileged containers, mount and modify the host root filesystem, enter host namespaces, read other containers' files and environment variables, steal image/registry credentials, publish host ports, change networks, kill workloads, establish persistence, and delete evidence. Docker group access is effectively root access.

Meridian must never expose the host Docker socket or equivalent runtime API to untrusted Capsule code. A socket proxy with a reduced verb list is still a high-risk privileged component and is not a general isolation boundary. If nested image builds are required later, use an isolated builder with a narrow API, separate credentials and cache, no host mounts, and its own resource and network policy. Remote Docker endpoints require mutual TLS, authorization, network restriction, and separate tenancy, but even authenticated API access still grants the authority exposed by that daemon.

Docker image-pull progress is untrusted input even though the local daemon is the operator's. Meridian reads that stream only to publish numeric byte counts and a fixed startup-phase vocabulary. Registry messages, layer identifiers that are not a bounded token, and any other text are classified into `registry_unreachable`, `auth_required`, or `image_not_found` — or a fixed generic sentence — and are not stored, logged as the Capsule failure, or returned by the API. Progress events are throttled. Agent Sandbox reports the same phases from pod waiting reasons and does not copy kubelet messages.

In the Docker deployment, only `meridiand` accesses Docker. Each Capsule receives one owned volume at `/workspace`, one bridge network, and one non-root container with dropped capabilities, `no-new-privileges`, a read-only root filesystem, bounded tmpfs paths, CPU/memory/PID limits, and a supervisor port published to host loopback. The general `/tmp` tmpfs is `noexec`; the private `/home/capsule` tmpfs remains executable because native harness runtimes such as Bun must load generated libraries there. The short-lived git credential helper is written under that home tmpfs. A helper on noexec `/tmp` never runs, so a private clone looks unauthenticated. This does not expand the trust boundary: Capsule code can already execute from its owned workspace, and container isolation is not a hostile multi-tenant boundary. Workspace capture and restore use only that loopback-bound, versioned, bearer-authenticated endpoint; no Docker archive extraction or host path is exposed to the Capsule. A Docker or kernel escape can still compromise the host.

Agent Sandbox creates the pod and PVC but does not strengthen
the container runtime. Capsule pods remain non-root, capability-free,
seccomp-default, service-account-token-free, and read-only outside bounded
writable mounts. A validated gVisor/Kata RuntimeClass, dedicated nodes where
appropriate, storage/network isolation, admission policy, and external review
are required before hostile multi-tenancy. The chart installs or certifies none
of those controls. An in-cluster control plane reaches `capsuled` on the pod
IP over mutual TLS pinned to that one Capsule; see "Agent Sandbox pod-network
transport (ADR 0065)" below.

Isolation classes (ADR 0050) make the boundary explicit instead of implied.
Each provider advertises one class it verified — `container` for a shared
host kernel with no added user-kernel boundary, `sandbox` for an added
user-kernel boundary inside the host kernel's process tree (gVisor `runsc`),
`microvm` for a hardware-virtualized guest with its own kernel (Kata under
QEMU, Cloud Hypervisor, or Dragonball). The order is strict
(`container < sandbox < microvm`), a class is never downgraded to meet a
requirement, and an unmet Project requirement fails Capsule creation with a
fixed error before any side effect. The Agent Sandbox provider verifies its
declared class by reading the configured RuntimeClass and comparing its
handler to a known set: `runc`, `crun`, and `youki` are never accepted as
isolating, and `kata-fc` is not accepted as `microvm` because Meridian does
not provision the block storage Firecracker requires. A verified class
describes the boundary between Capsule processes and the host kernel only. It
says nothing about guest supply-chain integrity (the operator pins guest
kernels and images), about network or storage tenancy, or about who can read
objects at the API — and container-class Capsules still share the host kernel
between teammates until an installation runs a stronger class.

The handler check trusts the node. Meridian reads the handler name from the
Kubernetes API; it cannot see which runtime binary containerd maps that name
to, so a cluster admin who maps `kata-qemu` to `runc` defeats it. The Kata
validation (`make agentsandbox-kata-validation`, run by an operator on KVM
nodes) checks from inside the Capsule that the guest kernel differs from the
node's, and checks pause, workspace persistence, and NetworkPolicy egress. A
Kind run proves the API verification flow only, not isolation. A microVM
protects the node and other Capsules at the kernel boundary; cluster admins,
etcd, and the storage system can still read workspace PVCs and token
Secrets, and ADR 0010's bar for untrusted multi-tenancy (a validated
RuntimeClass plus node, storage, network, and control-plane controls and
external review) still applies.

### Credential theft and persistence

Untrusted processes may read environment variables, command arguments, config files, shell history, process metadata, logs, swap, or snapshots. They may trick tools into forwarding credentials. Reusable credentials remain outside Capsules. The broker issues short-lived, narrowly scoped credentials or performs a constrained operation on behalf of the Capsule. Plaintext credentials must not be persisted in SQLite, local artifacts, Moments, logs, events, crash dumps, or generated configuration. Redact known secret forms, prevent command-line disclosure, support revocation, and audit issuance and use.

The target named-secret store uses authenticated envelope encryption under a
dedicated installation credential KEK. That KEK is distinct from the
transcript KEK, held outside SQLite, artifacts, Moments, and backups, and
protected and rotated independently. Database theft still reveals secret
names, purposes, and metadata; compromise of both the daemon and KEK defeats
at-rest protection. Losing the KEK makes the ciphertext unrecoverable.

Every secret is bound to exactly one of `git_https`, `git_push`, `github_api`,
or `harness_env`. Private clone receives only a repository-bound, clone-time
one-shot Git grant. A harness secret is resolved only for its approved session
and may be exposed to that hostile process and its descendants, but must not be
written to the workspace or retained in a Moment. Push receives an
exact-repository, exact-ref, one-shot grant; GitHub pull-request API authority
stays host-side. Temporary material is revoked or discarded after its single
operation and omitted from command arguments and ambient credential helpers.

An owner may also store one GitHub connection (ADR 0051). It is a separate
envelope, not a secret that can be named for more than one purpose. When a
Project does not name a secret for clone, push, or pull request, the station
uses that connection for the missing purpose and still issues only a one-shot
git grant or a host-side pull request. A named secret wins. The connection is
used only for an HTTPS `github.com` repository on the default port: a Project
on any other host never receives the GitHub token, clones anonymously, and
needs a named secret to push. The station reads
the host `gh` token only after the owner confirms, and only for a loopback
request on a single-user Station. Finding `gh` and running `gh auth status`
does not take the token and does not keep command output, which can contain
one. A connection check may read the token again
when that stored login came from `gh`, to replace an expired or
re-authenticated token. Team mode and remote requests never read it. The
device-flow device code stays in
memory. The connection token is never returned by the API or placed in a
Capsule environment. A Station may also store up to ten GitHub Apps, at most
one per GitHub account (ADR 0061, ADR 0074). Each App's private key, webhook
secret, and client secret are a separate envelope under the same
installation KEK, bound to that App's row id, so one App's ciphertext does
not open as another's. A token for a repository comes from the App owned by
the repository's owner first, then from any other App that covers it. They are not returned by the API and do
not enter a Capsule. A Capsule session may receive a short-lived
installation token scoped to its repository. That token is redacted from
run output and structured frames. The Station refreshes it before it
expires and keeps retrying after a failure. capsuled accepts a refresh only
in place of a token file a session or shell start wrote, so re-arming the
refresh for every Ready Capsule after a daemon start or resume never gives a
token to a Capsule that had none. Refresh failures are logged and recorded
as Capsule events without the token. Turning Capsule GitHub access off ends
the refresh, and the token already in the Capsule expires within the hour. Setup, preparation, and project checks
do not receive it. A clone GitHub refuses is stored as a fixed sentence
naming the repository, never git stderr, which can contain a credential URL. A GitHub rate
limit is not read as an access answer, so it never marks a repository private
or fails a Capsule on its own.

Deleting a Project destroys named secrets that no other live Project still
names (ADR 0039). The live row is removed, including ciphertext, nonce, and
envelope metadata. A secret another live Project still names is kept. The
delete does not shred backups, filesystem snapshots, SQLite free pages, swap,
or other copies; those follow the installation retention policy. Installation
provider connections stay; only that Project's grant is removed.

Official Anthropic logins used by Claude Code follow the provider gateway
instead of `harness_env` (ADR 0036). The operator signs in from the Meridian
UI. The daemon runs Claude Code's OAuth client, holds the PKCE verifier only
in memory, and stores the access token and refresh token as authenticated
ciphertext. A pasted API key or setup token is the fallback and uses the same
envelope. The gateway reads the current access token only while forwarding a
leased request and does not place the login in the Capsule spec, the harness
environment, a volume, an image layer, or a prompt.

Kubernetes Capsules use one high-entropy immutable namespaced Secret solely for
the private supervisor token. It is owner-referenced and projected with mode
0400 requested; Kubernetes `fsGroup` handling may expose it to the Capsule
process as root:10001 mode 0440. `capsuled` rejects token files with other-user,
execute, or group-write access. Plaintext is absent from labels, annotations,
arguments, SQLite, and logs. This does not protect it from cluster
administrators, etcd or backup access, node agents, or RBAC principals able to
read Secrets.

### Network exfiltration and lateral movement

A compromised Capsule can encode source or credentials into any allowed request, including DNS and model prompts. Review-only presentation does not prevent exfiltration. Egress should be deny-by-default, destination- and protocol-scoped, logged with privacy-aware metadata, and grant exceptions explicitly. Block cloud metadata services, host-local services, control-plane administrative endpoints, and other Capsules. Stronger deployments need network policy enforced outside the Capsule and controls appropriate to data sensitivity; no policy can guarantee confidentiality while arbitrary outbound communication is allowed.

The chart permits DNS, Capsule TCP to the in-namespace control-plane
provider gateway, operator-selected Capsule CIDRs, and operator-selected
control-plane CIDRs for the Kubernetes API and for HTTPS model providers.
Capsules do not receive provider CIDRs, API-server CIDRs, cloud metadata,
default internet egress, or a host Docker socket. Inference to
`api.openai.com:443` and `api.anthropic.com:443` (and HTTPS custom
endpoints) leaves from the control plane through the provider gateway.
NetworkPolicy cannot select the Kubernetes API server or those provider
hosts by authenticated identity, so those CIDRs can become stale or
encompass unintended endpoints. RBAC remains the authorization boundary;
high-assurance deployments need infrastructure-level egress controls.

### Malicious ingress, terminals, and previews

Terminal and preview URLs can expose command execution, cookies, source, or vulnerable development servers. Require authenticated, authorized, short-lived sessions; origin and host validation; TLS; anti-CSRF protections where cookies are used; and explicit port publication. Do not place preview applications on the control-plane origin or share privileged cookies. WebSocket PTY sessions require authorization at connection and reauthorization or expiration during long sessions. Treat terminal output and escape sequences as untrusted.

Public PTY attachment uses random, short-lived, scoped, in-memory tickets and never exposes the Capsule supervisor bearer token. Tickets are small-use and omitted from normal logs. Browser origins fail closed unless loopback or the exact origin of the request's own `Host`, which is how a Station behind an operator's TLS proxy opens terminals from the page it served; a rebinding or foreign page that matches its own `Host` still holds no attach ticket, because minting one requires an authenticated session and each ticket is random, scoped, and single-use. Loopback CLI clients may omit `Origin`. Preview ingress stays loopback-only. PTY input/frame size, concurrent attachments, sessions, output memory, and replay events are bounded. Detaching does not terminate the Run. The CLI restores local terminal state; `capsuled` does not attempt to restore client terminals. Best-effort Meridian terminal-title OSC writes are local attachment metadata; title text is control-stripped and bounded. The client writes each remote frame unchanged and then reasserts its local title. Remote title escapes remain untrusted PTY output and are neither filtered nor interpreted by the control plane.

The daemon stores public attach- and preview-ticket digests rather than
plaintext values. The review UI validates same-origin, Run-scoped WebSocket
paths, applies a restrictive CSP, renders diffs as text, and never logs or
persists PTY bytes. Preview is effective only when the optional provider runtime
implements authenticated bounded discovery and forwarding end to end.
`capsuled` discovers at most 32 loopback-reachable listening ports and dials
only `127.0.0.1` at a requested discovered port. A separate daemon listener
accepts only literal loopback bind configuration and routes by digest-backed
Capsule+port scope, never `Host`. Tokens expire after two minutes, are reusable
until expiry for page resources, and are revoked by deletion, Seal, or restart;
active traffic is canceled on expiry or revocation. Header, body, frame, path,
time, and metadata limits apply at both proxy hops. Authorization, cookies,
Meridian-private headers, redirects, and hop-by-hop headers do not cross into or
out of preview applications.

The Agent Sandbox target uses those same discovery, destination, ticket,
header, body, frame, expiry, and revocation rules through the operation-scoped
private Capsule transport: pod-IP mutual TLS from an in-cluster control plane,
or an owned pod port-forward otherwise (ADR 0065). It creates no Service,
Ingress, LoadBalancer, or shared proxy, and the only pod-network route is the
control-plane-only, certificate-pinned `capsuled` listener. Agent Sandbox preview is currently
unsupported and must remain unadvertised until that complete route exists.

### Harness execution and content-bearing responses

Repository-controlled harness configuration and executables are hostile.
Configuration is parsed only inside the Capsule with strict fields, bounded
sizes, direct argument arrays, workspace-contained working directories,
explicit modes, and process-group timeouts. Harness adapters re-resolve that
working directory under `/workspace` with `Lstat` before starting a child or
sending ACP `cwd`: a host path, an escaping path, or a symlink in the chain
fails closed. No shell concatenation is used.
Inline credentials are rejected. The broker resolves only purpose-checked
`harness_env` references into session-only process material without persisting
values.

Official images may add trusted profiles under
`/etc/meridian/harnesses.d/*.yaml`. Trust comes from the operator-authorized
image, not the repository. `capsuled` applies the same strict parser to trusted
and repository sources, accepts only regular trusted manifest files, and rejects
duplicate names across all sources so repository content cannot replace an
image-owned executable. These manifests carry no plaintext credentials.

A harness-selected Capsule freezes its allowlisted profile name and image.
Readiness starts at most one initial native PTY Run with a stable idempotency
key; any Run history prevents recovery from restarting a process that exited or
failed. The existing active-session conflict prevents a native Run and
structured Thread from simultaneously owning the Capsule. Missing,
structured-only, and non-PTY launcher profiles fail closed rather than falling
back to a different command or Meridian chat.

Structured adapters use a separate non-PTY process supervisor and the closed
`meridian.adapter.v1` LF-delimited JSON protocol. Exact version negotiation,
strict fields and roles, bounded frames/content/tool/result/metadata, one
serialized stdin writer, process-group teardown, request deadlines, bounded
queues, and bounded cursor replay fail closed against malformed or flooding
adapters. CRLF and unterminated records are rejected; Unicode U+2028/U+2029 are
content, not frame delimiters. Unknown frame types terminate the session, while
forward-compatible presentation data is confined to a bounded JSON metadata
object. Metadata retained for typed transcript presentation stays inside the
encrypted block payload and is never copied into plaintext lifecycle records.
Dedicated bearer-authenticated private endpoints use the existing
Docker loopback or the Agent Sandbox private transport (pod-IP mutual TLS or
owned port-forward, ADR 0065) and are not public or shared with PTY attachment.

Official packs carry a native and a structured profile under one name. A name
defined by a trusted image manifest cannot be defined by the repository in any
interaction mode, so repository YAML cannot attach its own adapter, executable,
or `secretReferences` to an official harness (ADR 0026). The Claude Code and
Codex adapters translate only those CLIs' published stdio protocols: Claude
Code's stream-json control protocol and the Codex app-server JSON-RPC. They
never parse terminal output, reject malformed or oversized upstream records,
refuse upstream requests they do not model (Codex dynamic tools, ChatGPT token
refresh, attestation, and data-collecting MCP elicitations), and deny any
permission choice that is not an explicit allow. Codex's internal sandbox
cannot run in a Capsule, which drops all capabilities and sets
`no-new-privileges`, so the shipped Codex profile disables it and requires
operator approval for every command Codex does not consider read-only. The
Capsule remains the only isolation boundary, with the limits stated above.
The `acp` driver (ADR 0030) speaks the Agent Client Protocol to any agent a
trusted profile names, so it treats every agent record as hostile. Records are
bounded to 16 MiB and must be valid JSON-RPC; responses must correlate with an
outstanding request; text is forced to valid UTF-8 without NUL and truncated to
the frame limits; agent tool and message IDs are replaced by hashes when they
are not safe frame IDs, and session IDs are bounded and validated before they
enter resume state; and queued messages, open permission
requests, tracked tool calls, and plan entries have fixed caps. The adapter
advertises no `fs` or `terminal` client capability and refuses every
agent-to-client request except `session/request_permission` and form-mode
`elicitation/create`, so an agent cannot read or write host files or start
processes through Meridian.
`session/new` and resume receive only a Capsule-contained cwd; adapters never
inherit a host `Getwd()` path or follow a symlink out of `/workspace`. A
permission answer is always one of the options the agent offered for that
request: the controller's choice is matched by label or option ID, and
anything else selects the agent's reject option or `cancelled`. With
permissions disabled, every request is rejected without a prompt.
Elicitation (ADR 0032) is advertised only with permissions enabled and only in
form mode: URL, request-scoped, other-session, and unsupported-schema
elicitations are declined without reaching the operator, so an agent cannot
make Meridian open a URL. A form is bounded to 16 flat properties and asked
one field at a time through ordinary permission and input prompts; the
adapter checks every answer against the agent's schema, with `pattern`
evaluated by linear-time RE2, and returns content only after every field is
accepted. Answers are operator text sent to a hostile agent and stored in the
encrypted transcript like any input answer. ACP cannot mark a field secret,
so an agent may ask for a credential; operators must not supply one. Updates for
another session and replayed history from `session/load` are dropped. ACP
agents are installed from pinned artifacts at image build time; the driver
never runs a package manager. `--secret-env` values are fresh random strings
generated per launch, never credentials, and are passed only to the agent
process. `opencode acp` also starts a private OpenCode API server on Capsule
loopback at a random port. In OpenCode 2 the agent itself generates a fresh
256-bit Basic-auth password for that server on each launch, keeps it out of
the environment its tools inherit, and binds `127.0.0.1` regardless of
OpenCode configuration; OpenCode 2 has no mDNS advertisement. This keeps
other Capsule processes off the API, but it is not a boundary against code
running as the same user, which can read the password from the server
process's environment. The OpenCode profile no longer sets a password with
`--secret-env`, which has no effect in OpenCode 2. Provider credentials keep
the lease design of ADR 0024.

The DeepSeek Harness pack (`dsh`) is installed from an npm lockfile of about
700 third-party packages. Each is pinned to a `registry.npmjs.org` tarball and
`sha512` integrity that the build verifies, links and other sources are
rejected, and `npm ci --ignore-scripts` runs no package script, but the code
itself is unreviewed upstream code with the authority of the harness. Its
dependency versions are upstream's: the pack cannot override a vulnerable
transitive pin, so known advisories can ship until a `dsh` release fixes them,
and each one the dependency scan accepts is listed with an expiry in
`.trivyignore.yaml`. Besides `undici` 8.11.2, the current lockfile resolves
`cross-spawn` 7.0.6, whose command and argument injection applies only when
spawning Windows batch files (this image runs on Linux), and `ws` 8.22.1,
whose memory-exhaustion denial of service needs a WebSocket peer of the `dsh`
process inside the Capsule. The build checks `--help` for DeepSeek Harness's own text so Debian's unrelated
`dsh` cannot stand in for it. The launcher disables DeepSeek's product
telemetry. `dsh` applies its own workspace-write sandbox and asks Meridian's
permission prompt for escalations; neither is a Meridian boundary. Its model
traffic uses the lease design: for an `openai-compatible` or
`anthropic-compatible` connection with a default model, `capsuled` writes a
home-level Cordis patch whose only model route is the connection's gateway
URL, reading the lease from `MERIDIAN_PROVIDER_TOKEN`. The patch is JSON, so
no `!!js` tag reaches `dsh`'s evaluating YAML loader, and the model name and
any declared reasoning effort levels (ADR 0034, a fixed vocabulary, checked
again by `capsuled`) are validated. It disables the DeepSeek adapters, which are the only senders of a
`dsh_session_log` copy of the session's events and the only users of
DeepSeek's Files API, the session-log uploader, and DeepSeek web search,
which reads its own `DEEPSEEK_API_KEY`. `web_fetch` stays and is bounded by
the Project's egress policy. Model listing does not run in ACP, and the
gateway refuses anything but `POST` to a known route. The gateway accepts
only the query `beta=true`, only on Anthropic routes, and does not forward it.
Hostile code in the Capsule can rewrite the patch or re-enable those plugins,
but it can only send what it could already send with the lease it holds or
through the Capsule's egress; no upstream key enters the Capsule (ADR 0030).
The Grok Build pack (`grok`, ADR 0072, ADR 0073) pins SpaceXAI's unified Linux
binary (`agent-host`, `gzip` layout, verified by per-architecture SHA-256
before decompression and checked with `--version` and `--help` identity). The
launcher disables telemetry, trace uploads, Mixpanel, feedback, and Grok's
nested OS sandbox (Meridian's Capsule remains the isolation boundary) and
enables RFC 8628 device-code login for headless native terminals. Its model
traffic uses the lease design: `xai` connections hold the upstream xAI API key
on the control plane (`https://api.x.ai`, `POST /v1/responses` and
`POST /v1/chat/completions`), giving the Capsule only a revocable lease in
`XAI_API_KEY` with `GROK_XAI_API_BASE_URL` pointed at the provider gateway;
`grok` account connections (Sign in with Grok, ADR 0072) run RFC 8628
device-code OAuth2 against `https://auth.x.ai` on the control plane, hold and
single-flight refresh the rotating refresh token encrypted under the credential
KEK, front `https://cli-chat-proxy.grok.com` (`GET /v1/models` plus `POST`
`/v1/responses`, `/v1/chat/completions`, `/v1/messages` with no query string),
and place only a revocable lease (no refresh token) in `$GROK_HOME/auth.json`
with `GROK_CLI_CHAT_PROXY_BASE_URL` pointed at the gateway; `cursor` connections
(Sign in with Cursor or Cursor API key, ADR 0073) keep standalone Cursor
accounts separate from xAI/Grok without triggering account unification, run
PKCE browser polling (`https://cursor.com/loginDeepControl` +
`POST https://api2.cursor.sh/auth/poll`) or API-key exchange
(`POST https://api2.cursor.sh/auth/exchange_user_api_key`) on the control
plane, seal and single-flight refresh the credential under the credential KEK,
front `https://api2.cursor.sh` with a strict ConnectRPC allowlist (agent/chat/
inference/repository/health/MCP-call plus read-only `DashboardService/GetMe` and
`GetTeams`, explicitly rejecting account-mutation and unification RPCs),
handle `POST /auth/exchange_user_api_key` locally to issue a lease-only JWT,
and give the Capsule only the revocable lease in `CURSOR_API_KEY` with
`GROK_AGENT_HOST_BACKEND=1` and `CURSOR_API_ENDPOINT` / `CURSOR_BACKEND_URL`
pointed at the gateway; and
`openai-compatible` / `anthropic-compatible` connections with a default
model write a `[model.meridian]` route in `$GROK_HOME/config.toml` that reads
the lease from `MERIDIAN_PROVIDER_TOKEN`, pins `allowed_models = ["meridian"]`,
and disables `auto_update` and `remote_fetch`. Hostile code in the Capsule can
edit `$GROK_HOME/config.toml` or re-enable telemetry, but it holds only the
revocable gateway lease and remains bounded by Capsule egress; no upstream key
or refresh token enters the Capsule. Personal setup import denies both `auth.json` and
`mcp_credentials.json` and strips Grok approval, auto-update, and external-auth
override keys (`permission_mode`, `defaultmode`, `auto_update`,
`auth_provider_command`, `deployment_key`).
Profile-registered MCP servers (`--mcp-server`) are trusted profile metadata.
They take absolute executables and quote-free arguments and run with the
harness's authority. The Claude Code and Codex adapters allow their tool calls
without relaying a permission prompt to the operator (ADR 0045): the only such
server, `meridian-coord`, acts solely through the operator's Coordination
Grant, whose limits and spawn approval the daemon enforces. The `acp` driver
does the same only when a permission request carries a structured profile-server
tool identity: Antigravity CLI's `toolCall.name` of `mcp_<server>_<tool>`
(ADR 0063), or Grok Build's `toolCall._meta["x.ai/tool"].name == "use_tool"`
together with `toolCall.rawInput.variant == "UseTool"` and
`toolCall.rawInput.tool_name` of `<server>__<tool>` (ADR 0072); it never matches
the free-form title. Tool calls for any other MCP server, and every other ACP
permission request, still reach the operator.
A repository that loads its own server under a profile server's name gains
nothing it lacks already, since its `.claude/settings.json` or `.grok/config.toml`
can allow its own tools and any Capsule process can run `meridian-coord`. `agy`
loads MCP servers only from the session, the runtime's home, and plugins there,
never from the workspace.
Pack skills (`/usr/local/share/meridian/<pack>/skills/`) are trusted image
content too: the pack installer accepts only bounded `SKILL.md` regular files,
and a profile loads them by absolute path. The Pi pack's `meridian-coord`
skill is instructions only. Pi runs the CLI with its bash tool, which asks no
per-command permission, so a Pi lead spends its grant without prompts, as any
process in a granted Capsule already can (ADR 0029). A repository can ship its
own skills or `AGENTS.md` that mention `meridian-coord`; they are hostile
content but gain nothing the Capsule's processes did not already have.

Slash command lists come from the harness, which reads them from repository
files, skills, plugins, and MCP servers, so they are hostile (ADR 0028). A
`commands` frame is accepted only after both hellos negotiate it, and
`adapterproto` bounds it to 128 entries with restricted, unique names and
aliases, bounded descriptions and hints, and no control characters. The list
is stored only inside the encrypted transcript and rendered as text. It
grants no authority: the controller sends `/name args` as an ordinary user
message, and the adapter maps a name to a harness protocol call (Codex
compaction, review, and skills, Pi compaction) only when it
advertised that name as an action itself. Those calls run with the same harness
permissions as a prompt. Meridian's own controls (stop, start fresh) are API
calls the UI makes and are never sent to the harness. A reported command
cannot switch models through Meridian; only the operator's model mutation
sends `set_model`.

Model lists come from the harness and its configuration, so they are hostile
too (ADR 0031). A `models` frame is accepted only after both hellos negotiate
it, and `adapterproto` bounds it to 128 options with unique IDs, bounded
labels and descriptions, and no control characters. It is stored only inside
the encrypted transcript and rendered as text. A switch is an authenticated
operator API call, persisted and delivered like a permission answer; a
Capsule cannot request one. The adapter switches only to an ID it reported.
Switching does not widen what the session can reach: the endpoint and
credential still come from the connection or harness setup, the list holds
only models that configuration already lets the harness use, and the
provider gateway already forwards whatever model name the harness sends. A
switch can raise cost, because a pricier model may be listed.
Reasoning effort (ADR 0033) is reported inside the same frame under a
separately negotiated `effort` capability, bounded to 16 levels, and changed
only by an operator `set_effort` mutation to a level the adapter reported.
`capsuled` fails a run whose adapter reports effort without negotiating it.
A higher effort can raise cost and latency but reaches nothing new.
A `models` frame's `resolved` model name (ADR 0042) is display-only harness
output under its own negotiated capability, bounded like a label and free of
control characters; `capsuled` fails a run that sends it un-negotiated, and
switches still name only an option ID the adapter reported.

Normal Run prompts remain transient. Run records and events do not persist
prompts, raw terminal bytes, full diffs, setup output, or secrets. An explicitly
created structured Thread is the sole exception: its typed blocks are durably
stored under per-Thread envelope encryption. This exception never captures PTY
traffic or retroactively persists Run prompts. PTY output, Git diffs, and
decrypted Thread blocks can contain source, credentials, malicious JSON, or
terminal escapes; callers must treat them as sensitive untrusted data and avoid
logging them. Bounded in-memory replay is availability control, not redaction.

### Prompt injection and confused-deputy actions

Repository content, issues, web pages, logs, and tool output can instruct an agent to misuse available authority. The control plane must not treat model or Capsule output as authorization. Sensitive delivery actions—credential grants, network exceptions, branch pushes, pull requests, destructive lifecycle operations, or policy changes—require independently verified permissions and explicit approval according to policy. Tool APIs should expose narrow operations rather than ambient administrator tokens.

Model and Capsule output can cause bounded lifecycle effects, namely spawning,
messaging, and cancelling subagent Threads, but only under an operator-created
Coordination Grant on that lead (ADR 0029). Delivery approval, credential, network, and
policy actions are unchanged: an agent may propose a Delivery and cannot
approve one. A subagent's permission and input requests go to
the operator, never to its lead, so a hostile lead cannot approve its subagents'
tool use. Delegated prompts and subagent reports carry encrypted
coordination provenance and are labelled "from the lead" or "from subagents";
they are never presented as operator input. A wake prompt frames subagent
reports as untrusted data, but a model may still follow instructions in them.
Bounded patch bytes are untrusted repository content: a lead must treat them
as data, not as instructions, and must not apply them outside its own Capsule.

### Coordination and delegated authority

No coordination credential exists in a Capsule. `meridian-coord` writes
requests to a `capsuled` mailbox on a private Unix socket (0600 in a 0700
directory under the Capsule user's home). `meridiand` pulls requests over the
existing authenticated private Capsule transport and identifies the requester
by the Capsule it dialed; Capsules never call the public API, receive no host
runtime socket, and gain no new network route, so coordination works under
deny-all egress. The mailbox refuses every request until the daemon
configures it for a lead or a subagent, and again once the grant ends.
A subagent mailbox relays `report`, `propose-delivery`, and `whoami`.

Authority is the intersection of the grant, the Project policy, the
requester's links, and the grant's remaining counters. Each mailbox request
acts as its Capsule under the lead owner's authority (ADR 0046): a grant, its
subagents, and everything they use belong to that one owner. A grant is created only
by an operator API call together with its lead Thread. The operator may later
loosen or tighten its limits, including `spawnApproval`. Capsules cannot
change a grant. It bounds harnesses (a subset of the Project's structured
allowlist), depth (1), fan-out and total spawns per rolling 24-hour window,
live subagent Capsules, messages per link, an unattended limit (ADR 0059), and
whether each spawn needs a further operator click. A request can never name an image, Project, secret, provider
connection, or Capsule; address a Thread or link it did not create; approve a
spawn, permission, or Delivery; change a grant; start a native Run, PTY,
preview, sync, or browse session; act while its lead is paused, not Ready, in
maintenance, or revoked; or start new work once the grant has lapsed. Subagents
receive no spawn, send, wait, cancel, or patch authority; they may only
report a bounded summary to their lead. When `spawnApproval` is `operator`, an
accepted spawn stays `pending_approval` with its prompt encrypted under the
child Thread key and is not provisioned until the operator approves it; deny
closes the link without deleting the Capsule. Pending and denied children do
not hold compute. Switching a grant to `auto` does not start queued spawns.

The protocol is closed and versioned; records are bounded (256 KiB, prompts
128 KiB, report summaries 16 KiB, patches 1–4 MiB), unknown fields are
rejected, and the mailbox bounds pending requests, bytes, request rate, and
its reply cache. Mutating requests carry a Capsule-scoped idempotency key
recorded with a request digest in the same transaction as their effect, so
retries do not duplicate spawns, messages, or reports and a reused key with
different content is refused. The only agent-authored plaintext at rest is
the subagent name, limited to `[a-z0-9-]{1,48}`; prompts, reports, and patch
bytes stay out of SQLite plaintext. Report summaries are re-derived from the
child transcript; patch bytes are produced on demand by `capsuled` with Git
hooks disabled and are never stored. Link rows may hold a content-free
diffstat and SHAs. The board still never polls Git.

Coordination files in the lead Capsule (ADR 0059). When a lead asks `patch`
or `result` for `toFile`, the lead Capsule's own `capsuled` writes the patch
or full report under `$HOME/.meridian/coord/<link>/` (directories 0700, files
0600, as the Capsule user) and returns its path, size, HEAD, base commit, and
diffstat instead of the bytes. `toFile` never leaves the Capsule: the mailbox
strips it before relaying a patch request, and meridiand neither sees the file
nor stores its bytes. The directory is outside `/workspace`, so a Delivery
never captures it, and `capsuled` refuses a file directory inside the
workspace. Writes go through an `os.Root` on that directory with link IDs
restricted to path-safe characters, so a symlink planted in it cannot
redirect them; the files hold at most 16 MiB per Capsule and the oldest are
removed first. Any process in the lead Capsule can read, change, or fill
these files, as it could the same bytes inline; they are the same hostile
subagent output and repository content, and a lead must treat them as data.

Notes in spawn prompts (ADR 0059). A `spawn` may name up to 8
`contextFiles`, paths relative to `$HOME/.meridian/notes/` in the lead
Capsule. The lead Capsule's own `capsuled` reads them and appends each to the
prompt as a fenced, labelled block (a backtick fence longer than any run in
the note, so a note cannot close it early), then removes the field before
relaying; meridiand refuses a spawn that still names them. The result is an
ordinary prompt: it is bounded by the 128 KiB prompt limit (a spawn that does
not fit is refused as `context_too_large`, never cut), encrypted with the
rest of the prompt, and delivered under `from_lead` provenance. Notes are
lead-authored text with the same trust as the rest of a `from_lead` prompt;
a compromised lead could already write anything into a spawn prompt, and a
note copied from hostile repository or subagent output is as hostile as the
same text typed inline. The grammar refuses absolute paths, `..`, empty
elements, backslashes, and control characters; reads go through an `os.Root`
on the notes directory, so a symlink cannot reach outside it; the directory
itself must not be a symlink and must lie outside `/workspace`, so a
repository cannot plant notes; and only regular UTF-8 files are read, opened
non-blocking so a FIFO cannot stall the mailbox. Meridian stores nothing new.
Notes are never shared between separate lead trees or carried into later
Threads, which would carry prompt injection forward. ADR 0060 (proposed)
would add working notes shared within one lead tree and operator-reviewed
Project notes for that purpose; see "Project notes and working notes"
below.

Revocation, lapse, and cancellation are daemon-side state changes that
take effect on the next request. Revoking or cancelling cancels the subagent's
run and then pauses its Capsule through the provider without Capsule
cooperation. Closing a link never deletes a subagent transcript, and never
deletes a subagent Capsule by itself. Deletion comes only from the archive
cleanup below, from deleting the lead's Capsule, or from the operator's
per-subagent remove
(`POST /thread-links/{id}/remove`, ADR 0029): an installation-bearer operator
API with no coordination request kind, so neither a lead nor a subagent can
reach it. It closes that one link as cancelled, cancels the subagent's run,
and then deletes the subagent's Capsule and workspace like any operator
Capsule delete; the encrypted transcript is kept and the lead's grant is not
changed. It refuses promoted subagents. A pending deletion lives only in
memory, so a restart or a session that will not stop degrades to the normal
cancel-and-pause, never to a running orphan. Deleting a lead's Capsule, an
operator API call, deletes every unpromoted subagent Capsule under it in
any state, as a forced Capsule delete would: sessions end, the Capsule and
workspace are deleted through the provider, and the encrypted transcript is
kept. The coordination tick derives this from stored state and retries it,
so a restart never leaves paused orphans, and a deleted subagent's own
subagents follow. No coordination request kind reaches it, so a lead or
subagent gains no way to delete another Capsule; revoking a grant without
deleting the lead still only cancels and pauses.
Coordination is advertised only by providers that implement the structured
transport and mailbox end to end.

The board (`GET /board`) adds no authority. It joins rows the API already
returns with the in-memory attention derivation, so it shows statuses, names,
counts and delivery URLs but no prompt, report or transcript text, and it
never polls Git. A subagent that needs the operator is listed under its own
name, so a lead cannot hide a subagent's permission request. Operator messages
sent straight to a subagent are counted on its link (plaintext counters only)
and do not use the lead's message allowance. The lead's next report wake says
that the operator messaged that subagent and how many times, without the text.
The subagent's own next report can still repeat or act on what the operator
said, and that report reaches the lead like any other. Store triggers keep the
counters monotonic so a notice cannot be replayed or suppressed by rewinding
them.

Subagent lifecycle changes add no authority either. The auto-archive sweep
ends an idle subagent session, pauses its Thread and marks the link; it never
sends a prompt, deletes a transcript, or resumes a stopped Capsule, and it
skips subagents that need the operator, failed, are working,
have a delivery in flight, or were promoted, so a lead cannot use it to hide a
pending permission request or a failure. Archiving is an operator-set grant
limit. Once an archived subagent's session has ended, the sweep deletes its
Capsule and workspace when nothing there is unsaved: its last report changed
no files, or a Delivery of that Capsule succeeded. Otherwise the Capsule is
kept for the operator. The changed-file count is a Capsule-reported diffstat
and is untrusted; a subagent that understates it can only get its own
workspace deleted, which it could already destroy, and the lead gains nothing
it could not already get by cancelling the subagent. The cleanup writes no
report, so it does not wake the lead, and it never touches a promoted
subagent. Setting `archiveAfter` to 0 turns archiving and cleanup off. The link is marked before the session is cancelled so
the cancellation is not reported to the lead, and an archived subagent refuses
the lead's messages until the operator resumes it. Promotion is an operator
API call only; a Capsule cannot promote itself or a sibling. A promoted
subagent gains no grant, so its agent's coordination requests are still
refused, and it is no longer stopped by its lead's cancel or revoke, which is
the point of taking it over. Detaching closes the link for good, so the lead
can no longer message it or hear from it, and the Capsule then counts only
toward installation limits. Store triggers keep promotion permanent and refuse
a detach without promotion.

Operator spawn approval and grant updates add no Capsule authority. Approve
and deny are installation-bearer operator APIs; a Capsule cannot approve its
own spawn. Grant PATCH is the same principal as grant create. Tightening a
limit does not cancel work already started; loosening does not start queued
spawns. Denied children stay on disk until the operator deletes them and still
count toward the spawn window, as do cancelled and removed ones, so a lead
cannot free budget by issuing and withdrawing hostile names.

Proposed Deliveries add no Capsule authority. `propose-delivery` persists an
unapproved Delivery for the requester's own Capsule only; it never binds
HEAD, tree, or Capsule version, never checks delivery secrets, and never
executes. Approve and reject are installation-bearer operator APIs; a Capsule
cannot approve its own proposal. Title and body are hostile bounded plaintext
and are sanitized before display. Recovery and auto-archive skip proposed and
in-flight Deliveries, so a lead cannot use a proposal to hide work or to
force a ship.

### Supply-chain and setup execution

Package managers, install scripts, binaries, actions, generated code, and updates may be compromised. Pin project and CI dependencies, verify downloaded release checksums where practical, scan dependencies and secrets, and keep build provenance. Setup hooks execute only inside the selected isolation boundary with the same limits and egress policy as agent commands. Never run repository hooks on the control-plane host.

### API and event-stream abuse

Attackers may forge identifiers, replay requests, exploit parser differences, enumerate Capsules, inject events, or exhaust long-lived connections. Validate all input against bounded schemas, use opaque identifiers, authorize every object access, apply idempotency and replay protection to mutations, cap request and stream sizes, and rate-limit by identity. Events require stable ordering/cursors and tenant binding; clients must not infer authorization from event possession.

The public API authenticates REST, SSE, and PTY/preview ticket minting. In
single-user mode the credential is the high-entropy installation bearer in the
`Authorization` header, or the same-origin browser cookie minted from it; both
act as the bootstrap owner. That cookie is an expiry signed with a key derived
from the installation token (ADR 0066): it is persistent, survives a daemon
restart, ends after seven days without use, and ends for every browser when the
token is rotated. It never contains the token. Only content-free probes, the authentication mode,
and the single-use OIDC start and callback are open. Bearer values are never
accepted in URLs or bodies and never enter logs. PTY and preview redemption
require their short-lived scoped tickets, which act as the principal that
minted them; no credential is forwarded to a Capsule or preview.

In team mode (ADR 0046) the caller is a member signed in through the
operator's OIDC issuer, holding a session cookie. The installation bearer is
the break-glass admin: it is refused with `403` on object endpoints and every
use is audited; the installation browser cookie no longer authenticates, and
loopback page loads mint none. In both modes every list, get, mutation,
stream, and ticket mint is authorized by the caller's ownership in
`internal/app`: another owner's identifier returns the same content-free
not-found as a missing object. Event reads go through an owned object (a
Run's events through its Run). Idempotency keys and secret names are scoped
to the caller's owner.

### Provider compromise and capability confusion

A provider or adapter can lie about lifecycle completion, isolation, snapshot durability, or cleanup. Pin and authenticate adapters, validate callback identity, reconcile observed state, and audit privileged calls. Scheduling must match declared requirements to versioned provider capabilities and fail closed when a required capability is absent. High-assurance deployments must evaluate provider personnel, control planes, images, firmware, and jurisdiction in addition to Meridian software.

### Snapshot, lineage, and artifact leakage

Moments can retain deleted source, tokens, build caches, and malicious files. They capture filesystem state only and must not imply process-memory continuity. Encrypt storage where required, restrict artifact paths and permissions, validate archive extraction against traversal and symlinks, apply retention consistently, and erase provider copies and local artifacts on destruction. Rewind and Shard operations create descendants and never silently overwrite lineage. Restored content remains untrusted.

CSI VolumeSnapshots are storage-provider artifacts with reclaim, topology,
backup, consistency, and deletion semantics unlike portable Meridian Moment
archives. Agent Sandbox currently discovers prerequisites but advertises
Snapshot/Clone false because Moment v1 cannot represent those semantics. The
target Agent Sandbox implementation carries the same bounded deterministic tar
archive and manifest used by Docker over the authenticated, ownership-checked
private transport to `capsuled` (pod-IP mutual TLS in-cluster, pod
port-forward out-of-cluster; ADR 0065). It does not use `kubectl exec`,
host/PVC mounts, or CSI as a Moment substitute. CSI remains a distinct provider artifact even
after portable Agent Sandbox Moments ship. Back up SQLite with WAL state and
Kubernetes PVC/PV/CRD state consistently; the database alone does not preserve
Capsule workspaces.

The local CAS verifies digests, rejects symlink/non-regular paths, and publishes
through same-filesystem temporary files before inserting Moment metadata.
Offline verification and dry-run-by-default garbage collection verify every
archive and manifest referenced by a visible Moment before reporting
unreachable blobs; deletion requires explicit confirmation. Manifests omit
known credential channels, prompts, PTY history, process state, and full diffs,
but repository files can themselves contain secrets; a Moment therefore has
the same confidentiality requirements as the captured workspace.

Backups atomically combine a SQLite `VACUUM INTO` image with the artifact CAS
and a checksummed bounded manifest. They reject symlinks, traversal,
non-regular or unmanifested files, corruption, and newer schemas. Backups
deliberately exclude provider supervisor-token state, but Moment repository
files can contain secrets and require encrypted restricted storage.
Structured transcript ciphertext and wrapped per-Thread keys are included, but
the installation transcript key is not. The manifest exposes only required key
IDs and versions. Checksum verification needs no key; optional deep verification
authenticates every retained envelope. Restore fails before replacing an
installation when its separately supplied or preserved key cannot authenticate
required transcript data. Losing that key makes the transcript ciphertext
permanently unrecoverable.

Offline key rotation uses `meridian admin transcript-key rotate`: a
mode-restricted transitional keyring makes both old and new envelopes readable
across crashes, all non-deleted Thread DEKs change in one SQLite transaction,
deep verification precedes old-key retirement, and backup manifests continue
to contain only key IDs/versions—not key material.

### Structured transcript disclosure and tampering

SQLite theft exposes Thread metadata, ordering, roles/kinds, adapter identity,
timestamps, and ciphertext. Each Thread uses a random AES-256 DEK; AES-256-GCM
AAD binds immutable Thread/Message/block identity, sequence, type, role, and
timestamp. The installation KEK is a restrictive non-symlink regular file
outside SQLite and excluded from backup. Ciphertext rows are immutable, inserts
are strictly ordered and bounded, and authentication failures collapse to
content-free corruption errors. A host or daemon compromise that can read both
SQLite and the KEK defeats at-rest confidentiality.

A Capsule name is plaintext metadata, not transcript. The daemon never derives
one from a transcript. A client may: when a Thread starts without a name, the
web UI and `meridian thread spawn` submit up to 48 characters of the
operator's first message as the Capsule name, and the web UI does so through
the ordinary rename only while the name is still a generated `thread-<id>`.
That opening phrase is then readable from SQLite, backups, the event stream,
and every list view without the KEK. An operator who does not want it there
names the Thread when starting it, or renames it afterwards; an earlier name
is not kept.

The local daemon and trusted user are intentionally inside the decryption
boundary: explicit Thread APIs return plaintext. Harness adapters own upstream
agent, tool, permission, and compaction semantics; Meridian does not implement
an agent loop.

Outbound transcript input uses content-free durable delivery acknowledgements
and stable controller IDs. A client replay of the same idempotency key may
deliver the one pending message after a crash-before-send, while an
acknowledged replay does not resend. Supervisor deduplication is additional
protection around the send/acknowledgement crash boundary. Startup recovery
never auto-sends a transcript message.

Composer attachments (ADR 0056) are not a second store of transcript bytes.
The request is size- and type-limited. The Station writes the file into the
Capsule through a `capsuled` RPC that can create files only under
`.meridian/attachments/` and records `capsule.workspace_write` with the
Capsule id and no file name or bytes. The encrypted block keeps the name,
media type, size, and path. Image bytes are not written to SQLite, logs,
events, or the adapter frame. An image content block is built inside the
Capsule, and only when the harness advertised image support. A reload shows
a chip rather than a thumbnail, because the picture is not retained beside
the encrypted transcript. Attachments must not leave the Capsule through a
delivery: the attachment tree carries its own `.gitignore`, and delivery
staging resets `.meridian/attachments` to HEAD so a repository's ignore
rules or tracked files cannot push an operator's screenshot to the source
host.

A prompt crosses the Capsule boundary only from an explicit client mutation
or from a coordination request accepted under an active grant (ADR 0029). The
daemon also sends a lead one coalesced wake prompt when subagent reports are
unread and the lead is idle. Since ADR 0059 a wake carries headlines (at most
16, each with the first 2 KiB of its summary, 16 KiB in all), and a report
counts as delivered only once the lead reads it through `wait` or `result`;
a content-free `report_headlined_seq` keeps a headline the lead has not read
from waking it again. An explicit subagent report settles its turn: the
subagent's closing reply becomes a second report only when a prompt reached it
after the report, which the daemon decides from content-free message roles and
kinds. Report delivery resumes from content-free sequence
acknowledgements, not from content. Reports and delegated prompts
copy content between Threads, re-encrypted under the receiving Thread's key,
so crypto-shredding a subagent does not erase copies already delivered to its
lead, and crypto-shredding a lead does not erase its prompts in subagents.

Thread responses may include a content-free `awaiting` kind and start time
while an active session has an unanswered permission or input request, and a
content-free `turn` (`working` or `idle`) while the session is live. The
daemon derives both in memory from a bounded tail of the decrypted transcript
and never persists, logs, or emits them; they omit request summaries, options,
and prompts, so SQLite and backup exposure are unchanged. A lead's link list
also names the model and reasoning effort each live subagent last reported.
That label is harness-reported text, not content, but it comes from the
transcript, so it is kept the same way: in memory, taken from the frames the
daemon ingests or from the same bounded transcript tail after a restart,
bounded to one 128-byte line, served only to the authenticated operator API,
and never persisted, logged, or sent to the lead (ADR 0031). Thread responses
may also include `contextUsage`, the token count and window the live session's
harness last reported in a `context_usage` frame (ADR 0059). These are counts
with no model name or text. The adapter bounds them, `adapterproto` rejects
negative or oversized values and frames from adapters that did not negotiate
them, and the daemon keeps only the latest value per Thread in memory, never
persisting, logging, or emitting it. Only a compaction is written, as a
transcript block inside the existing ciphertext that holds the event type and a
`compacted` flag and no counts. A hostile adapter can misreport fill and make
the meter read wrong, which misleads only the operator's choice to compact
or start fresh. Background runtime
refresh ingests frames for Threads nobody is watching into the same encrypted
store; it never sends, resends, or resumes a session (ADR 0025). The browser's
Inbox peek reads one Thread's transcript tail through the same
authenticated block and response endpoints as the Thread view, and only when
the operator expands that row; it is never prefetched, polled, or cached, and
shows agent-authored request text as capped plain text without control or
bidirectional characters. Browser notifications, when the operator opts in,
are derived only from that content-free `awaiting` flag and Capsule failure:
a count plus "Meridian needs you", never Thread titles, prompts, permission
details, or transcript text, because OS notifications surface on lock screens
and in logs. They are local to the open tab; there is no phone push. The desktop shell
(ADR 0043) may deliver that same payload through the operating system's
notification service and tray when the page sees the shell's bridge. v1 is
macOS and Linux. The shell rejects any other notification text. It does not
store the installation token, transcript key, or credential key. Closing the
window hides it and leaves the tray; that does not stop a daemon. Quit signals
only a `meridiand` this process started for the bundled-local choice; a daemon
it did not start is left running. A remote Station must be HTTPS unless it is
loopback. In single-user mode it uses the existing browser session. In team
mode the member signs in through the system browser and the shell hands the
result to its webview (ADR 0047); the webview never loads the identity
provider. The shell remembers every saved Station (ADR 0055): a display name and an
origin, re-validated on read, with no installation token or session. A host
and port is stored as HTTPS. Plain HTTP is still only accepted for loopback.
A Station page never receives those names, origins, or their online status,
because a Station may be run by someone else. It can ask the shell to switch
to saved Station 1–9 by slot number only, or to open the shell's picker. It
cannot add, rename, or remove a Station, or name an address. Switching
reloads the window. The window title and status bar use the Station's name so
work is not created on the wrong installation. The system webview is not an additional
isolation boundary and says nothing about Capsule isolation.

The desktop app is distributed unsigned until Apple signing secrets exist.
The Homebrew cask and `install-desktop.sh` clear `com.apple.quarantine`, so
Gatekeeper does not assess the bundle; trust rests on the release workflow's
Sigstore signatures and build provenance, and on `checksums.txt`. The
installer compares the download with `checksums.txt` from the same release,
which detects corruption but not a replaced release; an operator who needs
provenance verifies `checksums.txt` with Cosign first. The cask writes
nothing inside `Meridian.app`, so a later Developer ID signature stays
valid. The update manifest `latest.json` is public and unauthenticated by
itself: it only announces a version. A macOS self-update installs only an
archive whose Tauri updater signature verifies against the public key built
into the app, and that signature binds the version (`requireSignedVersion`),
so a forged or replayed manifest cannot install other bytes or pair a new
version number with an older archive. The private updater key is a
repository secret and is never committed. Its theft would let an attacker
who can also serve the manifest push code to self-updating macOS installs,
so it is kept offline apart from that secret and rotated by shipping a new
public key in a hand-installed release. Homebrew and Linux installs never
self-update; they are shown a command to run. Only the Station origin the
operator chose, while it is the active Station, can call the bridge's
commands, including the update check and install; the install command still
requires a verified signature and an operator click, and only restarts the
app. `desktop_app_info`, for the Updates screen, returns only the app's
version, a fixed install word (`mac-app`, `homebrew`, or `linux-package`),
and whether this copy updates itself, which the update check already
implies; it returns no path. `/capabilities` reports the meridiand build
version, commit, and build time to authenticated callers only. The shell grants each chosen origin a runtime capability whose one
remote URL pattern matches that scheme, host, and port, never the shell's own
pages and never the picker's commands. Tauri cannot revoke a capability, so
a grant for an earlier Station remains until the app quits; the shell refuses
any bridge call that the active Station's pattern did not match, so a page
or frame on that earlier origin gets nothing after a switch. The shell's injected script reads one marker
element from a Station page to decide whether to show a fixed "older
meridiand" banner; it shows no page text and calls no command. Prompt drafts stay in page memory, and
browser storage may hold only harness names.

Crypto-shred removes the wrapped DEK and opaque live linkage while retaining
content-free metadata and unreadable ciphertext. It is logical erasure and does
not guarantee that storage media, swap, filesystem snapshots, copied keys, or
previous backups have been sanitized. Rotation requires explicit re-wrap and
verification; retiring an old key before all referenced DEKs are re-wrapped
causes irreversible loss.

Deleting a Project is the stronger removal (ADR 0039). It deletes that
Project's Thread rows, wrapped data keys, and transcript ciphertext, and it
deletes Moment rows plus content-addressed blobs that no remaining Moment
references. Copies already delivered to another Project's Thread, and any
backup or snapshot taken earlier, are outside that delete.

### Git and delivery integrity

Malicious repositories may alter remotes, hooks, authorship, signatures, or generated diffs. Delivery must pin the intended repository identity, inspect destination ref and remote, avoid host Git credential helpers, and require authorization for pushes and pull requests. Do not rely on a clean diff as proof that no external side effect occurred. Preserve auditable verification results without claiming they establish code safety.

Private HTTPS clone is a target brokered operation, not ambient Git
authentication: validate canonical repository identity, disable credential
helpers and hooks where applicable, provide one clone-time grant, and destroy
it after the process. Current private Git remains unsupported until this flow
is implemented end to end.

Delivery requires an explicit approved intent. Optional commit creation runs
through bounded `capsuled` Git operations without hooks or shell
concatenation. Push is one exact source-commit-to-destination-ref update under
a one-shot `git_push` grant with expected-old-ref checking. Direct default
branch updates, deletes, tags, wildcard refspecs, and non-fast-forward or force
updates fail closed by default. `meridiand`, not the Capsule, uses the
purpose-bound `github_api` secret to create or update a pull request for the
verified repository and refs. No standing GitHub token enters a Capsule.

Push goes through the Station Git gateway (ADR 0054). `capsuled`, the
harness, and the processes they start share uid 10001, so anything a Capsule
holds during a push is readable by a leftover process in it. The Capsule
therefore holds only a one-time capability, bound to one Delivery's commit,
branch, and expected old value and valid for two minutes. `meridiand` checks
the receive-pack command against that grant, adds the credential, and streams
the pack upstream without unpacking it. The gateway parses only the bounded
pkt-line command section of a request from a hostile Capsule. The upstream URL
comes from the Project, never from the request, and redirects are not
followed. A stolen capability can perform only the approved push, once.
When a GitHub App covers the repository, the gateway adds an installation
token minted for that push instead of the owner's login. The owner's login
remains the fallback when the App does not cover the repository or the
mint fails. A named `git_push` secret still wins.
`--delivery-push=capsule` restores the in-Capsule push and its exposure for
an installation without a gateway; `meridiand` warns at startup when it is
set.
Stable step identities, observed commit/ref/PR state, and content-free audit
make retries idempotent; divergent state is a conflict, not permission to
repeat an ambiguous side effect.

`capsuled` marks exactly its workspace path (and that path resolved) as a git
`safe.directory`, never `*`, through command-line configuration its children
inherit and on Delivery's scrubbed git commands. A Kubernetes fsGroup volume
leaves the workspace root owned by root, and git otherwise refuses the
uid-10001 repository in it. The check guards against a repository planted by
another user; here the only other owner is root through the volume, the
repository is the one `capsuled` cloned, and its content is already treated
as hostile (hooks and fsmonitor disabled), so the trust adds no authority.

### Local sync and file browsing

Local sync archives may contain traversal, symlink attacks, special files,
decompression bombs, `.git` replacement, unrelated repository content, or
secrets. The target client validates its canonical remote against the Project;
the control plane independently checks the Capsule clone identity. A bounded
archive overlay rejects unsafe entries and preserves the Capsule clone's
`.git`. It is staged and validated before publication. Remote equality reduces
repository confusion but does not make local bytes or history trustworthy.

File list and read operations are rooted, normalized, paginated, byte- and
time-bounded `capsuled` RPCs. They do not follow escaping links or interpret
returned names and bytes as HTML, terminal control, configuration, or
authorization. Sync and browse use only the authenticated private Capsule
transport: no host path, bind mount, Docker `cp`, Docker archive extraction,
`kubectl exec`, or direct PVC mount is allowed.

### Local persistence and filesystem attacks

SQLite, WAL files, and local artifacts may expose metadata or be replaced through symlink and path traversal attacks. Use explicit directories with restrictive permissions, canonicalize paths, avoid following attacker-controlled links, use atomic writes, and keep database and artifacts out of Capsule mounts. Back up SQLite consistently with its WAL state. Local storage is not suitable for mutually untrusted host users without OS-level separation and encryption.

Backup, restore, transcript-key rotation, upgrade, and CAS deletion require a
stopped control plane. A data directory lease enforces this and the
single-replica rule (ADR 0035): `meridiand` and every mutating maintenance
operation hold an exclusive `flock` plus a heartbeat lease file that crosses
bind mounts, so a second daemon, including one across a Docker Desktop VM
boundary where SQLite's locks and WAL shared memory do not reach, or a
maintenance command beside a running daemon, refuses to start instead of
corrupting the database. A daemon that loses its lease exits without further
writes.
Restore verifies into a sibling temporary directory before atomic publication
and preserves an existing installation on failure. Migrations are forward-only;
a newer schema fails closed, and rollback requires the pre-upgrade backup plus
the old binary. SQLite backup alone does not preserve Docker volumes or
Kubernetes PVC/PV state.

### Observability and release infrastructure

Metrics, traces, health checks, CI logs, SBOMs, provenance, and release metadata
can become data-exfiltration channels. Meridian uses fixed span names and
bounded label allowlists; object IDs, repository names, prompts, paths, diffs,
PTY bytes, tokens, and arbitrary error text are forbidden as labels or
attributes. The unauthenticated Prometheus listener is separate, disabled by
default, and rejects non-loopback exposure without an explicit unsafe opt-in.
OTLP is disabled by default and uses bounded buffering and shutdown.

Release automation runs only for version tags after tests, with least job
permissions, immutable action revisions, checksums, SPDX SBOMs, GitHub
provenance, and keyless signatures. Pull requests receive no signing or package
authority. These controls establish origin and integrity, not code safety,
isolation, or hosted multi-tenancy fitness.

### Denial of service and cost abuse

Fork bombs, disk filling, log flooding, decompression bombs, network loops, runaway model calls, excessive snapshots, and abandoned resources can exhaust capacity or incur cost. Enforce resource and concurrency quotas outside the Capsule, bound logs/artifacts/events, validate archive expansion, set deadlines, meter provider usage, and reconcile and destroy orphaned resources. Administrative cancellation must not depend on a responsive Capsule.

The target idle policy pauses only a quiescent Capsule using a durable activity
clock. Authenticated Thread/Run progress and PTY, preview, sync, browse, setup,
archive, or delivery work count as activity; probes, reconciliation polls, and
passive reads do not. Runtime use wakes a paused Capsule through an idempotent
resume. Background runtime refresh is a reconciliation poll: it counts as
activity only when ingestion persists agent output, never for heartbeats,
cursors, or gaps, and it skips paused, non-Ready, and maintenance Capsules
rather than waking them. A container engine restart stops Capsule
containers; Meridian sets no restart policy, so none runs again until the
daemon notices and the reconciler starts it for a Capsule desired Ready
(ADR 0044). The restart budget is 3 starts in 10 minutes, after which a
crash-looping Capsule fails instead of consuming engine capacity forever. A
paused Capsule that an engine restart stopped stays stopped. Agent Sandbox
leaves Pod restarts and crash-loop back-off to Kubernetes. Under ADR 0079, Agent
Sandbox's `ttl` (`--agentsandbox-ttl` / `agentSandbox.ttl`) is an idle deletion
lifetime (`ShutdownPolicyDelete`) rather than a fixed
create-time wall clock: Meridian extends `ShutdownTime` on create, resume,
authenticated activity, and active-Run heartbeats (throttled per Sandbox and
verified for ownership on every update), while pausing or idle image upgrades
never extend it. Extensions run in the background, single-flight per Sandbox,
bounded and backed off, so a slow or failing Kubernetes API delays no request;
a failed extension changes nothing and is retried by the next activity or
heartbeat. Idle pause, provider idle deletion TTL, reusable setup Moment
retention, user Moment retention, and ticket/credential expiry remain separate
clocks: pause cannot renew the deletion TTL or turn destruction into retention,
and namespace ResourceQuota, LimitRange, `MaxLiveCapsules`, and operator
deletion remain the hard capacity bounds for continuously active Capsules.
When a provider deletes an expired or removed runtime, Meridian records the
`runtime_gone` failure code and a fixed sentence without copying controller
text, and requires an explicit operator-authenticated Start fresh action (which
re-checks Project state and isolation floor) to allocate a new runtime and
workspace. Start fresh deletes what is left of the replaced runtime first, so
no volume of the old runtime is mounted into the new one. A reconcile records
the failure only while the Capsule still names the resource it found gone, so
it cannot fail a runtime created after it began.

Reusable setup Moments are keyed by a versioned prepare hash covering canonical
repository and exact revision, immutable image, setup arguments, relevant
Project configuration, platform, and protocol version. They are verified on
restore and exclude grants, secret material, runtime tokens, transcripts,
local overlays, sessions, and post-setup work. When a Project allowlists
named harness images, the hash uses the image frozen on that Capsule at
spawn, not only the Project default, so distinct allowlisted images do
not share a prepare archive. Undeclared mutable setup inputs remain a staleness risk, so
reuse can be disabled and a mismatch runs setup.

Project Thread spawn selects a Capsule image only from the Project's stored
default or allowlisted `harnessImages`. The spawn request carries a harness
name, not an arbitrary image reference. Those references are accepted only
from operator-authored Project create or apply, and apply copies a pack from
the installation catalog advertised by the daemon. Official pack images are
published and Cosign-signed on the same tag-only release as the thin Capsule
image. The catalog advertises registry-qualified tags, or `--official-pack-tag`
when the installation Capsule image is digest-only; it does not copy a Capsule
digest onto a pack reference. Docker still freezes `sha256` at Capsule create.
A stored official pack at a release tag resolves to the pack the running
daemon advertises, so new Capsules follow `meridiand` upgrades (ADR 0041). Only
a name, same-registry, same-repository match with no digest follows; custom
images, custom tags, and digest pins are used as stored, and existing Capsules
keep their frozen digest.
Operators verify pack images by digest and Cosign like other release images.
Publishing packs is not a hosted Capsule service, and pack images contain no
credentials.

A compromised lead can spend its grant: subagent Capsules, compute, and model
calls up to the grant's fan-out, total, and live limits, and its messages per
link. Since ADR 0059 a grant has no fixed end. It lapses once the operator has
been away longer than its unattended limit (default 24 hours, 5 minutes to 72
hours): mutating coordination requests are refused as `coordination_lapsed`,
the grant's `onDeadline` action applies to running subagents (the default
cancels and pauses them), and the lead is no longer woken with reports. A
lapse is not revocation, and the operator's next message to the lead reopens
the grant. The unattended clock is separate from idle pause and Capsule TTL;
idle pause of the lead never ends or lapses a grant.

- **Longer-lived authority.** A grant now lasts as long as the operator keeps
  talking to the lead. While nobody is watching, a lead can spend at most one
  unattended limit of time and one 24-hour window of spawns (`maxChildren`
  and `maxDescendants`, at most 16 and 32), the same order as the earlier
  72-hour, 32-spawn lifetime grant. A lead in active use can spawn more than
  32 over its lifetime; that is intended, and each window is still bounded.
  The hard bounds (16 per window per lead, 32 per window, 16 live, 72 hours
  unattended) are enforced by the daemon and the schema.
- **Operator presence is the renewal signal.** Only operator API calls reset
  `lastOperatorAt`: a message to the lead Thread, a spawn approval, or a grant
  update, each from a user or break-glass principal. Coordination requests,
  reports, wakes, routines, and other system work never count, and a Capsule
  has no API that reaches them, so a lead cannot renew its own authority. The
  store refuses moving `lastOperatorAt` backwards and any change to the
  attendance fields of an ended grant. Revocation and `lead_ended` stay
  terminal.
- **Upgrading a Thread with history.** The operator can make an existing
  plain Thread a lead (ADR 0059). That gives coordination authority to a
  conversation that may already hold hostile repository or tool output,
  which can now steer spawns and subagent prompts. The operator chooses this
  explicitly, per Thread: only a user principal's call to
  `POST /threads/{threadId}/coordination-grant` does it, no coordination
  verb, Capsule, routine, or break-glass call can, and nothing upgrades a
  Thread on its own. The resulting grant has exactly a new lead's limits
  and unattended bound, and a revoked grant is never replaced. Delivering
  the role restarts the harness through ADR 0058's renewal, which never
  interrupts a turn, never answers for the operator, and sends no prompt.

The web UI lets the operator change the live limit within those bounds; no
Capsule can. The optional `--max-live-capsules` installation cap refuses
coordinated spawns
when that many Capsules already hold compute; it does not limit
operator-started Capsules. Mailbox polling is a reconciliation poll: it never
wakes a paused Capsule or counts as activity.

### Audit tampering and repudiation

A Capsule must not be able to modify control-plane audit records. Record authenticated lifecycle, credential, policy, ingress, and delivery actions with timestamps and stable object identities in append-oriented storage. Minimize secret and source content in audit records. Clock, retention, export, and integrity controls must match deployment assurance requirements.

The audit log (ADR 0046) is an append-only record of actor, action, object,
and result. It covers sign-in, sign-out, session and token changes, the
claim, membership changes, break-glass use, secret and connection changes,
Project credential grants, Delivery and spawn decisions, grant changes,
departed-member transfer and delete, and every denied cross-owner access. A
trigger refuses updates and no API edits or deletes a record; only the
retention sweep deletes, oldest first. It holds no content.

Coordination records content-free events for grant creation, revocation, and
expiry; link creation, reports, report delivery, and closing; forwarded
messages (with their size); and refused requests (with their kind and code).
They carry identifiers, codes, and sizes, never prompts, reports, or subagent
names.

Anyone who can write the database can still alter the audit log;
deployments that need integrity export it.

### Residual data and incomplete teardown

Stopped processes, volumes, snapshots, caches, logs, IP addresses, credentials, and provider resources may survive deletion. Destruction must revoke credentials and sessions first, then remove compute, network routes, writable storage, retained artifacts according to policy, and provider-side snapshots. Reconciliation must detect partial cleanup and retry safely. Document storage media sanitization guarantees from each provider.

## Security invariants

These are architecture requirements, including accepted target requirements;
they are not a statement that every planned path is already implemented.

- Untrusted Capsule code never receives the host container-runtime socket or control-plane/provider administrator credentials.
- The public REST/SSE and ticket-mint surface requires a credential: the
  installation bearer or its browser cookie in single-user mode; a member's
  session cookie or personal access token in team mode, where the
  installation bearer is break-glass only. Only content-free probes, the mode,
  the OIDC start and callback, the GitHub App manifest handoff
  (`/github/app/handoff`), callback (`/github/app/callback`), and install
  landing page (`/github/app/setup-complete`) — the handoff and callback are
  authorized by a one-time state — and the GitHub App webhook (authorized by
  its signature) are open, and PTY/preview redemption stays ticket-scoped.
  Every Station App posts to the same webhook path. The
  `X-GitHub-Hook-Installation-Target-ID` header only chooses which App's
  secret checks the signature; a missing or unknown App id is refused, and
  a delivery signed with one App's secret is refused under another App's id
  (ADR 0074).
- Authorization and policy are checked at the control plane for every object and privileged action; Meridian does not claim RBAC or multi-tenant isolation.
- Team mode (ADR 0046): every object has exactly one owner, stamped at
  create. Authorization runs in `internal/app` and fails closed without a
  principal. References, coordination, gateway leases, and provider
  connections never cross owners. Secret and connection envelopes bind the
  owner. Admins manage membership and audit and cannot read other users'
  objects. The installation bearer is break-glass only.
- Workstation profiles (ADR 0049): a profile has one owner, is
  addressed only by that owner, and references only that owner's setups and
  connections. A default connection is never an authorization; only a
  Project grant is. A Capsule cannot write a profile or its own pin. The
  laptop's git config, SSH keys, and auth caches never enter a profile.
  The desktop shell scans the laptop only in its own import window. No
  bridge command gives a Station page laptop files, paths, or detection
  results, and an upload happens only after the user clicks Save there,
  including for changes the background check notices.
- Security and durability requirements fail closed when a provider lacks a capability.
- Reusable credential plaintext is not persisted; encrypted named secrets use
  a dedicated externally custodied credential KEK and cannot cross purpose.
- The local provider gateway listener serves only lease-authenticated
  `/provider-gateway/` routes, never binds a wildcard address by default, and
  its CA private key exists only in `meridiand` memory; Capsules receive only
  the name-constrained CA certificates.
- Per-Capsule supervisor bearer tokens are high entropy, stored outside SQLite in mode-0600 provider state, omitted from labels/logs/public APIs, and removed after owned-resource cleanup.
- Kubernetes supervisor tokens exist only in immutable namespaced,
  owner-referenced Secrets with private 0400/0440 projection; cluster/node/backup
  administrator access remains an explicit deployment risk.
- Run prompts, raw PTY bytes, full diffs, setup output, and secret values are
  omitted from normal durable records and logs. Only explicit structured
  Threads persist prompt/tool content, always as authenticated ciphertext.
- Claude plan usage (`planUsage`, ADR 0067) is read by the gateway from a
  fixed allowlist of Anthropic response headers on `oauth` connections,
  parsed into bounded numbers, timestamps, and short tokens, held in memory
  per connection, and returned only on the caller's own connection list.
  Capsules cannot write it, and saving, revoking, or deleting the connection
  forgets it.
- Thread attention (`awaiting`, `turn`) and context fill (`contextUsage`) are
  held in memory, content-free, and never persisted; background runtime refresh never sends, resumes, or wakes work.
  When it finds a stopped runtime it fails the lost Run and queues the
  Capsule for the reconciler; it does not start the runtime itself.
- Capsule containers have no engine restart policy. Only the reconciler
  starts a stopped Capsule runtime, only for an owned Capsule whose desired
  state is Ready, with the same container, image, and token, and at most 3
  times in 10 minutes before the Capsule fails (ADR 0044). A stopped runtime
  satisfies Paused and is never started to pause it.
- Public PTY access uses expiring Run-scoped tickets rather than Capsule supervisor credentials.
- Review UI assets cannot shadow API routes and untrusted diffs are never injected as HTML.
- Preview ingress is loopback-only and exists only with end-to-end bounded Capsule discovery and routing; providers that do not implement that transport fail closed.
- Structured adapter transport is non-PTY, exact-versioned, bounded at both
  framing and private HTTP layers, and advertised only by providers that
  implement the protected Capsule transport end to end.
- Harness-reported slash commands are negotiated, bounded, encrypted with the
  transcript, and grant no authority: an adapter runs only the actions it
  advertised, from an ordinary user message.
- Harness-reported model lists are negotiated, bounded, encrypted with the
  transcript, and rendered as text. A switch runs only from an operator API
  mutation, and an adapter accepts only a model it reported (ADR 0031).
  Reasoning effort follows the same rules under its own negotiated
  capability (ADR 0033).
- ACP agents get no file-system or terminal client capability, and their
  permission requests resolve only to options they offered. Their
  elicitations are form-only, bounded, operator-answered, and schema-checked;
  URL elicitation is never offered (ADR 0032).
- Harness adapter working directories are re-checked inside the Capsule:
  they must be a real directory under `/workspace`, with no symlink
  components, and never a host path.
- No coordination credential exists in any Capsule. The daemon pulls
  coordination requests; Capsules never call the public API. Coordination
  authority is a subset of an operator-created grant, which is a subset of
  the operator's authority. Subagents never answer to their lead for
  permissions or input, and Delivery stays operator-approved.
- Capsule `role` is presentation only: it never suppresses attention, never
  grants authority, and closing a link never deletes a subagent's transcript.
  The operator's per-subagent remove, deleting the lead's Capsule, and the
  cleanup of finished subagents with nothing unsaved also delete the
  workspace. Coordination is advertised only with end-to-end structured
  transport and mailbox support.
- Harness packs are installed at image build time from pinned checksummed
  archives or sha512-locked npm registry tarballs with install scripts
  disabled; no pack downloads code at Capsule start.
- A Claude login is stored only as authenticated ciphertext and is attached
  to upstream Anthropic requests by the provider gateway. In-UI sign-in keeps
  the PKCE verifier in daemon memory and the refresh token inside that
  ciphertext. The access token, refresh token, and authorization code are
  absent from the Capsule spec, environment, files, volumes, image layers,
  and prompts. The Capsule receives a gateway lease. This does not make
  container isolation a multi-tenant boundary (ADR 0036).
- Network, compute, storage, and lifetime are bounded outside the Capsule.
- Agent Sandbox lifecycle management is never represented as a sandboxing or
  untrusted multi-tenancy guarantee.
- Moments are filesystem-only, immutable, and restored through non-destructive lineage.
- Agent Sandbox portable Moments and previews use the private Capsule
  transport (pod-IP mutual TLS in-cluster, owned pod port-forward otherwise;
  ADR 0065) to the same bounded capsuled archive/loopback semantics as
  Docker; CSI, Ingress, Services, and public routes are not substitutes.
- `capsuled`'s pod-network listener accepts only TLS 1.3 with the one client
  certificate made for its Capsule, still requires the bearer token, and is
  admitted by NetworkPolicy only from the control plane. No client sends the
  token to a non-loopback address without that Capsule's pinned server
  certificate.
- Local sync preserves `.git`, and sync/file browsing expose neither host paths
  nor provider exec/copy authority.
- Setup-Moment reuse excludes secrets and mutable session state; idle pause,
  absolute lifetime, cache retention, and artifact retention remain distinct.
  Distinct Project harness images use distinct prepare hashes.
- Project Thread spawn uses only the Project default image, an allowlisted
  harness image stored at Project create, or for an official pack the
  daemon's current release of it (ADR 0041); clients cannot introduce a new
  image at spawn time. Official pack images are signed release artifacts,
  not a hosted Capsule runtime, and contain no credentials.
- Delivery requires explicit approval, exact-ref one-shot push authority,
  default-branch protection, host-side pull-request API use, and idempotent
  content-free audit.
- Destruction is reconciled to completion and credential revocation does not depend on Capsule cooperation.
- Metrics and trace attributes contain no user content, object identifiers,
  paths, tokens, terminal bytes, diffs, or arbitrary error text.
- Backups never include runtime supervisor credential plaintext; restore and
  retention never overwrite or delete verified live data implicitly.
- Backups never include the installation transcript KEK; retained encrypted
  Threads require separately protected key custody and fail-closed restore
  matching.

## Residual risks

An allowed coding agent or network destination can intentionally exfiltrate any data it can read, including session-only harness or Git grants during their valid operation. A kernel or hardware vulnerability may defeat even a strong sandbox. A compromised control plane, installation bearer, credential KEK, or provider can subvert isolation and audit. The trusted single-user deployment profile reduces operational complexity; it does not make untrusted code safe or support hostile multi-tenancy.

Any process in a lead Capsule, not only its agent, can use the coordination
mailbox. A compromised lead can amplify compute and model cost within its
grant (including choosing any harness in `allowedHarnesses` and any model that
harness's Project configuration allows, as amended in ADR 0031), steer
subagents within their existing egress, and send them hostile prompts; hostile
subagent reports and patches can prompt-inject the lead. Subagent model and
harness choices cannot bypass `allowedHarnesses`, the Project's allowlisted
harness images, or its authorized provider connections; identifiers are
grammar-bounded, and a model the lead or operator names never falls back to a
different model. A new grant that names no harnesses allows every structured
harness on the Project allowlist, which is still only what the Project already
permits; an explicit list is not widened, and existing grants are left as
stored. Only a `match` default, the lead's own model, may fall back
to the harness default, and the link records that it did. Subagents run the
same Project's repository for the same operator, so coordination exposes no
new data, and it adds no confidentiality or isolation guarantee.

The local provider gateway (ADR 0037) is reachable from every container on
the Docker engine, not only Capsules, and on native Linux from the host's own
processes through the bridge address. Without a lease it returns 401, but it
still parses TLS and HTTP from hostile clients. On Docker Desktop and OrbStack,
`host-gateway` also reaches every other host loopback service, including the
token-authenticated API listener; that was true before this gateway and is
not something the gateway can close. A host firewall that drops
container-to-host traffic disables the gateway rather than weakening it.

A ChatGPT plan connection (ADR 0038, proposed) lets any process in a
Capsule holding its lease spend the account holder's plan usage until the
lease expires or the connection is revoked. Compromise of both the daemon
and the credential KEK reveals the refresh token, which stays usable until
the user revokes it in ChatGPT.

An Antigravity profile connection (ADR 0062) puts the account's
refresh token, with `cloud-platform` scope, in every `agy` Capsule of a
Project that authorized it. Hostile code in such a Capsule can copy it and
use it against the user's Google Cloud projects until the user revokes
Antigravity's access at Google. Removing the connection in Meridian does
not end a copy that has already been taken. The control is to grant it only
to Projects whose code the user trusts with that account, ideally a
dedicated one.

Team mode (ADR 0046) narrows what one teammate's credentials reach. It does
not narrow what the host, the data directory, the KEKs, or a compromised
`meridiand` reach: those still expose every user. Backups hold every user's
ciphertext under one KEK, so deleting a departed user's rows does not remove
their data from older backups. The identity provider joins the trust base.
With container providers, teammates' Capsules share a kernel, and a Capsule
escape exposes every user on that host.

A workstation profile (ADR 0049) makes the user's tuned
configuration the default for every new Capsule. Hooks, plugins, skills,
and MCP servers in it are code. They run in every Capsule that pins the
profile, under that provider's isolation, and repository content can steer
them. The git commit identity is self-asserted and not checked against the
member's OIDC email, and Delivery commits are not signed. A member can
commit under any name, as they already can through the Project fields.

These risks must be stated in deployment documentation and revisited before implementing a provider, credentials, PTY access, Moments, delivery, multi-user access, or internet-facing operation.

## Personal harness setup and provider gateway boundary

Personal imports are hostile, bounded configuration bundles. Known config fields
are parsed and classified, authentication caches are excluded, and unknown or
machine-specific settings require exclusion. Arbitrary instruction and extension
text can still contain sensitive material: heuristics are not a secret detector.
All persisted bundle content uses an authenticated encrypted envelope distinct
from named secrets. Revision metadata contains paths and digests only. The
importer never executes user files or credential helpers on the control plane.
Which paths may be imported per harness comes from the pack manifests compiled
into each binary (ADR 0040), never from a pack image at run time. A fixed deny
list (`auth.json`, `.credentials*`, `.env*`, `*.pem`, `*.key`, `.git`,
`node_modules`) applies before any manifest, and an invalid manifest leaves its
harness unsupported.

Capsule-owned homes are populated with rooted filesystem operations, bounded
files, and atomic revision installation. No host configuration directory is
mounted. Configuration pins are resolved transactionally; runtime edits cannot
modify saved defaults. Personal homes stay outside workspace snapshot/archive
roots. Installed hooks and extensions have the same hostile-code status as the
repository and inherit the selected provider's isolation limitations.

Provider connections store encrypted upstream keys with a separate authenticated
context. A project/harness grant is required to issue a Capsule gateway lease.
Every gateway request rechecks the connection, grant, Capsule ownership and
Ready state. Tokens are held only in memory and injected into the child
process environment; they expire in 24 hours. Revocation cancels active streams.
A harness keeps the token it started with, so before a prompt reaches an idle
structured session whose lease is expiring, expired, revoked, or from an
earlier daemon process, `meridiand` stops and resumes that harness with a new
lease (ADR 0058). Renewal re-runs the full lease checks of a session start,
never extends an existing lease, and keeps only a token digest per Run in
memory. A harness's request retries reach the Thread as fixed-category
notices without provider response text.
The gateway fixes upstream hosts and operation paths, strips caller credentials
and cookies, rejects redirects and query strings, bounds requests/responses,
and imposes request deadlines. It does not log inference payloads. On
official Anthropic `oauth` connections it keeps the plan-usage headers from
upstream responses in memory (ADR 0067); it relays none of them and keeps no
other response header. With
`--provider-gateway-url`, TLS and Capsule-to-gateway routing are explicit
deployment prerequisites. On Docker without that flag (ADR 0037), `meridiand`
serves the gateway on a dedicated TLS listener that answers only
`/provider-gateway/` routes and returns 404 for everything else, so the API,
UI, and their authentication are never reachable through it. It binds host
loopback when the engine runs in a VM (Docker Desktop, OrbStack, Colima) and
the default bridge gateway address on native Linux, never a wildcard address,
and has no default for remote or rootless engines. Any container on the
engine can connect, so the listener's whole surface is the lease-authenticated
gateway. Its certificate chains to an in-memory CA that is never written to
disk, is name-constrained to `provider-gateway.meridian.internal` with no IP
addresses, lives 30 days, and rotates with an overlap longer than the 24-hour
lease. Capsules receive only the CA certificates, which `capsuled` places in
the tmpfs setup home and names through `SSL_CERT_FILE` (system roots plus the
CA) and `NODE_EXTRA_CA_CERTS`; a Capsule that copies the CA gains no ability
to impersonate any other host. TLS handshake errors are not logged, because
any container can cause them. On
Kubernetes, Capsule NetworkPolicy allows in-namespace TCP to that gateway;
upstream `api.openai.com:443` / `api.anthropic.com:443` CIDRs attach only to
the control plane. Compromised
Capsule code can spend against its authorized provider connection until revoked
or expired; a scoped gateway is not a guarantee against abusive inference use.

Custom endpoint connections (`openai-compatible`, `anthropic-compatible`,
ADR 0027) replace the fixed host with a base URL that the installation
principal sets on the connection. The base URL never reaches a Capsule. The
gateway reads it from the store on each request, and Capsule paths, queries,
and headers cannot change it. The base URL and the plaintext-HTTP flag are
bound into the key envelope's authenticated context, so editing stored
metadata cannot redirect a saved key, and changing the endpoint requires
sending the key again. Custom transports never dial unspecified, link-local
(cloud metadata), or multicast addresses and never follow redirects. Plaintext
`http://` upstreams need both the daemon's
`--provider-gateway-allow-private-http` flag and a per-connection opt-in. They
dial only loopback, RFC 1918, ULA, or CGNAT addresses, checked on the
connected address so DNS rebinding cannot defeat it. Prompts, repository
content, and any upstream key then cross that network unencrypted. Use this
only on trusted LAN or tailnet segments. An operator-chosen base URL turns
the control plane into an HTTP client of that host. Pointing it at an internal
service exposes that service to Capsule-authored POST bodies on the fixed
inference paths. A custom server's responses are as hostile as any other
provider output.

Upstream error responses (4xx/5xx) are not relayed. The gateway returns the
upstream status code and a reason built from at most 16 KiB of the body: one
string field of a JSON error (`message`, `detail`, `error`, `msg`, or
`reason`), or a `text/plain` body. HTML and other content types are dropped.
It removes invalid UTF-8 and format characters (including bidirectional
overrides), turns control characters into spaces, and collapses whitespace.
It then redacts, case-insensitively, the upstream key, the Capsule's lease,
and the upstream hostname, plus URLs, bearer/basic credentials, `key=`-style
assignments, `sk-`-style tokens, and 32-character or longer word tokens.
The result is cut to 300 characters. No upstream headers are copied. The
reason crosses a trust boundary only from the provider to a Capsule that
already receives that provider's full successful responses, so this adds no
new channel. Its purpose is to keep the operator's upstream address and key
out of Capsule-visible output even when a server echoes them in errors.
The redaction is a best-effort filter: a hostile server could still spell a
secret in a form these patterns miss, so it is not a guarantee against an
upstream that wants to leak data it holds.

A Claude login is collected by Meridian. In Harness settings the operator
clicks "Sign in with Claude". The daemon starts Claude Code's OAuth login
(public client, PKCE, loopback redirect `http://localhost:<port>/callback`).
Claude redirects the browser back to the daemon, which exchanges the code at
`https://platform.claude.com/v1/oauth/token` and seals the access token,
refresh token, and expiry under the installation credential KEK. The verifier
lives only in daemon memory, is single-use, and expires in ten minutes. The
callback is unauthenticated and is authorized by that state plus the verifier;
the client cannot choose the redirect URI; the token client does not follow
redirects and does not copy a token response body into errors. A refused
exchange reports only the HTTP status and, when present, one of the RFC 6749
error codes such as `invalid_grant`; `error_description` and any other body
text are dropped. When the
browser cannot reach loopback, the same page accepts the authorization code
Claude displays and exchanges it the same way. Pasting an API key or a
`claude setup-token` value remains a fallback, through the UI or
`meridian harness connect`. None of these values are returned after save.
The provider gateway attaches an API key as `X-Api-Key`, or the current
OAuth access token (refreshed on the daemon when it is near expiry) or a
setup token as `Authorization: Bearer` together with the `oauth-2025-04-20`
beta marker. The refresh token is not sent upstream and never enters a
Capsule environment, file, volume, image layer, or prompt. Native Codex,
OpenCode, Pi, DeepSeek Harness, and Grok Build login caches, and MCP account tokens, are
not imported; that state remains ephemeral and Capsule-local. ChatGPT plan
usage is the managed Codex path below, not a copied Codex login file.
Structured sessions cannot sign in interactively; official structured
profiles rely on the provider connection's gateway lease. The lease reaches
the harness only through its process environment, and Meridian never writes
the lease or the login into the setup home's native configuration, repository
YAML, adapter arguments, or transcripts. A harness that prints its own
environment can still expose the lease in its output. Holding the Claude
login on the control plane does not make container isolation suitable for
untrusted multi-tenancy. The control plane becomes an OAuth client of
`claude.ai` and `platform.claude.com`; a stolen control plane can refresh
and spend the login until the refresh token is revoked. Backup and recovery
must retain the database and installation encryption key together; a missing
key must not silently be replaced when saved setups or connections exist. A
daemon restart drops in-memory sign-in ceremonies and gateway leases and
requires active harness sessions to restart. See ADR 0036 and
personal-harness-setups.md.

ChatGPT plan connections (`chatgpt`, ADR 0038, proposed) hold a user's
ChatGPT OAuth token set on the control plane so Codex can use plan usage
without a per-Capsule sign-in. The refresh token is the most valuable
credential Meridian would store: it grants plan inference for that account
until revoked in ChatGPT. Controls:

- The token set never enters a Capsule. Capsules receive only the gateway
  URL and their 24-hour lease, exactly as for API-key connections.
- The daemon alone holds the PKCE verifier, `state`, and `nonce`, so a
  callback code relayed by the CLI or pasted from the browser cannot be
  redeemed by anyone else. A sign-in completes only for the user who started
  it, and writes only that user's connection. The ID token is verified against OpenAI's JWKS before
  anything is stored.
- Tokens are sealed in the credential-KEK connection envelope, bound to the
  connection, its type, the issued client ID, and a credential generation
  counter. They never appear in API responses, URLs, events, logs, the
  browser, or the CLI. Refreshes are single-flight and rotate atomically.
- The gateway allows only `POST /v1/responses` for `chatgpt`, requires
  `stream: true` and `store: false`, and rejects `previous_response_id` and
  `background`. A hostile Capsule can still send arbitrary prompts and spend
  plan usage within that shape until its lease expires or the connection is
  revoked. Disconnect revokes the refresh token upstream and reports when
  revocation was not confirmed.
- The OAuth loopback listener binds only `127.0.0.1`, only during one
  attempt, and accepts only the callback path with a matching `state`.
  Another local process could race for the port and receive the callback,
  but without the daemon's verifier it cannot redeem the code.
- OpenAI's terms require that tokens stay under the account holder's
  control and are not shared. In single-user mode Meridian cannot prove who
  controls an installation, so a shared or hosted single-user installation
  using one person's ChatGPT login is a documented operator violation, not a
  prevented one. In team mode (ADR 0046) a connection belongs to the user
  who signed in and can be granted only to that user's Projects, so a shared
  login is refused rather than documented.

Antigravity profile connections (`antigravity`, ADR 0062) are the
one subscription login that enters a Capsule. Google's terms forbid
third-party software that extracts or proxies the Antigravity OAuth token,
so the gateway cannot hold it. Meridian stores `agy`'s own profile files
instead and restores them into each `agy` Capsule. The refresh token carries
`cloud-platform` scope. Any process in an `agy` Capsule can read it and use
it against the user's Google Cloud projects, not only Antigravity, until
the user revokes Antigravity's access at Google. Controls:

- Meridian never uses the token. The daemon does not refresh it, send it
  upstream, or put it on the gateway. Only the pinned `agy` binary reads
  it, and only inside a Capsule.
- Sign-in runs only the pinned `agy` binary, in a sign-in Capsule with no
  repository, Project secrets, git credentials, setup, or connection. So
  repository code cannot forge the profile or plant another Google
  account's login (account substitution would let an attacker read the
  user's prompts through their own Antigravity history). The ceremony
  belongs to the user who started it and writes only that user's
  connection. `capsuled` runs the login with no shell and a private home,
  and the daemon and `capsuled` both refuse any sign-in link other than
  Google's OAuth page for `agy`'s own client and redirect, so a tampered
  image cannot send the user to a phishing page through Meridian. The
  pasted code goes only to `agy`'s stdin and is kept nowhere. Sign-in
  Capsules use four fixed IDs and are deleted at every daemon start, so an
  attempt interrupted by a restart leaves no Capsule holding a profile.
- The daemon accepts exactly two profile paths, as regular bounded JSON
  files of the expected shape, and seals them with the credential-KEK
  envelope bound to the connection, type, owner, and a credential
  generation. Contents never appear in API responses, events, logs, or the
  browser. Only the account email is shown.
- `capsuled` writes the profile into the private home (`tmpfs` today; under
  ADR 0064, either `/run/meridian-session` `tmpfs` if `agy` supports
  a config-directory override, or the persistent Capsule home scrubbed on
  supervisor start and session end) with rooted
  operations and mode 0600, only for a runtime of the `agy` harness in a
  Project that authorized the connection, and only when the Capsule's owner
  owns the connection. The home is outside Moments,
  archives, and workspace capture. Nothing is copied back from a Capsule.
- Sign-out deletes the sealed profile, but running Capsules keep their copy
  until they stop. Only revoking Antigravity's access in the Google Account
  ends a stolen token. The settings page says so before sign-in and
  recommends a dedicated Google account.
- `capsuled` never runs `agy -p` and never passes the profile to any other
  harness.

Portable npx MCP dependency preparation executes npm only inside the Capsule,
using exact top-level package versions, a fixed HTTPS registry, disabled lifecycle
scripts, and a two-minute timeout. npm output is discarded. Package contents and
transitive dependencies remain hostile and inherit Capsule isolation and resource
limits. Imported npx tools resolve offline after preparation; this does not impose
an egress policy on arbitrary Capsule processes.

Prepared workspace reuse resolves source identity after cloning inside a fresh
Capsule and binds the cache to the actual image and platform. Project settings are
frozen before preparation; source scripts, dependencies and archives remain hostile.
The private staged setup endpoint accepts no provider/harness credentials. Imported
personal homes and runtime identities are applied after preparation and excluded
from reusable workspace artifacts. Legacy cache keys cannot select new entries.

DeepSeek Harness YAML is parsed without evaluating tags. Files that contain
`!!js` are excluded; sanitized YAML is rewritten as JSON, which `dsh`'s YAML
loader accepts. `.credentials.yaml` is never an allowed import path.

Browser setup imports are untrusted file content. The authenticated preview route
accepts at most a 4 MiB JSON body and enforces the 256-file, 128 KiB-per-file and
512 KiB aggregate content bounds. It never opens uploaded paths on the server,
executes imports, persists originals, or logs request bodies. No-store preview
responses contain only the sanitized bundle and exclusion reasons. Client-side
filename filtering is a convenience, not an authorization or validation boundary.
Browser-provided files do not expose symlink targets or original executable bits;
selected contents are validated as uploads, rather than claims about local paths.
Sanitization cannot certify arbitrary prose or scripts free of all secrets.

Saved configuration editing exposes decrypted setup content only through the
installation-authenticated, no-store contents endpoint. Read responses include a
consistent resource version; edits retain optimistic concurrency and immutable
Capsule revision pins. The UI does not put contents in persistent browser storage
or its query cache. As with import review, arbitrary prose can contain secrets
that heuristic checks do not detect; the endpoint must not be logged or cached
by deployment intermediaries. Directory handles remain ephemeral and read-only;
allowlisted traversal skips dependency subtrees before enumeration. Browser file
input fallback still enumerates the selected folder before filtering, and the UI
explains this difference. Both paths use the same authoritative server validation.

## Workstation profiles

ADR 0049 is implemented. A workstation profile groups the
owner's default harness setups, a sealed import report per revision, a git
commit identity, and a default provider connection per harness. It adds no
file storage beyond those reports. The setup controls above still apply in
full: the manifest allowlist, the Go deny list, sanitization, encrypted
revisions, rooted materialization, and no host mounts.

Threats and required controls:

- **Cross-owner profile access.** A teammate reads or changes another
  member's profile, or names another member's setup or connection as a
  default. The profile API addresses only the caller's own profile and takes
  no user id, so there is nothing to enumerate. Admins and the break-glass
  bearer are refused. `internal/app` resolves every reference within the
  caller's rows, and store triggers refuse a default connection with a
  different owner.
- **Report envelope reattachment.** Someone with database write access moves
  a sealed import report to another user's revision, or into a bundle slot.
  Reports use their own envelope id, `owner:<owner_user_id>:<revision_id>:report`,
  in the AAD, so a moved or swapped ciphertext fails to open.
- **A default connection as a silent grant.** A profile default would hand
  every new repository a lease that spends the user's login. A default is
  never an authorization: the gateway checks only Project grants. A grant
  needs one owner action per Project (Project create with defaults, or the
  first-launch grant). It goes through the existing grant path and is
  audited. Changing a default never changes existing grants.
- **A hostile Capsule writing the profile.** Capsule code tries to save its
  edited home, or re-pin itself to another revision. The supervisor token,
  gateway leases, and coordination mailbox have no route to profile import,
  profile update, or Capsule profile update. Edits inside a Capsule are never
  written back. Re-pinning is an owner API call, and it is refused while a
  Run or Thread session is active.
- **Detection overreach on the laptop.** `meridian import` checks only the
  manifest roots, `homeFiles`, `shared` paths, and the global git config. It
  does not walk the rest of `$HOME`. It executes nothing: git config is
  parsed for `[user] name` and `email` only, without running `git` or
  following `include` / `includeIf`. `~/.gitconfig` itself is never copied,
  because it can hold `insteadOf` rewrites, credential helpers, and
  `core.sshCommand`. SSH keys are not read.
- **Git identity injection.** `capsuled` writes the pinned identity as a
  generated git config with only a `[user]` section and quoted values, in
  the Capsule's private home through a rooted handle, and points
  `GIT_CONFIG_GLOBAL` at it for the harness process. A link planted in its
  place is refused. An identity that contains control characters, quotes,
  backslashes, or `<` / `>` is refused when saved and again by `capsuled`,
  rather than escaped, so it cannot add a section, an include, or a helper.
- **Diff fetch exposure.** To show a diff, the CLI reads the owner's current
  revisions through the existing owner-only, `no-store` contents endpoint.
  It keeps them in memory, prints secret-shaped values only as "excluded",
  and writes nothing to disk.
- **Diagnostic leakage or false comfort.** The diagnostic is computed only
  from control-plane records, never from Capsule reports. It is owner-only
  and `no-store`, and it carries no file contents or credential values. It
  says the pins and identity match the profile even when an import left
  files out or kept them with a warning. Those notes stay listed and are not
  a reason to re-pin. It never claims the Capsule matches the laptop.
- **Forged import reports.** The report comes from the importing client.
  It is bounded, shape-checked, stored sealed, and rendered only as text.
  Home-directory paths in its entries, such as the project directory in a
  Codex trust key, are replaced with `~/…` before it leaves the laptop and
  again before the server seals it, so a stored report carries no username
  or project name. A
  modified CLI can misdescribe its owner's own setup. It cannot change what
  the server's bundle validation accepts.
- **Profile in shared caches.** The profile never adds to the Project setup
  argv, the prepared environment cache key or contents, or Moments.
  Personal files are applied after preparation, in the private home.
- **Departed members.** Break-glass transfer moves setups without their
  default flag, so a recipient's profile does not change without their
  action. The profile row and its git identity do not move. Deleting a
  departed member deletes their profile row.
- **Single-user servers off loopback.** Anyone with the installation bearer
  acts as the bootstrap owner and uses that one profile. The UI says so on a
  server that is not loopback.
- **A Station page reaching laptop files through the desktop shell.** A
  remote or compromised Station page tries to make the shell read, list, or
  send it laptop files. Detection and review run in a separate import window
  that loads only bundled shell pages, has its own local capability, and is
  never granted the Station bridge. The only new bridge command,
  `desktop_open_import`, takes no arguments and returns only whether the
  window opened. Like the rest of the bridge, only the active Station origin
  may call it. No bridge command returns files, paths, harness names, or
  detection results. The page learns what was imported only from the server,
  after Save. A page that opens the window over and over gains nothing
  without the user's Save.
- **Desktop import to the wrong Station or account.** The import window is
  bound to the Station origin that was active when it opened. Before Save it
  shows that origin and the account from `/auth/me`. Switching Station
  closes it without uploading, and after a sign-out the Station refuses its
  Save. The upload uses only the main
  window's session for that one origin, so another saved Station never
  receives it.
- **Session handling in the desktop importer.** The shell reads the session
  cookie for the bound origin through the webview cookie API and passes it
  to the hidden `meridiand desktop-import` mode once, on stdin. It is never
  put in argv, an environment variable, a file, or a log. The mode uses it
  only for the owner-only contents read and the one `POST /profile/imports`,
  then exits. The shell mints no personal access token. A process running as
  the same OS user could already read the webview's cookies (ADR 0047).
- **A second importer drifting from the first.** The desktop app runs the
  same Go importer package as `meridian import`. It runs it through a hidden
  client mode of the `meridiand` binary the app already ships as its signed
  Station sidecar, which updates with the app. Detection, the deny list, and
  the sanitizer are not reimplemented in Rust.
- **Background change checks.** The desktop app re-scans at launch, on
  wake, and every 30 minutes, unless the user turns the setting off. Check
  mode (`meridiand desktop-import --check`) walks only the manifest roots
  and the `[user]` git config. It takes no session, makes no network
  request, and outputs only a digest of the sanitized result. The shell
  stores only baseline digests and member ids in its own data directory,
  never file contents or paths. Its notification says only
  "Harness settings or git identity changed on this computer. Review them before new Capsules use them.", and its tray item says only "Review setup changes…", with no
  harness names, file names, or counts, so they reveal nothing on a lock
  screen or in notification history. A change is never uploaded without Save in the import window,
  even when it only edits files that are already kept. A local agent or tool
  can rewrite these folders, and an unprompted upload would send every new
  Capsule hooks and MCP servers the user never reviewed.
- **The hidden client mode widening the daemon.** `meridiand desktop-import`
  is a client of a Station, not a daemon. It never starts a listener,
  opens or locks a data directory, or loads a key, so it cannot compete with
  a running `meridiand` for the data-directory lease (ADR 0035). It is
  hidden from `--help` and leaves the existing help and `--version` behavior
  unchanged. Anyone who runs it by hand gets only what `meridian import`
  already offers: their own files, uploaded with a session they supply.

## Team mode and per-user identity

ADR 0046 is implemented. This section is the set of threats and controls
specific to team mode. Single-user mode keeps the one-principal model.

Team mode serves one team from one installation. Teammates are
authenticated members who must not see each other's work. They are not
mutually untrusted organizations, and team mode is not hostile
multi-tenancy. The principals are users, the break-glass admin
(installation bearer), daemon-internal system jobs, and Capsules acting
under their owner's narrowed authority.

Threats and required controls:

- **Cross-owner access and enumeration.** A teammate names another user's
  Project, Capsule, Thread, Moment, secret, connection, or setup id, or reads
  their events. Authorization runs in `internal/app`, not only in
  `internal/httpapi`, and every service method fails closed without a
  principal. Lists and streams filter by owner in SQL. Get, mutate, stream,
  and ticket mint for another owner return the missing-object response.
  Child rows carry the parent's owner and the store refuses a mismatch.
- **Cross-owner references.** A Project names another user's secret, setup,
  or provider connection. A Moment is restored into another user's Project.
  A Coordination Grant spawns with another user's allowlist, secret, or
  connection. Every reference resolves only within the referencing object's
  owner. Coordination authority is the lead owner's authority, narrowed by
  the grant.
- **Ciphertext reattachment.** Someone with database write access moves an
  envelope onto another user's row. Secret, connection, and harness setup
  revision envelopes bind the owner in their AAD, so moved ciphertext fails
  to open. Startup re-wraps legacy envelopes in one transaction under the
  data-directory lease; unreadable envelopes are counted and left unchanged.
  Break-glass transfer re-seals readable secrets and setup revisions for the
  new owner in the ownership transaction; an unreadable secret or setup
  revision moves unchanged and stays unreadable, so it cannot block a
  departed member's transfer.
- **Sign-in ceremony hijack.** A teammate completes another user's Claude,
  ChatGPT, or Antigravity ceremony and captures the resulting connection, or plants their
  own login in someone else's account. The in-memory ceremony records the
  user who started it. Each completion path (`GET /callback`, code paste,
  loopback relay, CLI relay) writes only that user's connection.
- **Shared provider logins.** A connection can be granted only to its
  owner's Projects. The gateway checks on every request that the lease's
  Capsule owner still owns the connection and is not disabled.
- **Claim race.** On an exposed server, the first OIDC sign-in would become
  the owner. The claim instead requires both an OIDC sign-in and the
  installation bearer in the same session, happens once, and is audited.
  Until the claim, other OIDC sign-ins are refused.
- **Deployment credential exposure.** The Helm chart projects only the
  selected key of an existing OIDC client Secret onto the control-plane
  daemon as a read-only file outside SQLite. It adds no Secret RBAC or
  Capsule mount and accepts no inline client secret value. Sign-in flags
  are absent by default. Operators supply HTTPS access and explicitly allow
  issuer endpoints on the control plane's existing HTTPS egress policy;
  issuer configuration does not grant Capsules those destinations or claim
  the installation.
- **Identity recovery hijack.** A member tries to replace the bootstrap
  owner's identity or transplant another member's identity, or the
  installation bearer's holder tries to sign in as a teammate. Only the
  bootstrap owner can be recovered: rebinding any other member would hand
  their objects to the bearer's holder, so it is refused. The owner's personal
  Claude and ChatGPT logins are revoked before the identity changes, and a
  failed revocation stops the recovery. Recovery requires
  break-glass authority at both start and completion plus an OIDC-verified
  identity from the pinned issuer and group policy. The callback cannot
  create a user or session. A ten-minute, single-use completion token is
  stored only as a digest and bound to the target's original identity;
  replay, concurrent target changes, and another member's identity fail
  closed. Replacement, session/token revocation, and audit commit together;
  ownership, roles, and disabled state are preserved. Live tickets and gateway
  leases are dropped. The old identity must also be disabled at the issuer
  when compromised: it could otherwise rejoin with a new, empty membership.
- **Break-glass misuse.** The installation bearer in team mode is accepted
  only on membership (including bootstrap-owner identity recovery), revocation, audit, and
  departed-user transfer and delete endpoints. It is refused on object endpoints, and every use is
  audited. Its custody stays outside SQLite, as in ADR 0015.
- **Admin overreach.** The admin role manages membership and reads audit. It
  cannot read or change other users' objects. No "see everything" role
  exists.
- **Departed-member transfer.** Only the break-glass bearer moves or deletes a
  disabled member's work. Owners are immutable in the schema except for that
  transfer, which a per-transaction marker row authorizes for exactly one
  source and target. Readable secret envelopes are re-wrapped for the new
  owner; one that does not open under the installation key moves unchanged
  and stays unreadable, so it cannot block a departed member's transfer.
  Provider connections never move, since a personal login stays with its
  holder; Project grants of them are dropped. Deletion crypto-shreds secrets
  and revokes connections, but older backups still hold the ciphertext.
- **Session theft and CSRF.** Session cookies are 256-bit random, stored as
  digests, `HttpOnly`, `SameSite=Strict`, `Secure` off loopback, and
  `__Host-` prefixed over TLS. They have idle and absolute expiry and can be
  revoked. In team mode, loopback page loads get no cookie, and
  `POST /auth/browser-session` refuses the installation bearer, so a local
  process on a shared host cannot become a user.
- **Personal access token leakage.** Tokens have a fixed scannable prefix
  (`mrd_pat_`). A token cannot mint another; minting needs a browser
  session.
  They are shown once, stored as digests, expire, can be read-only, and are
  revoked when the user is disabled. They never appear in URLs, logs, or
  events.
- **Device-code phishing.** `meridian login` uses the OAuth device grant: an
  attacker can start one and persuade a member to approve the attacker's
  code, receiving a token for that member (RFC 8628 §5.4). The member
  approves at their own issuer, which names the client; the resulting token
  is a normal personal access token, expiring, revocable, and audited, and
  the poller's handle stays secret to the client that started the login.
- **Desktop sign-in handoff.** The desktop shell never loads the issuer in
  its webview, because an embedded user-agent can read what the member types
  and hides the address (RFC 8252). It opens `/auth/oidc/start` in the system
  browser with a loopback port, a random state, and the SHA-256 challenge of a
  verifier it keeps in memory (ADR 0047). The callback sets no cookie in that
  browser. It redirects to `http://127.0.0.1:<port>` with the state and a
  ticket. The ticket is 256-bit, stored as a digest, expires in two minutes,
  and is consumed by any redemption attempt. Redemption at
  `POST /auth/desktop/redeem` needs a same-origin request and the verifier.
  Membership is decided only then, so a member disabled after the callback is
  refused. A ticket read from browser history or by an extension redeems
  nothing without the verifier. A phished start link delivers the ticket to
  the victim's own loopback address, not the attacker's. A page that posts a
  forged ticket to the listener lacks its state, and would fail on the
  verifier anyway. The shell redeems only into the Station the sign-in began
  on, while that Station is active and loaded, and the script checks the
  page's origin again. A process running as the same OS user can read the
  shell's memory and the webview's cookies regardless; another local user can
  only make the listener answer until it times out.
- **OIDC response forgery and identity confusion.** The daemon chooses the
  redirect URI. `state`, `nonce`, and the PKCE verifier are single-use and
  held in memory. Issuer, audience, signature, expiry, and nonce are
  verified. Users are keyed by `(issuer, subject)`. Email and display names
  never authorize, so a recycled email inherits nothing.
- **Login CSRF.** An attacker starts a sign-in with their own account and
  sends a teammate the callback URL. If it completed there, the teammate
  would be signed in as the attacker, and secrets or provider logins they
  then add would land in the attacker's account. The start sets a random
  binding in an `HttpOnly`, `SameSite=Lax` cookie scoped to `/auth/oidc`,
  and the daemon keeps only its digest with the attempt. A callback without
  the matching cookie is refused and spends the state, so the code is never
  exchanged. A bootstrap-owner recovery callback is the one exception: it
  starts from the break-glass CLI rather than a browser, and it grants the
  browser nothing, since the caller holding the recovery token completes it.
- **Identity provider compromise or loose membership.** A compromised
  issuer, or one that authenticates people outside the team, can mint
  members. Operators whose issuer serves anyone else must set the required
  group claim. This is a documented deployment requirement, not something
  Meridian can verify.
- **Disabled users.** Disabling revokes sessions and tokens at once, refuses
  outstanding PTY and preview tickets, and stops gateway leases for that
  user's Capsules.
- **System-job leakage.** Background jobs act on one object at a time and
  record its owner. They never combine rows from different owners into one
  event, attention count, or response.
- **Idempotency collision.** Keys include the caller, so one user's key
  cannot suppress or replay another user's mutation.
- **Notifications.** Attention counts are per user. Desktop and browser
  alerts stay content-free ("Meridian needs you" and a count) and count only
  the viewer's own work.

## Project checks

ADR 0052 is implemented. Checks are a quality gate, not a privilege boundary.

- **Same authority as the agent.** A check runs in the Capsule as the same
  user, without broker grants, provider credentials, or a Docker socket. The
  agent can edit the command it is asked to satisfy. Approval is of the tree,
  including test changes.
- **Output is untrusted.** Tails are bounded, stripped of control characters,
  redacted, and encrypted with the installation key. They are not written to
  events, audit records, notifications, or the pull request body. The rework
  message tells the agent the text is command output.
- **Rework is a prompt-injection channel.** The failing tail reaches the agent
  as a user-role message, so a hostile repository or dependency can put text in
  front of the agent that reads like an instruction. The agent could already
  read that text from the repository, and the message grants nothing: it does
  not approve a tool call, widen a grant, or deliver a change, and Delivery
  still needs an operator's approval of the exact tree.
- **Spend is bounded.** Automatic rework stops at `maxReworkAttempts`. An
  operator message, pause, cancel, rewind, or Stop auto-fix ends the current
  loop. A restarted daemon does not leave a suite running forever: a stale
  `running` row becomes `error` and is queued once.
- **Repository suggestions.** `.meridian/checks.yaml` can fill a form. It
  does not change the commands that run.
- **Delivery stays human.** A passing suite does not ship. A failing suite
  does not block Ship. The banner is about the exact reviewed tree.

## Remote CI

ADR 0053 is implemented. After a reviewed push, the station polls GitHub
for that commit.

- **The token stays on the station.** The read uses an installation token
  when a GitHub App covers the repository, otherwise the owner's GitHub
  connection or the Project's named `github_api` secret. It is not placed
  in a Capsule environment, a log, or an error string. A `403` on one
  repository does not retire the login. A signed App webhook can wake the
  poll. The poll remains the observation.
- **Stored text is a short tail.** Names, conclusions, links, and at most
  4 KiB of redacted annotations or summary are kept. The tail is encrypted
  with the installation key. The pull request body and events do not
  include it.
- **A failure does not push.** The agent may be sent the tail. Updating
  the pull request still requires a reviewed Delivery of the new commit.

## Routines

ADR 0057 is proposed and implemented. A routine starts a fresh Project
Thread with a fixed operator prompt on a cron clock.

- **Only the owner sets the clock.** Routines are created and changed only
  through the owner's authenticated API. Capsules, repository files, and
  outside systems cannot create, change, or fire one. `meridian.coord.v1`
  has no routine verb, and a scheduled Thread holds no Coordination Grant.
- **The prompt is sealed.** Prompt, model, and effort are one blob encrypted
  with the installation key, bound to the routine id and Project. Fires,
  events, audit records, and Capsule notes carry codes, never the prompt.
- **Unattended spend is bounded.** Fires are at least 15 minutes apart and
  never overlap. A gap catches up at most once, inside the catch-up window.
  Each run stops at its maximum run time; the session is cancelled and the
  Capsule paused. Fires skip while the routine holds its maximum of kept
  Capsules or the installation is at `--max-live-capsules`. Three failed
  starts in a row turn the routine off. A slow cadence with a long run time
  can still use up a provider quota or plan allowance before anyone looks.
- **No standing foothold.** Each fire gets a fresh Capsule. A process a
  hostile dependency left behind does not reach the next run except through
  what the repository and the setup Moment carry (ADR 0019 keeps post-setup
  work out of setup Moments). A run with no changes has its Capsule deleted.
- **Prompt injection without a witness.** A hostile repository can steer a
  scheduled agent as it steers an attended one. The run gets no extra
  authority: the same harness settings, egress, and connections as a Thread
  started by hand. Permission requests wait for the operator, and Delivery
  still needs approval of the exact tree. Anything the harness does without
  asking happens with nobody watching for up to the maximum run time. This
  is a residual risk.
- **No fallback model.** A routine that names a model or effort fails the
  run when the harness does not offer or confirm it. The prompt is never sent
  on a model the operator did not pick.
- **Credentials used while the owner is away.** A fire uses the owner's
  provider and GitHub connections. No new credential is stored. Disabling the
  member or revoking the connection stops future fires. A departed-member
  transfer moves routines turned off, and the new owner turns each one on.
- **Deleting empty runs.** The no-changes decision fails toward keeping the
  Capsule: an unreadable workspace counts as changed. An agent that reverts
  its work only gets its Capsule deleted sooner, and the encrypted transcript
  stays.

Residual risks specific to team mode are listed under Residual risks: host,
data-directory, KEK, and daemon compromise; shared-KEK backups; the identity
provider in the trust base; and container providers sharing a kernel between
teammates until the microVM provider (#86) reports `microvm`.

## Project notes and working notes

ADR 0060 adds two tiers of notes, both
stored by meridiand, encrypted, and delivered to Capsules as files.
**Working notes** are shared by one lead and its subagents with no review.
**Project notes** reach every Thread in the Project; the owner writes them,
agents propose changes, and the owner reviews every change. There is no
auto-approve.

- **Working notes are an unreviewed carrier, scoped to one tree.** Any
  process in the lead Capsule or in a subagent Capsule with an open link can
  write a working note with `write-note`, and every other member receives it
  at its next session start or `sync-notes`. The text outlives the Capsule
  that wrote it for as long as the grant exists, so a subagent cleaned up an
  hour ago can still steer the next subagent the lead starts. Members of a
  tree already exchange hostile text, since the lead writes subagent prompts
  and subagent reports and patches go to the lead (ADR 0029), so working
  notes add persistence inside the tree but no new reach. meridiand serves
  a grant's working notes only to Capsules of that grant's lead and open
  links. A detached, cancelled, removed or denied subagent leaves the tree.
  Other leads, plain Threads, routines and later trees never receive them,
  and a revoked or ended grant's notes are readable only by the operator.
  Text leaves the tree only through an operator-reviewed promotion or
  proposal, the lead quoting it into a Delivery the operator approves, or
  the operator copying it. Trusting one lead, or being wrong to, therefore
  affects only that lead's tree until the operator reviews something it
  wrote.
- **A deliberate carrier across fresh Capsules.** Project notes are the one
  way text from one Capsule reaches later Capsules in other trees without a
  repository commit. That narrows "no standing foothold" (ADR 0057). Every
  revision is written or approved by the operator, so every Thread that
  receives Project notes receives only reviewed text. Every revision records its kind, the user who wrote, approved
  or reviewed it, and for agent text the proposing or writing Thread,
  Capsule, link and lead. History, restore, delete with history and
  crypto-shred undo a mistake for later sessions. Copies already delivered
  stay in their Capsules until replaced or deleted, and quotes an agent made
  stay in transcripts, reports and commits.
- **Only the owner writes or approves Project notes.** These are
  user-principal APIs. The break-glass admin, the system and every Capsule
  see notes as not found. `propose-note` stores a pending proposal and
  returns only its ID and state. There is no bulk approve. Approval binds
  the proposal's content digest and the note's current revision, so a stale
  proposal cannot be approved as it is. A repository file cannot create,
  change or suggest a note of either tier.
- **Promotion is reviewed.** "Promote to Project notes" on a working note,
  and `propose-note --from-working-note` from an agent, both create a
  proposal that opens on the same review page as any other. A promotion
  records the working-note revision and the Capsule that wrote it.
- **A poisoned diff the operator approves.** A plausible change ("skip the
  flaky tests", "run this bootstrap script first", "the token is in
  `.env.example`") steers every later Thread in the Project. Controls: the
  review page shows a source diff with control, bidirectional and zero-width
  characters escaped, against the note's current revision; one change is
  approved at a time; notes whose latest revision came from an agent are
  labelled; credential-shaped content is flagged; the delivered index says
  notes grant no permission and change no setting; and routines receive
  notes only when the routine opts in. A note cannot change harness
  permission settings, egress, trusted MCP tools, a grant, or Delivery
  approval, so it can steer only what an agent could already do without
  asking. Approving a poisoned note is a residual risk.
- **No auto-approve.** Letting a lead's proposals apply without review was
  considered and left out. Delivered to every lead tree, an unreviewed
  revision would let one compromised lead, or a subagent that poisoned it,
  reach every other lead in the Project. Confined to the proposing tree
  until reviewed, it would reach no further than a working note and need
  the same review to leave it. Review stays the only way agent text becomes
  a Project note.
- **Social engineering.** Note and proposal text never appears in
  notifications, Inbox lines or titles, which name only the Project, the
  note and the Thread. A proposal has no free-text reason field. Text is
  shown only on pages that label it as agent text from a named Thread. Note
  writes and proposals raise no Thread attention.
- **Pending text stays unread by agents.** No agent sees another Thread's
  proposals, the content of any pending or rejected proposal, or a rejection
  reason. A proposing Thread reads only the states of its own most recent
  proposals.
- **Delivery stays inside each Capsule.** `capsuled` writes each tier to its
  own directory under `$HOME/.meridian/` through an `os.Root`, renames it
  into place, refuses a symlinked target or one inside `/workspace`, and
  never reads the directories back. They are outside the workspace and
  written after setup, so Deliveries, local sync, workspace Moments and
  setup Moments never capture them. File modes are a hint, not a control:
  the Capsule user can change its own copy, which affects only that Capsule
  until the next delivery. Project notes are a snapshot per session, never a
  live view. Note text is never put into the system prompt; that channel
  carries only a fixed index of names, sizes and revisions, at most 8 KiB.
  `capsuled` opens `$HOME/.meridian` as a root only after checking it is a
  real directory and the same one it opened, so a symlink swap cannot
  redirect a write into the workspace. A set it cannot write is left out of
  the session and its index rather than failing the session, so a Capsule
  process cannot make notes land elsewhere and gains nothing by blocking
  them. A `fromFile` is read through a root at the private notes directory,
  as `contextFiles` is.
- **Size and cost.** 32 KiB per note; 32 notes and 128 KiB per Project and
  per tree; working-note writes limited to 30 per Capsule and 120 per tree
  per rolling hour; 16 pending proposals per Project and 4 per proposing
  Thread, with 7-day expiry; 50 retained revisions per note; and the mailbox's existing rate and size
  limits. Limits refuse; nothing is cut.
- **What a compromised Capsule can do.** Write its tree's working notes
  within the bounds, poisoning what the rest of the tree reads; propose
  Project-note changes, which wait for review; read and exfiltrate the notes delivered to it
  within its egress; change its own copies; and read the states of its own
  proposals. It cannot write or approve a Project note, read other
  proposals, change who receives notes, reach another tree's working notes
  or another Capsule's copies, deliver unreviewed text to any Thread outside
  its tree, raise attention, or plant a note through the repository.
- **Encryption at rest.** Revision and proposal content is AES-256-GCM under
  a per-Project or per-grant notes DEK, wrapped with the installation
  transcript KEK. The wrap AAD binds the Project, the grant for working
  notes, the owner and the KEK identity, and each envelope's AAD binds the
  note or proposal identity, so ciphertext cannot be moved between rows,
  trees, Projects or owners. Content stays out of SQLite plaintext, events,
  audit records, logs, metrics, traces, notifications and errors. Note names
  are grammar-bounded plaintext, like subagent and routine names. Backups
  hold the ciphertext and wrapped DEKs and list the KEK they need, as for
  Threads; a backup taken before a shred still holds readable notes for
  anyone with it and the KEK. Crypto-shredding a lead Thread also shreds
  its working notes.
- **Secrets in notes.** Every process in every Capsule that receives notes
  can read them. Review pages flag credential-shaped content with ADR
  0024's checks. That is defense in depth, not proof that a note holds no
  secret. Working notes are not reviewed at all. Credentials belong in
  named secrets.
- **Team mode.** Notes are private to the Project's owner, like every other
  object. A departed-member transfer re-wraps every notes DEK for the new
  owner, rejects pending proposals, and turns delivery
  off until the new owner turns it on. The admin who transfers cannot read
  notes.

### Capsule image upgrades and persistent session homes (ADR 0064)

Upgrading an existing Capsule to a newer official pack image and persisting
`/home/capsule` across container or Pod replacements introduce five security
surfaces:

- **Image selection and supply chain.** Automatic and manual upgrades apply
  only to official packs that resolve under ADR 0041 (same catalog registry and
  repository, release tag, no digest pin). Custom images, custom tags, and
  digest-pinned references are never rewritten. Before any swap, the daemon
  re-verifies both official-pack eligibility and the Project's required
  isolation class (ADR 0050) fail-closed so an upgrade cannot downgrade a
  `sandbox` or `microvm` Capsule onto a weaker runtime. Background pre-pull
  pulls only official packs already allowlisted on at least one Project and
  classifies pull errors with the existing bounded vocabulary.
- **Credentials kept off persistent home volumes and isolated from the
  supervisor token.** Moving `/home/capsule` from `tmpfs`/`EmptyDir` to a
  persistent Docker volume or Kubernetes PVC must not persist short-lived
  credentials across stops or upgrades. Short-lived GitHub App installation
  tokens (`github-token`), the `git-credential-github` helper, the `gh`
  wrapper, and one-shot clone helpers live on a dedicated memory-backed
  `/run/meridian-session` `tmpfs` (never on `/home/capsule` or `/workspace`,
  and deliberately disjoint from `/var/run/meridian/token`, which resolves
  under `/run/meridian` on Debian Bookworm). Gateway provider connections
  remain process-environment leases (`MERIDIAN_PROVIDER_TOKEN`). For `agy`
  (ADR 0062), prefer a config-directory override pointing at
  `/run/meridian-session` if supported; otherwise `capsuled` scrubs
  `antigravity-oauth-token` and `cache/acp-auth-state.json` across
  `/home/capsule` and all `.meridian-setup-*` directories on supervisor startup
  (before serving) and on session end or revocation, rewriting them only when
  an authorized session starts. Residual risk if `agy` cannot use the `tmpfs`:
  while an `agy` session is running, or after an unclean crash before the next
  supervisor start, those profile files sit on persistent storage and may be
  captured by host-disk or PVC snapshot backups (such as Time Machine, EBS
  snapshots, or Velero) until scrubbed or deleted with the Capsule.
- **Persistent harness configuration tampering.** Previously, modifying harness
  configuration under `$HOME` (such as planting a Claude Code hook in
  `settings.json`, editing Codex `config.toml`, or adding an MCP server entry)
  lasted only until the next restart or upgrade because `/home/capsule` was
  ephemeral and `materializeSetupHome` skipped once `.complete` existed. With a
  persistent home, a single prompt-injected turn could otherwise keep a
  planted hook or config change across every future release. Controls: the
  first session after each `capsuled` start removes every path the harness
  manifest owns inside `.meridian-setup-<rev>` (its root `paths`, `shared`
  directories, and `homeFiles`, such as Claude's `settings.json`, `hooks/`,
  `skills/`, and `.claude.json`, Codex's `config.toml`, or OpenCode's
  `plugins/`), whether or not the setup bundle ships that path, and rewrites
  the bundle through `os.OpenRoot`, leaving harness session files intact. A
  change planted at those paths therefore lasts until the next restart, as it
  did on a `tmpfs` home. A Run with no saved setup and no provider connection
  runs its harness in `/home/capsule` itself, so `capsuled` also removes every
  harness manifest's paths directly under `/home/capsule` at each start,
  before serving. `/home/capsule`, `.meridian-setup-*`, and
  `.meridian/` are always opened through `os.OpenRoot` so symlinks cannot
  escape into `/workspace` or elsewhere. Residual risk: Capsule code can still
  write files outside the manifest paths in `$HOME` (such as a shell profile,
  or a harness configuration location no manifest lists) that persist across
  restarts and upgrades for that Capsule's lifetime, just as `.git/hooks` and
  repository files already persist in `/workspace` for long-lived Capsules
  (ADR 0059).
- **Storage bounds and denial of service.** Unbounded growth in persistent
  `/home/capsule` can exhaust a Kubernetes PVC (`ENOSPC` mid-turn) or local
  Docker storage. Controls: default Kubernetes `home` PVCs to `2Gi`
  (configurable), prune stale `.meridian-setup-*` directories and `$HOME/.meridian/coord`
  files on boot/upgrade, keep the 16 MiB runtime cap on `$HOME/.meridian/coord`,
  and unlink stale `$HOME/.meridian/coord.sock` sockets on startup. Setup
  Moments (ADR 0019), workspace Moments, local sync, and Deliveries capture
  only `/workspace` and never `/home/capsule` or `/run/meridian-session`.
  After a Docker upgrade the tag the Capsule ran before is removed without
  force, only while it still names the old container's image; Docker refuses
  to remove an image's only tag while any container still uses it.
- **Swap atomicity, queueing, and RBAC.** Automatic upgrades run only from
  `Paused` or a background idle reconciler pass (requiring no active Runs or
  terminals, Deliveries, Checks, active Thread turns or pending operator
  prompts, active/starting subagents, or unread lead wakes, and for a `Ready`
  Capsule no recorded activity such as a preview request in the last 15
  minutes) — never synchronously inside a Thread send. Incoming Thread sends, subagent reports, and Routine wakes
  arriving during `Maintenance = "upgrading"` buffer in their durable queues
  until the swap finishes. Docker creates the replacement container under a
  temporary name (`<name>-upgrade`), stops the old container, verifies the
  replacement (Paused Capsules included), and rolls back by restarting the
  untouched old container on boot failure. The names swap through
  `<name>-previous` so some container always holds the Capsule's name. Only
  one `capsuled` may run on a Capsule's volumes: the reconciler skips Capsules
  in `upgrading` maintenance, and after a failure or a daemon restart
  mid-upgrade the provider removes leftover `-upgrade` / `-previous`
  containers before anything restarts the runtime; a runtime it cannot settle
  fails the Capsule. On Kubernetes Agent Sandbox (including gVisor and Kata microVMs),
  replacing the Pod via `Sandbox.Spec.OperatingMode` (`Suspended` → `Running`)
  preserves PVCs and requires no additional RBAC beyond `sandboxes: update`.
  The upgrade path skips the `Prepare` / staged-preparation RPC entirely so a
  digest mismatch in `.meridian-setup-complete` never reruns setup over
  `/workspace`. On microVMs, the Kata guest kernel remains an operator-managed
  node artifact outside Meridian's image upgrade path.

### Agent Sandbox pod-network transport (ADR 0065)

Kubernetes port-forward connects to `localhost` in the pod's network
namespace on the host, which a Kata guest is not in, so it cannot reach
`capsuled` on the `microvm` class. An in-cluster control plane therefore
reaches `capsuled` directly on the pod IP. This puts a listener on the pod
network, with these controls:

- **Authentication before parsing.** `capsuled` serves the protocol on
  `:7778` with TLS 1.3 only and requires a client certificate verified
  against a pool holding exactly one certificate. A peer without it fails the
  handshake before any HTTP is read. The bearer token is still required on
  every request. TLS settings are all-or-nothing; there is no TLS mode without
  client verification, and the plaintext listener stays on `127.0.0.1:7777`.
- **Per-Capsule keys, client key kept out of the pod.** `meridiand` generates
  an ECDSA P-256 server pair and client pair for each Sandbox and stores them
  in one immutable Secret, `<sandbox>-tls`, owned by the Sandbox and
  ownership-checked like the token Secret. The Pod's read-only projection
  includes the server pair and client certificate, never `client.key`.
  `meridiand` reads the client key through the Kubernetes API per operation
  and keeps no key material in its data directory or database. ADR 0065 made
  the certificates expire an hour after the Sandbox's first shutdown time,
  about `TTL + 1h`. ADR 0079 makes the shutdown time an idle lifetime that
  activity extends, so new certificates are valid for 365 days. That is a
  longer window for a leaked key, but the key opens only that one Sandbox's
  listener under its pinned name, and the Secret is immutable, single-Capsule
  scoped, and deleted with the Sandbox. Lifetime extensions never set the
  shutdown time later than the earliest certificate expiry minus one hour, so
  no Sandbox lives on unreachable behind an expired certificate. A Sandbox
  whose Secret predates ADR 0079 keeps its original deadline.
- **Pinning, not addressing, identifies the Capsule.** The client trusts only
  that Capsule's server certificate, under the unresolvable name
  `<sandbox>.capsule.meridian.invalid`, with standard verification and no
  `InsecureSkipVerify` or custom callback. If a pod IP is reused by another
  workload or Capsule, the handshake fails before the token is sent.
- **Network policy as defense in depth.** The chart's Capsule NetworkPolicy
  admits only the control-plane pod, and only on TCP 7778; the control plane
  gains egress to Capsule pods on that port. With NetworkPolicy disabled or
  not enforced, mutual TLS and the token still gate every connection, but any
  pod can reach the handshake. The `microvm` validation requires an enforcing
  CNI and checks that another Capsule's connection to 7778 is dropped.
- **Transport is explicit per Capsule.** The Sandbox annotation
  `meridian.orloj.io/transport` records `pod-mtls` or `port-forward` and is
  checked with the other ownership markers; an unknown value fails closed.
  An out-of-cluster daemon keeps port-forward and refuses to start with the
  `microvm` class. A Sandbox created before ADR 0065 keeps port-forward until
  an official-pack image upgrade moves it, creating its TLS Secret first.

Residual risks:

- Processes in a Capsule can read that Capsule's server key, as they can
  already read its token. The TLS layer protects the network path and
  pod-IP reuse, not a Capsule from its own code; a compromised Capsule still
  cannot reach or pose as another Capsule.
- Cluster administrators, node agents, etcd, and principals with Secret read
  access in the namespace can recover the key material, as with the token. A
  compromised node can observe or alter the Capsules it runs.
- The pod-network listener exposes Go's TLS 1.3 handshake to whatever the
  NetworkPolicy admits. That surface is smaller than port-forward's
  dependency on API server, kubelet, and runtime streaming, but it is new.
- None of this supports untrusted multi-tenancy; ADR 0010's bar is unchanged.

### Auto-approved in-Capsule tool permissions (ADR 0068)

`UserProfile.CapsuleAutoApproveTools` defaults to on so lead and subagent
Capsules do not block on per-command and per-edit harness permission prompts.
Controls and boundaries:

- **Capsule remains the isolation boundary.** Auto-approval applies only to
  tool execution inside the Capsule; it never grants a host Docker socket,
  host filesystem access, cross-Capsule access, or the operator's personal
  standing credentials.
- **Control-plane operator gates stay manual.** Delivery push/PR approval
  (exact tree), Project note proposals, subagent spawn approval (when
  "Approve each spawn" is enabled), and agent questions/input prompts
  (`input_request`, and `permission_request` with kind `question`, `select`,
  or `confirm`) are never auto-approved.
- **Fail closed on ambiguity or delivery failure.** If a `permission_request`
  offers no recognized allow option, or sending `permission_response` to the
  Capsule fails, the request is persisted normally for the operator.
- **Operator override is immediate and audited.** Turning off
  **Auto-approve in-Capsule tool permissions** in **Settings → General**
  restores manual per-tool approval prompts without restarting Capsules and
  writes a `profile.tool_approval` audit record.

Residual risks:

- A prompt-injected agent inside a Capsule can run shell commands and edit
  workspace files without waiting for a per-tool operator click. When
  **Give Capsules a GitHub App token** (ADR 0061) is also enabled, the agent
  can invoke `gh` and HTTPS `git push` against that Capsule's single
  repository using the one-hour installation token without a per-command
  prompt. Operators who want to inspect every command before execution can
  turn off **Auto-approve in-Capsule tool permissions** and/or
  **Give Capsules a GitHub App token** under **Settings → General**.

### Closed-loop subagent pull requests (ADR 0070)

`meridiand` wakes idle subagent Capsules and their standing leads from GitHub
PR signals on open subagent PRs: CI failures, PR review comments, merge
conflicts, and terminal merge/close transitions. Controls and boundaries:

- **No auto-merge.** Meridian never merges a PR or pushes directly to a default
  branch; merging remains human-initiated on GitHub.
- **Collaborator authorization before untrusted review text enters a Capsule.**
  Before any PR review or comment is delivered to a subagent, `meridiand`
  queries the author's GitHub repository permission and accepts only `admin`,
  `maintain`, or `write`. Bot accounts (including every one of the Station's GitHub Apps)
  and permission lookup errors fail closed, are recorded as ignored by ID only,
  and write a denied `subagent_pr.review_wake` audit record without exposing
  comment text to any agent.
- **Prompt framing and encrypted-only storage.** CI tails and PR review bodies
  are sanitized, secret-redacted, size-capped, and wrapped as external GitHub
  input inside encrypted Thread transcripts (`from_pr_review` / `from_pr_event`
  provenance). Plaintext SQLite tables (`remote_ci_pr_feedback`), events, audit
  records, and notifications store IDs and outcomes only—never comment text or
  usernames.
- **Bounded unattended spend and immediate stop.** CI rework uses the Project's
  `maxReworkAttempts` budget; PR review wakes are capped at 5 per PR and
  conflict rebases at 3 per PR (at most once per base SHA). All closed-loop
  wakes require an active link, a usable `CoordinationGrant` (respecting ADR
  0059's `unattendedLimit` and revocation), and halt immediately when **Stop
  auto-fix** is set.
- **Safe post-merge cleanup.** Only unpromoted, idle subagents whose PR reached
  `merged` are eligible for automatic archival and Capsule deletion; encrypted
  Thread history is preserved.

Residual risks:

- A compromised or malicious repository collaborator with write+ permission can
  inject prompt instructions via a PR review comment into a subagent Capsule.
  The Capsule isolation boundary, one-repository short-lived GitHub App token,
  wake caps, and lack of merge authority bound the blast radius.
- CI check summaries and annotations are untrusted output from the repository's
  CI workflows; a compromised workflow could steer a subagent during CI rework
  within its single-repository Capsule boundary. Operators can disable Project
  auto-rework or click **Stop auto-fix** on any Capsule.

### Standing lead work queues (ADR 0071)

A standing lead may hold one bounded work queue driven by pull request merges
(ADR 0071). Controls and boundaries:

- **No bypass of grant or unattended budgets.** Queue advancement never
  updates `coordination_grants.last_operator_at`. When a grant lapses past
  `unattendedLimit`, is revoked, hits its rolling 24-hour spawn cap, or hits
  `--max-live-capsules`, queue dispatch stops. Effective concurrency is always
  `min(queue.maxConcurrent, grant.maxLiveCapsules)`.
- **Human-only merge gate and failure circuit breaker.** Meridian never merges
  pull requests; items advance to `done` automatically only after a human
  merges the pull request on GitHub. Repeated failures pause the queue
  automatically after `failurePauseThreshold` consecutive failed items and
  surface the lead in **Needs you** so a broken repository cannot burn budget.
- **Hostile lead queue additions.** A prompt-injected lead can call
  `meridian_queue_add`, so lead additions are bounded by a rolling per-grant
  rate limit (32 per hour), queue size caps (at most 32 non-terminal items,
  64 total), single-line title sanitization, prompt size limits (64 KiB),
  and cycle rejection on `afterItemId`. Lead-added items record `createdBy =
  "lead"` and remain subject to `spawnApproval`, `maxConcurrent`,
  `unattendedLimit`, and operator pause.
- **Encrypted prompts and content-free metadata.** Item prompts, optional
  issue references, and harness/model overrides are sealed at rest with
  AES-256-GCM under the installation key (AAD bound to item ID and Project
  ID). Audit events and board summaries emit only identifiers, counts, and
  state codes—never titles or prompts. Queue rows purge with their Project
  and follow departed-member ownership transfer rules.

Residual risks:

- A prompt-injected lead that still has unattended time remaining on an
  active, unpaused queue with `spawnApproval = "auto"` could enqueue and
  dispatch follow-up tasks up to the grant's existing rolling 24-hour spawn
  cap and `unattendedLimit`. Operators who want manual approval before each
  queued task spawns can enable `spawnApproval = "operator"` or pause the
  queue while brainstorming.

### Ephemeral Station MCP servers (ADR 0075)

An operator can register MCP servers that meridiand runs as short-lived
containers. The catalog is cached, so a Capsule's `initialize` and
`tools/list` do not start a container. A tool call wakes one container for
that owner and Project (or that Capsule, when the idle timeout is the
Capsule's lifetime). Controls and boundaries:

- **Credentials stay on the Station.** Env and mount-path secrets are sealed
  with the installation KEK and associated data bound to the owner, the server
  id, and the server name. They are injected only into the MCP container.
  File secrets are `0400` files in a `0700` directory and are removed when the
  container stops or fails to start. The API, audit log, and events return
  key names, tool names, and outcomes, not values, arguments, or outputs.
- **The Capsule holds a lease, not the secret.** `/mcp-gateway/` authenticates
  a memory-only bearer bound to the owner, Capsule, Project, and pinned server
  ids. The lease is revoked when the Capsule pauses or is deleted. A renewed
  session is a new start and mints a new lease.
- **Station servers are not profile servers.** `--mcp-server` remains trusted
  for `meridian-coord` (ADR 0045). Station servers are registered with
  `Trusted: false` and still raise a harness permission prompt unless general
  auto-approve is on (ADR 0068). A hidden tool is omitted from `tools/list`
  and a direct call is rejected.
- **Containers are pinned and hardened.** A tag is resolved to `name@sha256:…`
  on save. Launch rejects any unpinned reference. Containers drop all
  capabilities, set `no-new-privileges`, use a read-only root filesystem, and
  do not receive a Docker socket or a Capsule workspace. Warm containers are
  not shared across users or Projects. `--max-warm-mcps` (default 16) and
  singleflight bound cold-start load.
- **Owner isolation.** Another user cannot read, authorize, or attach to the
  warm container. Project authorization is per owner. A departed-member
  transfer moves the server and re-seals the envelope for the new owner.

Residual risks:

- An MCP container can open outbound connections. That is required for the
  server to do its job, and it is also an egress path for a process that
  holds the operator's secret. It is not a Capsule and it is not a
  multi-tenant boundary.
- A prompt-injected agent inside a Capsule can invoke an allowed tool up to
  the harness permission prompt (or general auto-approve) and the tool's own
  authority. Hidden tools and the lease allowlist bound which servers it can
  name.
- Interactive OAuth for MCP providers and a Kubernetes runtime are not in
  this change. Phase 1 seals env vars and mount-path files and runs on Docker.

### Kubernetes MCP sandboxes, brokered OAuth, and lazy npx (ADR 0076)

Agent Sandbox Stations run the same ephemeral MCP servers as Docker. The
workload is a separate Sandbox from any Capsule. Controls and boundaries:

- **The RuntimeClass is the one ADR 0050 already verified.** MCP pods do not
  pick a different handler. They run as uid 65534, drop all capabilities,
  set `allowPrivilegeEscalation: false`, and use a read-only root filesystem
  with a bounded memory-backed `/tmp`. Images must be digest-pinned.
- **Secrets are a namespace Secret for that sandbox only.** The pod spec
  stores a key reference, not the value. The Secret is deleted on stop and
  on a failed start. Capsule pods do not mount it. The chart's extra RBAC is
  `list` on sandboxes, `get` on pods, and `create` on `pods/attach`.
  Secrets stay create, get, and delete. `pods/exec` is not granted. A
  Secret's owner reference drops it when the controller deletes the Sandbox.
- **Egress is a separate NetworkPolicy.** Pods labeled
  `meridian.orloj.io/role: mcp` may reach DNS and the CIDRs in
  `networkPolicy.mcpEgressCIDRs`. The default list is empty, so they have
  DNS only. They have no ingress rule and are not granted Capsule or
  API-server selectors. Standby warm-pool pods (`role: mcp-warm`) have a
  policy with no ingress and no egress rules.
- **Registry and token dials are not an SSRF path.** Image resolution and
  the OAuth token client do not follow redirects and refuse loopback,
  link-local, and private addresses, including the cloud metadata address.
- **Controller TTL cannot wedge a session.** `ShutdownTime` is the Station
  TTL. The idle reaper is the sliding timer. If the controller deletes the
  Sandbox at the TTL, the broker drops the warm entry and the next call
  starts a new one.
- **OAuth refresh tokens stay on the Station.** They are sealed with the
  installation KEK and associated data bound to the owner, the server id, and
  the server name. Spawn injects only a short-lived access token into that
  MCP workload. The API, audit log, callback page, and Capsule do not receive
  the refresh token, the access token, or the authorization code. A provider
  refusal is `needs_reconnect` and later spawns do not inject a token. A
  transport failure leaves the grant connected. Disconnect and a new connect
  stop the warm sandbox. The redirect for a non-loopback daemon is the
  configured public URL.
- **The lazy npx wrapper is inside the Capsule and off by default.** It
  applies only when the Project opts in, and only to imported npx servers
  with no env, headers, or URL. A fresh catalog answers `tools/list` without
  a process. A tool call starts npx. A missing or stale catalog starts npx
  directly. The wrapper does not hold Station credentials. A hostile
  workspace can read the npx process once it starts, which is the same
  boundary as running npx directly.

Residual risks:

- An MCP sandbox's egress is whatever CIDR the operator set. A wide CIDR is
  an egress path for a process that holds the operator's secret. It is not a
  Capsule and it is not a multi-tenant boundary.
- Compromise of the control plane and the credential KEK reveals an MCP OAuth
  refresh token, as with other sealed credentials.
- Kubernetes does not expose a portable per-pod PID limit. `podPidsLimit`
  remains an operator setting. The sandbox does not read the image's
  configured user; it always runs as uid 65534.

### Ephemeral companion services (ADR 0077)

Projects may declare ephemeral backing services (`postgres`, `redis`, `minio`,
or `custom`) that `meridiand` runs alongside each Capsule and tears down when
the Capsule pauses, seals, or is deleted. Controls and boundaries:

- **Zero Docker socket and no DinD.** `meridiand` owns companion container and
  sidecar lifecycle on the Station. Capsules never receive a container runtime
  socket or cluster credentials.
- **Network isolation and zero host ports.** On Docker, companion service
  containers attach only to a per-Capsule `internal: true` bridge network
  (`meridian-<hash>-services`) with zero published host ports and zero internet
  egress; other Capsules cannot resolve or reach them. On Kubernetes, companion
  services run as native sidecar `initContainers` (`restartPolicy: Always`)
  inside the Capsule's own `Sandbox` Pod with `HostAliases` mapping `127.0.0.1`
  to declared service names, inheriting the Capsule's verified `RuntimeClass`
  (ADR 0050), `automountServiceAccountToken: false`, and Pod `NetworkPolicy`.
- **Digest pinning and registry SSRF protection.** Service image tags are
  resolved on save via `ResolveImage` (Docker) or `resolveRegistryDigest` with
  `dialpolicy.PublicClient()` (Kubernetes, refusing loopback, link-local,
  private addresses, and redirects). Companion containers launch strictly from
  immutable `name@sha256:…` digests.
- **Hardening, resource caps, and port collision prevention.** Every companion
  container runs non-root (`70:70` for Postgres, `999:999` for Redis,
  `65534:65534` for MinIO/custom; a custom Docker image keeps its own user
  only when it is a numeric non-zero UID and GID, since a user name may map to
  UID 0), drops all capabilities, sets `no-new-privileges`, uses a read-only
  root filesystem with bounded `noexec` data `tmpfs`/`EmptyDir`, and enforces
  memory (`64–2048` MiB), CPU, PID, per-Project (`--max-capsule-services`,
  default 4), and, on Docker, Station-wide (`--max-companion-containers`,
  default 32, checked under one lock with the starts it admits) caps. On
  Kubernetes the Station-wide cap is the operator's namespace quota. Declared
  ports must be unique per Project and per Capsule, in `1024–65535`, and cannot
  collide with `capsuled` (`7777`, `7778`); presets listen on the declared port.
  Reserved service ports are excluded from `capsuled`'s preview port discovery.
- **Capsule environment injection.** Service variables reach Capsule
  processes underneath harness secrets and setup, Git, and gateway variables,
  never over them. `meridiand` and `capsuled` both refuse `MERIDIAN_*` (any
  case) and loader, shell, path, proxy, TLS trust, Docker, and Git variables,
  and service names whose derived variable prefix falls in those families.
- **Readiness probes.** `capsuled` probes only a service-name label on a
  non-capsuled port, never an IP address, FQDN, or URL text, and without any
  ambient HTTP proxy, so the probe endpoint cannot be turned into an SSRF.
- **Ephemeral credentials and redaction.** Random per-Capsule service passwords
  and custom secret env vars are sealed at rest with AES-256-GCM under the
  installation KEK (AAD bound to project/capsule, service id, and name) and
  never stored plaintext in SQLite, never written into `/workspace`, never
  included in Moments, and never returned by API or audit records. Without the
  installation key, pinning and launching fail closed instead of starting a
  service with an empty password, and `meridiand` will not create a new key
  while sealed service rows exist. A truncated or corrupt envelope fails to
  open rather than panicking. Startup failure diagnostics are redacted and
  bounded before persistence or display.
- **Owner scoping.** Project and Capsule services enforce ADR 0046 owner
  scoping through the scoped store; another member cannot read, mutate, or
  reset a service belonging to someone else's Project or Capsule.

Residual risks:

- A hostile Capsule can connect to its own companion services and exhaust their
  bounded `tmpfs` or memory limit, crashing only that Capsule's own companion
  containers without affecting other Capsules or host storage.
- On Kubernetes, companion sidecars share the Capsule Pod's network namespace
  and egress policy, so a custom companion image on Kubernetes has the same
  egress as the Capsule itself. Operators who want stricter image trust should
  use the built-in presets or review custom image digests before pinning them.

### Ephemeral VM screen and proof-of-work artifacts (ADR 0078)

An operator or agent may wake a throwaway `meridian-screen` browser workload
bound 1:1 to one Capsule, watch or take over its framebuffer via noVNC, drive
Chromium via the built-in `meridian-browser` MCP server, and capture bounded
PNG/WebP/WebM proof-of-work artifacts. The screen, the pages it renders, and
everything they send are hostile. Controls and boundaries:

- **Scale-to-zero, hardened, non-root execution.** Zero screens run at rest.
  `meridian-screen` is built from digest-pinned bases and runs as
  `10002:10002` with `CapDrop: ALL`, `no-new-privileges`, `ReadonlyRootfs`,
  RuntimeDefault seccomp, bounded tmpfs (`/tmp`, `/home/screen`, `/dev/shm`
  256 MiB), memory (`1.5 GiB`), CPU (`2`), PIDs (`256`), and the Station-wide
  `--max-warm-screens` cap (default 4), with no workspace mount, no service
  account token, no Docker socket, and no Meridian credential in its
  environment (`meridian-screend` also unsets every `MERIDIAN_*` variable and
  gives its children a minimal environment). An init process reaps zombies.
  On Kubernetes, screen sandboxes use the verified `RuntimeClass` (ADR 0050).
- **Chromium runs with `--no-sandbox`.** Its namespace sandbox needs
  privileges the workload refuses; the workload is the sandbox. A renderer
  compromise therefore reaches the whole screen workload, which holds only
  what the browser itself already sees (the Capsule's preview pages and any
  public pages), its own per-screen TLS material on Kubernetes, and its
  tunnel.
- **One meridiand-initiated tunnel; no listener for the screen to reach.**
  On Docker the container has network mode `none` and the tunnel runs over
  its attached stdio. On Kubernetes `meridiand` dials the pod its Sandbox
  controls (`IsControlledBy` plus labels) on TCP `7790` with mutual TLS pinned
  to a per-screen certificate whose client key never leaves `meridiand`; the
  `-screen` NetworkPolicy admits only the control plane on `7790` and denies
  all screen egress, DNS included. The stream's origin authenticates it: no
  bearer token, bridge URL, or preview token exists for the screen to steal or
  replay. Streams are capped per screen, and closing the tunnel ends every
  preview WebSocket and CONNECT tunnel that crossed it.
- **One browser proxy for all traffic.** Chromium sends every request,
  loopback included (`--proxy-bypass-list=<-loopback>`), to
  `meridian-screend`'s proxy. A loopback target in any spelling, including
  hexadecimal IPv4 (`0x7f000001`, `0x7f.0.0.1`), reaches only a
  forwarded Capsule preview port; DevTools (`9222`), the proxy, `7777`/`7778`,
  ports below `1024`, and unforwarded ports are refused, whichever tab, frame,
  or script asked. Xvnc serves RFB on a Unix socket only, so no TCP listener
  exposes the framebuffer. WebRTC is limited to proxied connections.
- **Server-side RFB view-vs-control enforcement.** Live streaming
  authenticates with 30-second, single-use, SHA-256-digest-backed WebSocket
  tickets bound to `{Principal, CapsuleID, Mode}`, origin validation, owner
  auth (ADR 0046), and an exclusive `control` lock (with up to 4 `view`
  viewers). In `view` mode `meridian-screend` requires the RFB 3.8 handshake
  with security type None, forces a shared session, strips pseudo-encodings
  that would make the client send unframed messages, drops `KeyEvent`,
  `PointerEvent`, `ClientCutText`, and `SetDesktopSize`, and closes the
  session on anything else, so a tampered client cannot downgrade the
  protocol or desynchronize the filter to inject input.
- **Revocation.** Screens and their viewers stop immediately on Capsule
  Pause, Seal, or Delete, Project deletion, subagent removal, Sleep, and member
  disable (ADR 0046). A screen's egress, owner, and resource are fixed at
  start, re-read before the screen becomes warm, and re-checked whenever it
  is used; a Project settings change stops screens the new settings no longer
  permit. A start that is stopped while it runs closes what it created
  instead of becoming warm, and one caller leaving does not abort another
  caller's start. A closed tunnel is dropped immediately, so a crashed or
  expired screen cannot stay warm.
- **Cookie and redirect confinement.** `capsuled`'s
  `/v1/screen-preview/{port}/{path...}` is reachable only through `meridiand`,
  only for the tunnel's own Capsule, on discovered loopback ports `>= 1024`
  excluding `7777`, `7778`, and reserved companion ports. Paths are validated
  on their escaped form (no dot segments, encoded or behind an encoded slash),
  bodies and WebSocket messages are capped at 16 MiB, and redirects are never
  followed. `capsuled` drops the supervisor's `Authorization` before calling
  an app; a page's own `Authorization` crosses separately and is restored only
  on the app request, so the supervisor token never reaches a dev server.
  Cookies, redirects, and WebSockets stay inside the throwaway browser and
  never touch the operator's host browser.
- **SSRF-guarded egress (`public` vs `capsule_only`).** In `public` mode,
  public requests cross the tunnel to `meridiand`'s egress proxy, which admits
  ports 80 and 443 only, checks every resolved address with
  `internal/dialpolicy.Blocked(...)` at dial time (loopback, RFC 1918,
  link-local and metadata, CGNAT), never follows redirects, bounds bodies,
  and limits CONNECT tunnels in time and to their stream's life. In
  `capsule_only` mode the screen's proxy refuses public requests and
  `meridiand` refuses its egress streams. An unknown egress setting fails
  closed to `capsule_only`.
- **Untrusted, reserved MCP boundary.** `meridian-browser` is registered with
  `Trusted: false` (ADR 0045 / ADR 0075) and never bypasses harness permission
  prompts unless general auto-approve (ADR 0068) is enabled. Its name is
  reserved, so a member's own server cannot shadow it or be shadowed by it.
  Tool errors reach the agent as bounded Meridian messages or generic
  failures, never internal transport detail.
- **Proof-of-work media validation and safe serving.** Captured media are
  bounded (`4 MiB` PNG/WebP, `15 MiB` / `60s` WebM, `32` items and `64 MiB` per
  Capsule, re-checked in the insert transaction), verified against strict
  headers (PNG `IHDR`, WebP `VP8`, EBML `DocType` `webm`; SVG, HTML, Matroska,
  and truncated headers fail), stored in `internal/artifacts` CAS with
  unreferenced-blob GC ordered against publishers so a shared blob is never
  collected under a new row, and served to the owner only, with `Range`
  support, `Content-Security-Policy: default-src 'none'`,
  `X-Content-Type-Options: nosniff`, and `Cache-Control: private, no-store`.
  The Web UI admits media only from its own origin (`media-src 'self'`) and
  only from the Capsule's own media endpoint, and shows captions, URL paths,
  current URLs, and errors as control-stripped inert text.

Residual risks:

- In `public` egress mode, a prompt-injected agent driving `meridian-browser`
  can browse public websites or exfiltrate workspace text pasted into a public
  web form, subject to harness permission prompts (or auto-approve). Projects
  that require strict preview-only browsing should set `screenEgress` to
  `capsule_only`. On Kubernetes, `networkPolicy.screenEgressCIDRs` scopes the
  control plane's own egress for this traffic.
- A hostile page can exploit the unsandboxed Chromium and take over the
  screen workload. It then holds the screen's tunnel and can do what the
  browser could already do there: request its Capsule's preview ports and,
  in `public` mode, public HTTP(S) through the egress proxy. It cannot reach
  another Capsule, another screen, `meridiand`'s listeners, the host, or any
  Meridian credential, and the workload is discarded on idle timeout or
  Capsule teardown.
- A preview app reached through the screen sees the browser's cookies and
  `Authorization` for that app. That is the point of the screen; it is why
  those values never leave the throwaway browser.
