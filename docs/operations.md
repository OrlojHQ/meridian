# Release and operations

## Supported deployment scope

Meridian's release profile is **self-hosted operation**: one person in
single-user mode, or one team in team mode (see "Team mode" below), with each
member's work private to them. Team mode is not hostile multi-tenancy: with a
container provider, teammates' Capsules share a kernel. Hosted hostile
multi-tenancy is unsupported pending an external security review
and a separately validated hardened runtime deployment. Docker is a
trusted-local boundary: a Capsule or container-runtime escape can compromise the
host. Agent Sandbox schedules pods but is not itself an isolation boundary;
hostile workloads require an independently validated gVisor or Kata
`RuntimeClass`, dedicated infrastructure where appropriate, storage and network
policy, admission controls, and external review.

The REST and SSE API requires a credential: the installation bearer token in
single-user mode, or a member's session or personal access token in team mode.
Health/readiness, static UI assets, the authentication mode, the OIDC sign-in
redirect and callback, scoped PTY ticket redemption, and scoped preview URL
redemption do not require one. Prometheus remains unauthenticated. The
API defaults to literal loopback; a non-loopback bind additionally requires
`--allow-non-loopback-listen`. Metrics is disabled by default and rejects a
non-loopback bind unless `--allow-unsafe-metrics-listen` is explicitly set.

## Verify a release

Download an archive, its `.sigstore.json` bundle, `checksums.txt`, and the
corresponding SBOM from the same GitHub release. Set `VERSION` without a leading
`v` and select the archive for the host:

```console
VERSION=0.1.0
ARCHIVE="meridian_${VERSION}_macOS_arm64.tar.gz"
sha256sum -c checksums.txt --ignore-missing
cosign verify-blob \
  --bundle "${ARCHIVE}.sigstore.json" \
  --certificate-identity "https://github.com/OrlojHQ/meridian/.github/workflows/release.yml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "${ARCHIVE}"
gh attestation verify "${ARCHIVE}" --repo OrlojHQ/meridian
syft scan "sbom:${ARCHIVE}.spdx.json"
```

On macOS, replace `sha256sum` with:

```console
grep "  ${ARCHIVE}$" checksums.txt | shasum -a 256 -c -
```

The desktop app is attached to the same release and listed in `checksums.txt`.
The macOS file is `meridian-desktop_${VERSION}_macOS_universal.dmg` (a
universal disk image) plus a zip of `Meridian.app`. The Linux file is
`meridian-desktop_${VERSION}_linux_amd64.deb`. Its package name is
`meridian-desktop` (`sudo apt remove meridian-desktop`). The package installs
`/usr/bin/meridian-desktop` and a private Station binary named
`meridian-desktop-gateway`. It does not install `/usr/bin/meridian` or
`/usr/bin/meridiand`, so it can sit beside a separate CLI install. The desktop archives have a `.spdx.json` SBOM
and a `.sigstore.json` bundle signed by this same workflow. Verify them with
the commands above. The build is unsigned until Apple signing secrets are
configured; verification here is the release signature, not an Apple
Developer ID signature.

With Homebrew on macOS, `brew install --cask orlojhq/tap/meridian-desktop`
installs that disk image and clears `com.apple.quarantine`. Without Homebrew:

```console
curl -fsSL https://raw.githubusercontent.com/OrlojHQ/meridian/main/scripts/install-desktop.sh | sh
```

`scripts/install-desktop.sh` is also uploaded to each stable release as
`install-desktop.sh`, with a `.sigstore.json` bundle, a provenance
attestation, and a line in `checksums.txt`. Verify that copy with the
commands above, using `ARCHIVE=install-desktop.sh` and skipping the SBOM
step, before running it. It downloads the desktop archive for this machine,
refuses a checksum mismatch, and installs it. The checksum comes from the
same release, so it catches a damaged download; verify `checksums.txt` with
Cosign as above to check where it came from. On macOS the target is
`/Applications` when that directory is writable, otherwise `~/Applications`,
and the script runs `xattr -dr com.apple.quarantine` on `Meridian.app`. On
Linux amd64 it installs the `.deb` with `sudo apt install`. `--cli` installs
the `meridian` and `meridiand` binaries instead. A direct download needs the
same quarantine clearance, or a right-click Open:

```console
xattr -dr com.apple.quarantine /Applications/Meridian.app
```

### Desktop app beside an existing meridiand

"Local" in the desktop app first checks `127.0.0.1:8080`. A ready
Meridian there is used as it is, and the app does not start a second daemon;
Quit leaves it running. Only when nothing answers does the app start its
bundled `meridian-desktop-gateway`, which uses the same default data directory
as the `meridian` formula and a binary install. The data-directory lease (see
"One owner per data directory") keeps the two from opening it at once, so a
mismatch fails closed instead of corrupting data. The cases worth knowing:

- **The running meridiand is older than the app.** The window shows that
  daemon's UI, which has no desktop alerts, Station control, or update
  notice. The shell detects this and shows a banner asking for an upgrade
  (`brew upgrade meridian`, or the curl installer with `--cli`). The tray's
  Station… item still opens the picker.
- **The bundled Station upgraded the database.** If the app's bundled daemon
  ran while the formula's was stopped and the app is newer, it migrates the
  database. An older `meridiand` then refuses to start with "database schema
  version N is newer than supported", and `brew services` restarts it in a
  loop until you run `brew upgrade meridian`. The reverse, an app older than
  the data, makes the picker say to update the app.
- **A meridiand listening somewhere other than 8080.** The app finds nothing
  on 8080 and its bundled Station cannot take the data-directory lease. The
  picker says another Meridian is using this computer's data; choose Another
  Station and enter its address, such as `http://127.0.0.1:9090`.
- **The app started first.** While the bundled Station holds 8080 and the
  lease, `brew services start meridian` cannot start and launchd retries it,
  logging to `/opt/homebrew/var/log/meridiand.log`. Quit the app and the
  formula's daemon takes over; the app reuses it on the next launch.

Keep `meridian` and `meridian-desktop` on the same release to avoid all of
these.

## Desktop updater signing

The desktop app verifies a self-update with a Tauri updater key. That key is
not an Apple certificate and is not created by this repository. Generate it
on a machine you trust, from `desktop/` after `bun install`:

```console
bun run tauri signer generate -w "$HOME/meridian-updater.key"
```

The command asks for a password and writes the private key to
`$HOME/meridian-updater.key` and the public key to
`$HOME/meridian-updater.key.pub`. It also prints both. Do not commit the
private key, do not paste it into a pull request, and do not pass it on a
command line. Put the secrets on `OrlojHQ/meridian`:

- `TAURI_SIGNING_PRIVATE_KEY`: the contents of `meridian-updater.key` (the
  base64-encoded private key, including its comment line)
- `TAURI_SIGNING_PRIVATE_KEY_PASSWORD`: the password you chose

Copy the public key string from `meridian-updater.key.pub` into
`plugins.updater.pubkey` in `desktop/src-tauri/tauri.conf.json` and commit
that change. Keep an offline backup of the private key and its password: an
app that has the public key accepts only updates signed by that key, so
losing it means those installs have to be updated by hand.

Every stable tag publishes `latest.json`, which the app reads from
`https://github.com/OrlojHQ/meridian/releases/latest/download/latest.json`
on launch, every four hours while it runs, and after a wake. It lists
`meridian-desktop_<version>_macOS_universal.app.tar.gz` for both macOS
architectures and the `.deb` for `linux-x86_64`, and it is written only after
both desktop jobs finish. With the private-key secret, each listed file is
signed with `--app-version`, its `.sig` is uploaded, and the app is built
with `requireSignedVersion`, so a manifest cannot pair a new version number
with an older archive. Without the secret the signatures are empty: Homebrew
and Linux installs still see the new version and its upgrade command, and a
macOS app with the public key refuses to install the unsigned archive. Until
the public key is in the app, macOS installs show the curl command instead of
Update & restart. Release candidates (`v*-*` tags) do not build desktop
artifacts or a manifest.

Verify release images by digest, never by an unverified mutable tag:

```console
cosign verify \
  --certificate-identity "https://github.com/OrlojHQ/meridian/.github/workflows/release.yml@refs/tags/v${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "ghcr.io/orlojhq/meridiand:v${VERSION}"
docker buildx imagetools inspect "ghcr.io/orlojhq/meridiand:v${VERSION}"
```

Official harness packs are published on the same tag as
`ghcr.io/orlojhq/meridian-capsule`. Verify each pack the same way:

```console
for pack in opencode pi claude codex dsh agy; do
  cosign verify \
    --certificate-identity "https://github.com/OrlojHQ/meridian/.github/workflows/release.yml@refs/tags/v${VERSION}" \
    --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
    "ghcr.io/orlojhq/meridian-capsule-${pack}:v${VERSION}"
  docker buildx imagetools inspect \
    "ghcr.io/orlojhq/meridian-capsule-${pack}:v${VERSION}"
done
```

The daemon catalog advertises these registry-qualified tags, and Docker
freezes `sha256` at Capsule create. A released `meridiand` defaults to its own
release tag and pulls a missing registry image on first Capsule create.
Publishing pack images is not a hosted Capsule service.

Official packs follow the daemon's release (ADR 0041). A Project that applied
`codex` on 0.4.0 stores the `v0.4.0` reference, but after upgrading to 0.4.1
its new Capsules use `v0.4.1`. Existing Capsules keep the image they were
created with, and the web UI marks one built on an older release. To keep a
specific pack, apply it by digest
(`meridian project apply-harness PROJECT_ID codex=ghcr.io/orlojhq/meridian-capsule-codex@sha256:...`)
or under a custom tag; those references are used exactly as stored.

The release workflow is tag-only and uses GitHub OIDC keyless signing and
GitHub build provenance. It creates the release as a draft. For a stable tag,
after every job has succeeded, including the desktop jobs and the update
manifest, the workflow publishes that draft as the latest release when the tag
matches the chart `appVersion` and `CHANGELOG.md` has a section for that
version. A prerelease tag stays a draft. A failed or partial run is not
published. Tool downloads, registry logins and pushes, and `curl` or `gh`
downloads retry up to three times with a short backoff. A release job that
still fails with one of those transient errors, or a macOS job that no runner
accepted, is rerun up to three attempts in total. Test and compile failures
are not rerun. A signature proves workflow identity and artifact integrity,
not code safety or runtime isolation.

## Binary installation

Extract a verified archive into a new directory and install the client and
daemon with root-owned, non-writable permissions:

```console
tar -xzf "$ARCHIVE"
install -m 0755 meridian "$HOME/.local/bin/meridian"
install -m 0755 meridiand "$HOME/.local/bin/meridiand"
meridian --version
meridiand --version
```

`capsuled` is distributed only for Linux and normally runs in the Capsule image.
Run `meridiand` as a dedicated OS user with a mode-0700 data directory. The
default API and preview listeners are loopback-only:

```console
install -d -m 0700 "$HOME/.local/state/meridian"
meridiand --provider=docker \
  --data-dir="$HOME/.local/state/meridian" \
  --metrics-listen=127.0.0.1:9090
```

`docker` is the default provider, and `meridiand` exits at startup if it cannot
reach Docker. `--provider=agentsandbox` selects Kubernetes Agent Sandbox.

Startup atomically creates the structured-transcript installation key at
`<data-dir>/transcript-keys/installation.key` in a mode-0700 directory with a
mode-0600 file. `--transcript-key-file` selects a separately managed location.

The credential broker uses an independent AES-256-GCM installation key at
`<data-dir>/secret-keys/installation.key`, with the same 0700/0600 ownership
requirements. `--secret-key-file` selects a separately managed location.
SQLite contains only authenticated ciphertext envelopes. If ciphertext exists
and this key is absent, startup does not silently generate a replacement.
The path must be a real restrictive directory and regular file, not a symlink.
Back up this key through a separate encrypted, access-controlled key-custody
process. Meridian backup intentionally never copies it.

Startup separately creates a 256-bit API token at
`<data-dir>/api-auth/installation.token`, also using a mode-0700 directory,
mode-0600 regular file, and atomic no-replace publication. `--api-token-file`
selects a separately managed restrictive path. This token is not the transcript
key and is not a Capsule supervisor token. The CLI reads it from `--token-file`,
then `MERIDIAN_TOKEN_FILE`, then the default local daemon path, and attaches it
as an HTTP bearer without printing it.

The embedded UI never puts the installation token in HTML, URLs,
localStorage/sessionStorage, or console output. Literal loopback UI access gets
a separate HttpOnly SameSite=Strict session cookie automatically.
Non-loopback users, such as a browser reaching a Station through Tailscale Serve
or another TLS proxy, are asked for the token on the first page they open and
enter it once; a bearer-authenticated same-origin bootstrap endpoint exchanges
it for that cookie and the form is cleared. Terminals then attach from that same
origin. The
cookie is Secure under HTTPS; plain HTTP cookie bootstrap is limited to verified
loopback source and Host addresses. Cookie-authenticated mutations additionally
require an exact same-origin `Origin`.

The session is a signed expiry, keyed from the installation token (ADR 0066).
It survives quitting the browser or desktop app, a desktop update, and a
`meridiand` restart. It ends after seven days without use; a session in use
is renewed. Rotating the installation token (replace the file under
`api-auth/` and restart) ends every browser session at once.

## Docker Compose (published images)

For one trusted local Docker host, `deploy/docker/compose.release.yaml` pulls
`ghcr.io/orlojhq/meridiand` and leaves Capsule images to the daemon. Set
`MERIDIAN_VERSION` to the same verified tag you checked above. Host networking
and the Docker socket are required; Capsules never receive the socket.

```console
export MERIDIAN_VERSION=v0.1.0
export MERIDIAN_DATA_DIR="$PWD/meridian-data"
mkdir -p "$MERIDIAN_DATA_DIR"
docker compose -f deploy/docker/compose.release.yaml up -d
```

The UI is `http://127.0.0.1:8080/ui/`. The installation token is created under
`$MERIDIAN_DATA_DIR/api-auth/`. The host `meridian` CLI still comes from the
release archive. Contributor Compose that builds from source is
`deploy/docker/compose.yaml`; see [Docker development](docker-development.md).

## Workspace export and Delivery operations

File browse, workspace export, Delivery inspection, and Delivery mutations use
the same installation authentication. Export streams with `Authorization`; no
API, provider, or supervisor token appears in its URL. A shared Capsule
maintenance lease serializes export, Moment capture, Seal, restore, and
Delivery, and active Runs block export and Delivery. Closing an export stream
releases its lease.

Delivery rows are durable and contain approval, expected Capsule version,
reviewed HEAD/tree, exact destination ref, bounded commit/PR metadata, result
commit/PR identity, state, and a bounded content-free failure. They contain no
token, diff, or source bytes. Startup resumes queued/committing/pushing/PR
states; an exact ref push is retry-safe and GitHub recovery first queries the
exact head/base pair to avoid duplicate pull requests.

Connect GitHub once instead of pasting a token per job (ADR 0051):

```console
meridian github connect
```

On a loopback single-user Station, when `gh` is signed in, this asks once
to use that login. The station finds `gh` even when it was started with a
short `PATH` (the desktop app, or `brew services`). `MERIDIAN_GH_PATH` or
`meridiand --gh-path` selects a binary. The command says when `gh` is
missing, not signed in, or unable to read its token, and which paths it
searched. The device code is the fallback only when a public OAuth client
id is configured.
A later check refreshes a host login from `gh` after it re-authenticates.
The device flow needs a
public OAuth client id (`meridiand --github-oauth-client-id` or
`MERIDIAN_GITHUB_OAUTH_CLIENT_ID`). That value is not a secret, and none is
built in. `meridian github connect --stdin` reads a token when neither `gh`
nor a client id is available. `meridian github status` and
`meridian github disconnect --confirm` show and remove the login.

A Project with no git secret uses that login for clone, push, and pull
requests. A named `git_https`, `git_push`, or `github_api` secret still wins
for that one purpose.

A GitHub App (ADR 0061) is separate from that login. Settings creates it
through GitHub's manifest flow and stores the private key on the Station.
A Station can hold one App per GitHub account, up to ten (ADR 0074), so a
user account and its organizations each get their own private App.
Capsules then receive a short-lived installation token for one repository.
[Setting up the App](github-app.md) covers the install, including All
repositories, and what to do when a repository is not covered.

Pushes go through the Station Git gateway (ADR 0054). After you approve a
push, the Capsule runs `git push` against `/git-gateway/` on the gateway
listener with a one-time capability for that exact commit and branch.
`meridiand` checks the push command, adds the push credential, and forwards
it to the source host. The credential never enters the Capsule. The gateway
shares the provider gateway's listener: the local listener on Docker, or the
`--provider-gateway-url` origin, which must route `/git-gateway/` to
`meridiand` the same way it routes `/provider-gateway/`.

Without a gateway (a remote or rootless Docker engine and no
`--provider-gateway-url`), pushes fail with a message that names the fix.
`meridiand --delivery-push=capsule` keeps the older in-Capsule push for that
installation. It sends the push credential into the Capsule, where any
process in the Capsule can read it during the push, and `meridiand` logs a
warning at startup.

Store purpose-scoped credentials through stdin:

```console
printf '%s' "$GIT_PUSH_TOKEN" | meridian secret put delivery_push \
  --purpose=git_push --username=git --stdin
printf '%s' "$GITHUB_TOKEN" | meridian secret put github_api \
  --purpose=github_api --stdin
```

Authorize only their names on the Project. Rotate or crypto-shred the secrets
after revoking them at the upstream provider. Ordinary logs, metrics, traces,
events, Delivery rows, archives, and API error envelopes must not contain their
plaintext.

Transcript encryption is an at-rest boundary. The local daemon necessarily
holds the installation key and decrypts explicit Thread reads for the local
user. It does not protect content from a compromised daemon, host, or principal
with access to the loopback API.

Optional tracing uses OTLP/HTTP and exports only fixed operation names and
bounded operational attributes:

```console
meridiand --otel-otlp-endpoint=127.0.0.1:4318 --otel-otlp-insecure
```

The current coverage includes HTTP, reconciliation, provider lifecycle,
startup recovery, Run transitions and event gaps, Moment capture size/duration,
PTY and preview sessions, cleanup/retry outcomes, and artifact failures and
retention. It does not emit repository names, IDs, prompts, paths, diffs,
terminal bytes, tokens, or arbitrary error text as metric labels or span
attributes.

## Docker installation

Pin the verified multi-platform image digest and mount a dedicated writable
directory. The image is non-root, shell-free, and compatible with a read-only
root filesystem. The daemon uses the Docker provider, so this example also
mounts the host Docker socket. For real Capsules on one Docker host, use
[Docker Compose](#docker-compose-published-images), which gives `meridiand`
the Docker socket and host networking:

```console
install -d -m 0700 "$PWD/meridian-data"
docker run --rm --name meridiand \
  --read-only --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  -p 127.0.0.1:8080:8080 \
  -v "$PWD/meridian-data:/var/lib/meridian" \
  -v /var/run/docker.sock:/var/run/docker.sock \
  "ghcr.io/orlojhq/meridiand@sha256:VERIFIED_DIGEST" \
  --provider=docker --listen=0.0.0.0:8080 --allow-non-loopback-listen \
  --preview-listen=127.0.0.1:8081 --data-dir=/var/lib/meridian
```

The Docker Capsule provider additionally requires controlled access by
`meridiand` to the host Docker daemon. Never mount the Docker socket into a
Capsule. A remote daemon requires mutually authenticated transport and an
equally trusted dedicated host.

## Helm installation

Install Agent Sandbox v0.5.6 and its CRDs/controller separately. Pin both image
digests, use one namespace, and set explicit API-server and model-provider
CIDRs. For hostile workloads, configure a validated gVisor/Kata `RuntimeClass`;
the chart does not install or certify one. Declaring
`agentSandbox.isolationClass` (ADR 0050) makes meridiand verify that
RuntimeClass's handler before every Capsule create and resume, and adds a
single-RuntimeClass `get` ClusterRole; see
[`docs/kubernetes-agentsandbox.md`](kubernetes-agentsandbox.md).

```console
helm upgrade --install meridian deploy/helm/meridian \
  --namespace meridian --create-namespace \
  --set image.repository=ghcr.io/orlojhq/meridiand \
  --set image.digest="sha256:VERIFIED_DAEMON_DIGEST" \
  --set capsuleImage.repository=ghcr.io/orlojhq/meridian-capsule \
  --set capsuleImage.tag=v0.1.0 \
  --set capsuleImage.digest="sha256:VERIFIED_CAPSULE_DIGEST" \
  --set agentSandbox.runtimeClassName=gvisor \
  --set agentSandbox.isolationClass=sandbox \
  --set-json 'networkPolicy.kubernetesAPIServerCIDRs=["192.0.2.10/32"]' \
  --set-json 'networkPolicy.providerEgressCIDRs=["192.0.2.1/32"]'
```

Set `capsuleImage.tag` to the verified release version even when pinning the
thin Capsule image by digest. The chart passes that tag as
`--official-pack-tag` so `GET /capabilities` advertises
`ghcr.io/orlojhq/meridian-capsule-{opencode,pi,claude,codex}:<tag>` instead of
unpublished `:dev` tags.

The chart explicitly opts into its authenticated wildcard pod listener and
persists the generated API token on the control-plane PVC. It adds no Ingress.
Copy the token through an operator-authorized `kubectl exec` of
`/usr/local/bin/meridiand installation-token --data-dir=/var/lib/meridian-volume/data`
(the image is distroless and has no `cat`), store the copy as mode 0600, and
point `MERIDIAN_TOKEN_FILE` at it when using a port-forwarded CLI.

Back up the control-plane PVC and Capsule PVC/PV state consistently. A local
Meridian backup does not capture Kubernetes PVC contents or reconstruct
provider-owned Secrets.

### Repair data directory modes

A chart from before `fsGroupChangePolicy: OnRootMismatch` let Kubernetes
re-apply the fsGroup on every Pod start, which turned the private
directories into `2770` and their files into `0660`. `meridiand` then
crashloops with `API token directory permissions must be 0700` (or the
secret- or transcript-key equivalent). Upgrading the chart stops it
happening again but does not undo it. Repair the modes once with the
control plane stopped. The release image has no shell or `chmod`, so this
uses a small image that has one; it runs as UID 10001 and only removes
group and other access:

```console
kubectl -n meridian scale deployment/meridian-meridian --replicas=0
kubectl -n meridian apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: meridian-repair-modes
spec:
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 10001
    runAsGroup: 10001
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: repair
      image: busybox:1.37
      command: [chmod, -R, "go-rwx,g-s", /volume/data]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities: {drop: [ALL]}
      resources:
        requests: {cpu: 50m, memory: 32Mi}
        limits: {cpu: 100m, memory: 64Mi}
      volumeMounts:
        - {name: data, mountPath: /volume}
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: meridian-meridian-data
EOF
kubectl -n meridian wait pod/meridian-repair-modes \
  --for=jsonpath='{.status.phase}'=Succeeded --timeout=5m
kubectl -n meridian delete pod meridian-repair-modes
```

Then run `helm upgrade` with the fixed chart, which also scales the
Deployment back to one replica. Substitute your namespace and release name
(`<release>-meridian` and `<release>-meridian-data`). Leave the volume
root itself alone: `OnRootMismatch` skips the chown because the root
already carries the fsGroup.

## One owner per data directory

Run exactly one `meridiand` per data directory, on local storage. `meridiand`
and the mutating `admin` commands (backup, restore, transcript-key rotation,
CAS deletion) take the data directory with an exclusive lock and a heartbeat
lease file, `meridiand.lease`, and refuse to start while another owner holds
it. The error names that owner. A lease from another host expires 30 seconds
after its owner stops; on the same host a crashed daemon's lease is replaced
at once. Remove `meridiand.lease` by hand only after confirming its owner is
gone. A daemon that finds its lease taken over exits immediately. Never share
one data directory between a host daemon and a container through a bind
mount: SQLite's locks do not cross that boundary, and the database can be
corrupted (ADR 0035).

## Backup and verification

Stop `meridiand` and ensure no backup, restore, GC, migration, or provider
operation is running. Backups are published atomically as mode-restricted
directories containing a SQLite `VACUUM INTO` image, the artifact CAS, and a
checksummed manifest. Runtime supervisor tokens and provider credential state
are deliberately excluded and must be recreated. Structured transcript
ciphertext, wrapped per-Thread keys, and named-secret ciphertext are included.
Installation transcript and credential keys are excluded; the manifest records
each required key ID and version.

```console
meridian --json admin backup create \
  --data-dir="$HOME/.local/state/meridian" \
  --output="/offline/backup/meridian-$(date -u +%Y%m%dT%H%M%SZ)"
meridian --json admin backup verify --backup=/offline/backup/meridian-TIMESTAMP
meridian --json admin backup verify \
  --backup=/offline/backup/meridian-TIMESTAMP --deep \
  --transcript-key-file=/separate/key-custody/installation.key
meridian --json admin cas verify --data-dir="$HOME/.local/state/meridian"
```

Backups can contain source code and secrets stored in repository files or
Moments, plus visible transcript metadata and encrypted transcript content.
Encrypt and access-control backup media accordingly. Copy the complete backup
directory; modifying or omitting one file causes verification failure.
Checksum verification does not need the transcript key. Use `--deep` with a
separately supplied key to authenticate wrapped keys and every transcript
block; the key is read in place and is not added to the backup.

## Restore and disaster recovery

Stop `meridiand`. Verify on the destination host before restoring. A restore to
an absent or empty directory needs no replacement flag. Replacing an existing
installation is explicit and retains the original until the verified restore
is atomically published:

```console
meridian admin backup verify --backup=/offline/backup/meridian-TIMESTAMP
meridian admin restore \
  --backup=/offline/backup/meridian-TIMESTAMP \
  --data-dir="$HOME/.local/state/meridian" \
  --transcript-key-file=/separate/key-custody/transcript.key \
  --secret-key-file=/separate/key-custody/credential.key
# Existing non-empty destination:
meridian admin restore --backup=/offline/backup/meridian-TIMESTAMP \
  --data-dir="$HOME/.local/state/meridian" --replace --yes
meridian admin cas verify --data-dir="$HOME/.local/state/meridian"
```

Restore rejects traversal, symlinks, non-regular files, checksum corruption,
SQLite integrity failures, and schemas newer than the running binary. After a
restore, restart `meridiand`; provider adoption recreates or validates runtime
credentials and only adopts resources with exact Meridian ownership metadata.
Restore Kubernetes PVC data by the storage provider's supported process before
resuming the control plane.

When the manifest lists required transcript key metadata, restore must find the
matching existing default key or receive `--transcript-key-file`. It
authenticates all retained transcript envelopes before replacing existing
state, then installs the supplied key at the destination default path. A
mismatch leaves the destination untouched. There is no recovery path when the
matching key and every separately protected copy have been lost.

When required credential key metadata is present, restore likewise requires
the matching existing default key or `--secret-key-file`. Every named-secret
envelope is authenticated before the destination is published.

`meridian secret delete NAME --expected-version N --confirm-crypto-shred`
deletes the live row, including ciphertext, nonce, and envelope metadata. Its
durable audit event contains identity and outcome metadata only. This does not
erase older backups, filesystem snapshots, SQLite remnants, swap, or physical
media; expire or destroy those copies under the installation retention policy.

## Transcript key rotation and deletion

Rotation is deliberately explicit, coordinated, and offline. Stop `meridiand`
and every backup, restore, GC, migration, or other maintenance process, then
run:

```console
meridian admin transcript-key rotate \
  --data-dir="$HOME/.local/state/meridian" --yes
# Or accept an independently generated restrictive mode-0600 regular file:
meridian admin transcript-key rotate \
  --data-dir="$HOME/.local/state/meridian" \
  --new-key-file=/separate/key-custody/replacement.key --yes
```

The command never prints key material. It:

1. creates a new separately protected 256-bit installation key with a new key
   version;
2. atomically publishes a restrictive transitional keyring containing old and
   new KEKs, so either database side remains decryptable after a crash;
3. authenticates every retained transcript and re-wraps every non-deleted Thread
   DEK in one SQLite transaction (deleted Threads remain crypto-shredded);
4. deep-verifies every retained transcript with the new key; and
5. atomically retires old material from the live key file only after successful
   verification. A failure before completion rolls the database and active key
   back; a crash leaves the transitional keyring usable for offline recovery.
   With the daemon still stopped, rerun the same command without
   `--new-key-file` to detect and complete that staged transition.

Create and deep-verify a fresh backup after rotation. Its manifest must list
only the new key ID/version. Retain old separately protected keys only while a
backup that must remain recoverable still references them. Never manually
overwrite the key file.

Thread crypto-shred clears the wrapped DEK and marks the Thread deleted while
retaining immutable ciphertext and content-free metadata. It makes that
ciphertext unreadable with the live installation key, but does not erase old
backups, copied wrapped keys, filesystem snapshots, swap, or physical media.

Deleting a Project is different. `meridian project delete` removes that
Project's Thread rows, wrapped keys, and transcript ciphertext, and it removes
the Project's Moment rows and any content-addressed blob no remaining Moment
references. Named secrets that no other live Project still names are destroyed,
including ciphertext. A secret another live Project still names is kept. Take
a verified backup first if any of that must survive. The delete does not erase
older backups, filesystem snapshots, SQLite free pages, swap, or physical
media.

## Upgrades and rollback limits

There is no downgrade mechanism. Before upgrading:

1. stop/quiesce `meridiand` and all maintenance commands (a new daemon refuses
   to start while the old one still holds the data directory);
2. create and independently verify a backup;
3. record verified daemon and Capsule image digests;
4. upgrade the binary/image and start one control-plane replica; and
5. verify `/healthz`, `/readyz`, provider adoption, and `admin cas verify`.

With Homebrew, run `brew services stop meridian` and take the backup before
`brew upgrade meridian`, then `brew services start meridian`. The tap only
receives published, non-prerelease versions. When a stable release is
published, `.github/workflows/homebrew.yml` verifies the release's signed
`checksums.txt`, renders `deploy/homebrew/meridian.rb.tmpl` with
`scripts/render-homebrew-formula.sh` and
`deploy/homebrew/meridian-desktop.rb.tmpl` with
`scripts/render-homebrew-cask.sh`, and commits `Formula/meridian.rb` and
`Casks/meridian-desktop.rb` to `OrlojHQ/homebrew-tap` using the
`HOMEBREW_TAP_TOKEN` repository secret. That token must be able to create
`Casks/` as well as update `Formula/`. The release workflow calls this update
after it publishes the draft. A release event created with the workflow token
does not start another workflow, so the call is direct; a release published by
a person still starts the same workflow. Run it manually with a tag to retry
or backfill a release. The automatic publish waits until the desktop jobs have
uploaded their files and rewritten `checksums.txt`. A manual publish before
that still updates the formula and skips the cask, with a warning, until the
disk image is listed.

Startup applies forward-only SQLite migrations transactionally. A database with
a newer schema is rejected. Rollback is possible only by stopping the new
binary and restoring the pre-upgrade backup with the old binary. Provider-side
changes and Capsule/PVC content may require separate infrastructure recovery;
restoring SQLite alone cannot roll those back.

## Artifact retention

Visible Moments protect both archive and manifest blobs. Verification and GC
reject missing, corrupt, symlinked, or malformed CAS entries. GC is a dry run by
default:

```console
meridian --json admin cas gc --data-dir="$HOME/.local/state/meridian"
meridian --json admin cas gc --data-dir="$HOME/.local/state/meridian" --delete --yes
```

Stop `meridiand` and take a verified backup before deletion. Actual deletion is
explicit and never removes a blob referenced by a visible Moment. Deleting a
Project removes that Project's Moments first, so their unreferenced blobs are
deleted with it; a blob still referenced by another Project's Moment stays.
Meridian does not currently age out Moments automatically.

## Team mode

A fresh installation is in single-user mode: the installation token and the
loopback browser session act as its owner. Team mode (ADR 0046) serves one
team from one installation, with each member's Projects, Capsules, secrets,
and provider connections private to them. Teammates' Capsules still share
the provider's isolation: with Docker that is one kernel, so team mode is not
a boundary between mutually untrusted people.

1. Register Meridian as a confidential OIDC client with your issuer
   (Authentik, Keycloak, Dex, Okta, Entra ID, Google). The redirect URI is
   `<public-url>/auth/oidc/callback`.
2. Start `meridiand` with the issuer:

   ```console
   meridiand --provider=docker \
     --public-url=https://meridian.example.com \
     --oidc-issuer=https://id.example.com/application/o/meridian/ \
     --oidc-client-id=meridian \
     --oidc-client-secret-file=/etc/meridian/oidc-client-secret \
     --oidc-required-group=meridian-users
   ```

   Keep the client secret file outside the data directory, like the key
   files. Without `--oidc-required-group`, every identity the issuer
   authenticates becomes a member on first sign-in; set it whenever the
   issuer serves anyone outside the team.
3. Claim the installation once. Open **Account** in the web UI, choose
   **Sign in to claim this installation**, sign in as yourself, then enter
   the installation token. Your identity becomes the bootstrap owner, every
   existing object stays yours, and team mode is on. The claim cannot be
   undone, and the installation keeps the issuer it was claimed with.

The [Helm chart](../deploy/helm/meridian/README.md#team-sign-in) exposes the
same settings as `publicUrl`, `oidc.issuer`, `oidc.clientId`,
`oidc.clientSecret.existingSecret` and `key`, `oidc.requiredGroup`,
`oidc.groupsClaim`, and `auditRetention`. The client secret is a read-only
file projected from an existing Secret onto the daemon only; never put its
plaintext in values. Include the issuer's HTTPS discovery/token/JWKS
addresses in the control plane's `networkPolicy.providerEgressCIDRs`, and
provide HTTPS access with the configured external origin. The chart keeps
default-deny egress and creates no public Ingress. Configuring it still
requires the one-time browser claim above.

After the claim:

- Members sign in with **Sign in** in the web UI. Sessions end after 12 hours
  idle or 7 days, and members can list and revoke theirs under **Account**.
- In the desktop app, the window title and the status bar name the Station
  (and, in team mode, who is signed in). The tray's **Switch Station** menu and
  the picker's recent list switch between Local and up to five recent
  Stations in one click; the app stores only their addresses.
- In the desktop app, **Sign in** opens the issuer in your default browser
  (ADR 0047). After you sign in there, the browser shows "Return to the
  Meridian app" and the app's window is signed in; the browser itself gets no
  Meridian session. The browser is redirected to `http://127.0.0.1:<port>`,
  where the app listens only during the sign-in, so a browser or proxy that
  blocks loopback addresses breaks desktop sign-in. The claim works the same
  way from the app.
- The installation token is break-glass only. It administers membership,
  recovers the bootstrap owner's identity, reads the audit log, and transfers or deletes departed members' objects; every use is audited.
  It is refused on ordinary object endpoints. Loopback page loads no
  longer receive a session, and `POST /auth/browser-session` is refused.
- The CLI and TUI act as a member through a personal access token. When the
  issuer offers device sign-in, `meridian login --server <public-url>` shows a
  code to approve at the issuer and saves a 90-day token (mode 0600) that
  later commands use. Otherwise mint one under **Account** (it is shown
  once), save it to a file readable only by you, and pass it with
  `--token-file` or `MERIDIAN_TOKEN_FILE`. Tokens start
  with `mrd_pat_`, expire after 90 days by default (at most a year), can be
  read-only, and can be revoked under **Account**. A token cannot mint
  another; minting needs a signed-in browser.
- Admins manage membership under **Account** → **Members**, or with
  `meridian member list|disable|enable|set-role|revoke-credentials`.
  Disabling a member revokes their sessions and tokens, refuses their
  outstanding terminal and preview tickets, stops their Capsules' model
  traffic, and refuses their sign-in until re-enabled. The last enabled admin
  cannot be disabled or demoted. Admins manage membership and read the full
  audit log; they cannot see or change another member's work.
- If no admin can sign in, the installation token still administers
  membership (`meridian --token-file <installation token> member ...`); every
  use is audited.
- To move the bootstrap owner to a new OIDC identity (for example, a new
  account at the issuer), use break-glass recovery before signing in normally
  as that new identity (normal sign-in would create a separate member). Only
  the bootstrap owner can be recovered; for anyone else, disable them and
  transfer their work:

  ```console
  meridian --server https://meridian.example.com --token-file <installation token> member rebind-identity usr_bootstrap_owner
  ```

  Open the printed URL and sign in as the replacement identity. The command
  waits for verification and completes with the installation token; the
  browser callback alone changes nothing. Recovery expires in ten minutes
  and is lost on daemon restart. It refuses an identity already held by
  another member and concurrent changes to the target. Before the identity
  changes it revokes the owner's personal Claude and ChatGPT logins, which
  never pass to another identity; sign in to them again as the new identity.
  API-key connections stay. It preserves the owner's objects and role,
  revokes every session and personal token, drops outstanding tickets and
  gateway leases, and records the rebind in the audit log. Sign in again
  afterward. Ordinary admins cannot perform recovery. If the old identity is compromised, disable it at
  the issuer too: otherwise it may rejoin as a new member with no old objects.
- When a member leaves, disable them, then use the installation token to move
  their work to another member or delete it:

  ```console
  meridian --token-file <installation token> member disable usr_departed
  meridian --token-file <installation token> member transfer usr_departed --to usr_successor
  meridian --token-file <installation token> member delete-objects usr_departed --confirm
  ```

  A transfer moves Projects with everything under them, secrets, and every
  harness setup revision (re-wrapped for the new owner), and is refused when
  the successor already has a secret with the same name. Provider
  connections never move: a personal Claude or ChatGPT login stays with its
  holder, so the successor grants their own. A secret or setup revision that does not open under the
  installation key moves unchanged and stays unreadable, as it already was;
  it never blocks the transfer. Startup re-wraps legacy setup envelopes
  before serving requests and logs unreadable envelopes without changing
  them. Deletion starts each Project's deletion, crypto-shreds
  secrets, revokes connections, and deletes setups. Older backups still hold
  the departed member's ciphertext under the installation key.

## Audit records

`meridiand` keeps an append-only audit log (ADR 0046). Each record names the
acting principal, the action, the object id, and whether it was allowed,
denied, or failed. Records never hold secret values, prompts, transcript text,
diffs, or file contents. Recorded actions are secret writes and deletes,
provider connection writes, sign-ins, and disconnects, Project grants of
secrets and connections, Delivery creation, approval, and rejection, spawn
approvals and denials, Coordination Grant changes, and every refused attempt to
reach another owner's object.

```console
meridian audit
meridian --json audit --after 120 --limit 200
```

An admin sees every record; a member sees their own. In single-user mode the
only user is the admin. Nothing in the API edits or deletes a record. By
default every record is kept; `--audit-retention=2160h` deletes records older
than 90 days, checked hourly. The log is not tamper-evident: anyone who can
write the database can change it. Ship records to an external log if you need
that.

## Deterministic smoke and uninstall

Run the release smoke on a trusted development host with Docker:

```console
make release-smoke
```

It composes Docker create/setup, packaged `mock-structured` transport,
multi-turn/tool replay and cancellation, native Run PTY/event replay, Git
status/diff, Moment capture, two descendants (Shard and Rewind), Seal, restart
adoption/cleanup, plus application permission/input fixtures and offline
encrypted backup/deep-verify/restore/crypto-shred/CAS retention tests. The
credential-free contract fixtures are the authoritative deterministic
OpenCode/Pi coverage; real-provider smokes remain explicit opt-ins.

To uninstall, first delete each Project with `meridian project delete` and wait
until it no longer appears in `meridian project list`, or delete Capsules and
wait for terminal `Deleted` state.
Confirm no owned containers, networks, volumes, Sandboxes, Secrets, PVCs, or
port-forward processes remain. Then stop the daemon, make a final verified
backup, uninstall the binary/chart/container, and remove the data directory
only after explicit operator review. Helm resource deletion does not guarantee
storage-media sanitization; follow the storage provider's PV/reclaim policy.
