# Bring your harness setup

In the UI, select **Import my setup** while creating a Capsule, or open
**Harness settings** in the sidebar. Choose the harness configuration folder or
individual configuration files, select **Review import**, inspect the portable
files and exclusions, then select **Save setup**. The launcher selects the saved setup and
returns you to Capsule creation. No CLI command is required.

For OpenCode, select `~/.config/opencode`. For DeepSeek Harness, select `~/.dsh`
(or `$DSH_HOME` if you override it). On macOS, use Command-Shift-G in the
picker to enter a hidden folder path. Use the location field or show hidden files
on other systems. Folder selection preserves nested skills and plugins; choosing
individual files is intended for top-level configuration files. More files can be
added before review, and individual selected files can be removed.

Known authentication/runtime filenames and unsupported paths are filtered before
the browser reads their contents. Clicking Review sends the listed files to the
same Meridian installation for in-memory checks. Nothing is saved until Save;
the saved bundle uses the existing encrypted revision storage. The browser does
not expose the absolute source directory, symlink metadata, or executable bits.
Absolute laptop paths may therefore be excluded, and executable scripts can be
marked explicitly in the reviewed file details. Use the CLI when you need its
additional local discovery and path relocation behavior. A folder picker may
require browser-specific permission prompts; individual file selection is the
fallback when folder selection is unavailable.

Reimporting updates the existing default setup with optimistic version checks.
Review shows sanitized file contents, portable npm dependencies and explicit
exclusions. Login caches, conversation history and local services remain outside
the import. Native account sign-in is separate.

## Import your whole computer

`meridian import` reviews every harness on this computer and your git commit
identity at once, and saves them as your workstation profile (ADR 0049):

```console
meridian import --preview
meridian import
meridian --server https://meridian.example --token-file /path/to/token import
```

It reads only each harness's configuration directory and your global git
config (`$GIT_CONFIG_GLOBAL`, or `~/.config/git/config` and `~/.gitconfig`).
From git it takes `user.name` and `user.email` and nothing else. It does not
run `git`, follow `include` directives, or copy the file, so `insteadOf`
rewrites, credential helpers, and `core.sshCommand` stay on your computer. SSH
keys are never read.

The review compares this computer with your saved profile: `+` added, `~`
changed, and `-` removed files per harness, what is left out and why, and
whether a default connection covers each harness's login. One answer saves
everything in a single request; if any part is refused, nothing is saved. A
harness over the bundle limit is listed as not imported and the rest can still
be saved. `--no-git` leaves the identity out. For automation, use
`--yes --accept-exclusions`; it prints how many exclusions it accepted.

New Capsules pin the saved profile, including the git identity, which agents
inside the Capsule commit with and which Delivery uses when the Project has no
commit author. Existing Capsules keep what they pinned until you update them.

### From the desktop app

In the desktop app you never need a terminal. Click **Review this computer's
setup** on the first-run screen, **Use this computer's identity…** under
**Git commit identity** in Settings, or **Import this computer's setup…** in
the tray menu. A window from the app lists what it found, what it keeps and leaves
out, your git identity, and the Station and account it will save to. Click
**Save**, **Don't ask about this change**, or **Cancel**. Nothing leaves your computer until Save.

The app uses the same importer as `meridian import`, run in the background by
its bundled Station binary. The Station page in the main window can only open
that window; it is never told what was found.

While the app is open it checks this computer at launch, on wake, soon after
you switch Station, and every 30 minutes. Each Station keeps its own record of
what you last saved or dismissed there, so a Station you have never imported
to prompts once. When something a Save would send has changed, it shows one
notification, "Harness settings or git identity changed on this computer. Review them before new Capsules use them.", and the tray item becomes
**Review setup changes…**. **Don't ask about this change** stops that change from prompting again without uploading it.
Turn this off with **Check this computer for setup changes** in the app's
Station screen (Tray → Station…). It is on by default.

## CLI import of one harness

Run `meridian harness import` on the computer containing your configuration.
Choose all detected harnesses, or specify `agy`, `claude`, `codex`, `dsh`, `grok`, `opencode`, or `pi`.
For `agy`, only skills in `~/.gemini/antigravity-cli/skills` are imported.
Meridian shows included files and excluded settings before asking to save.
It never prints imported file contents or imports native login caches.

```console
meridian harness import --preview
meridian harness import codex
meridian --server https://meridian.example --token-file /path/to/token harness import
```

For automation, review `--preview --json`, then use `--yes --accept-exclusions`
to explicitly accept the reported omissions. Imports are bounded to 256 files,
128 KiB per file, and 512 KiB total content. Symlinks and unsupported paths are
excluded. Configuration-directory environment overrides are supported.

### What each harness imports

Each official pack declares its importable files in
`images/capsule-<name>/manifest.yaml` (ADR 0040): the configuration directory
and its override variable, the files and directories under it, which of them
are parsed and sanitized, home-level files such as `~/.claude.json`, and
shared directories such as `~/.agents/skills`. The CLI, the browser review,
`meridiand`, and `capsuled` all use the copy compiled into the binary.
`auth.json`, `.credentials*`, `.env*`, `*.pem`, `*.key`, `.git`, and
`node_modules` are never imported, whatever a manifest lists. A manifest's
`exclude` list skips what the harness ships itself, such as Codex's built-in
skills in `~/.codex/skills/.system`; an import reports that as one line and it
does not count toward the size limit. To add personal
setups for a new pack, add its manifest and its name to the harness enum in
`api/openapi.yaml`.

Harness settings shows saved setups, their files and revisions, defaults,
rename, rollback, and deletion. Import again to update a default setup. An
interactive `capsule create --harness NAME` notices changes in an existing local
default and offers the same reviewed import before launching.

Choose a Project and New Capsule, select a harness, and click Create Capsule.
The saved default applies automatically. Customize offers clean start, another
setup, a project default, and an optional name. New Capsules receive independent
copies. Updates and rollback apply to future Capsules. Existing session edits
remain local; after runtime recreation, Meridian reapplies the pinned original
revision. Repository files retain the harness's native precedence.

```console
meridian capsule create PROJECT_ID --harness codex
meridian capsule create PROJECT_ID scratch --harness codex --setup clean
```

## Reusable API connections

Connections go through Meridian's provider gateway, so Capsules never see an
upstream key. With `--provider=docker` (the default, including Homebrew's
`brew services start meridian`), it works with no extra flags: `meridiand`
starts a local gateway (ADR 0037). Look for this line in the daemon log:

```text
provider gateway for Capsules at https://provider-gateway.meridian.internal:PORT (listening on 127.0.0.1:PORT)
```

The local gateway is a second listener that serves TLS and only
`/provider-gateway/` routes. Its certificate comes from a CA that `meridiand`
creates in memory at startup, that can sign only that one name, and that is
never written to disk. Capsules reach it by that name, which `meridiand` adds
to each Capsule's hosts file:

- On Docker Desktop, OrbStack, Colima, and other engines that run in a VM, it
  listens on host loopback, which Docker's `host-gateway` forwards to.
- On native Linux Docker, it listens on the default bridge's gateway address
  (usually `172.17.0.1`), never on all interfaces.

`capsuled` gives each harness that uses a connection the CA through
`SSL_CERT_FILE` (the image's public roots plus the CA) and
`NODE_EXTRA_CA_CERTS`. Every official harness trusts it that way; nothing
else in the image changes.

Capsules created before upgrading to this version have no hosts entry for the
gateway. Recreate them to use connections. A daemon restart picks a new port
and CA, which only matters to running sessions, and those already need
restarting because leases end with the daemon.

If the daemon log says `provider connections are unavailable: no local
provider gateway`, the engine gave no route: it is remote (`tcp://` or
`ssh://`) or rootless. Set the listener yourself with a literal IP and port
that Capsules can reach, or use an explicit URL as below:

```console
meridiand --provider=docker --provider-gateway-listen=10.0.0.4:7443
```

On Linux, a host firewall that drops traffic from containers to the host
(for example `ufw` with its default incoming policy) blocks the gateway, and
harness turns fail with a connection error. Allow the port from the Docker
bridges, or pin it with `--provider-gateway-listen=172.17.0.1:7443` and allow
that. `--provider-gateway-listen=off` turns the local gateway off.

### Behind a reverse proxy, or on Kubernetes

Agent Sandbox (Kubernetes) and installations that already publish Meridian
over HTTPS use an explicit origin that Capsules can reach and trust instead:

```console
meridiand --provider=docker --provider-gateway-url=https://meridian.example
```

This flag replaces the local gateway, does not configure TLS, and exposes no
extra listener. Your reverse proxy must forward `/provider-gateway/` to
Meridian, disable response buffering for streaming, preserve Authorization and X-Api-Key, and avoid body/credential
logging. Permit the origin in Capsule egress policy
(`networkPolicy.capsuleEgressCIDRs` on Kubernetes). The chart already allows
Capsules to reach the in-namespace control-plane gateway on TCP 8080. Permit
the control plane to reach `api.openai.com:443` and `api.anthropic.com:443`
(`networkPolicy.providerEgressCIDRs`; NetworkPolicy is IP-based, so set the
hosts' routable CIDRs). Keep broader control-plane access restricted using
the existing installation authentication.

### Adding a connection

Add your own OpenAI or Anthropic API key under Provider connections in Harness
settings. Alternatively, pipe a key from your secret manager or redirect
a private key file. `--stdin` refuses interactive terminals to avoid echoing
keys:

```console
meridian harness connect openai --stdin < key.txt
```

A Claude login is the same kind of stored connection, for the official
Anthropic provider only. In Harness settings, choose Anthropic and click
"Sign in with Claude". Meridian opens Claude's login, receives the redirect
on the daemon, and stores the result as authenticated ciphertext. You do not
run `claude setup-token` or paste a token minted elsewhere. If that browser
cannot return to the daemon, paste the authorization code the Claude page
shows; Meridian exchanges it and does not keep the code. An API key, or a
setup token you already have, can still be saved from the same form or from
stdin. The gateway sends an API key as `X-Api-Key` and an OAuth login or
setup token as `Authorization: Bearer`. A Capsule receives the gateway URL
and a 24-hour lease, not the login. Replacing or clearing it does not show
the previous value. Codex, OpenCode, Pi, and DeepSeek Harness credential
setup is unchanged.

```console
meridian harness connect anthropic --stdin < key.txt
printf %s "$CLAUDE_SETUP_TOKEN" | meridian harness connect anthropic --oauth --stdin
```

With a Claude login (not an API key), Meridian shows how much of your plan's
5-hour and weekly windows you have used (ADR 0067). The gateway reads the
numbers from Claude's own responses, so they update only when a request goes
through it and are empty after a daemon restart until the next one. A
**Usage** button in the status bar opens them for every connection that
reports usage, and turns amber with the connection's name once a window
passes 80%. The connection card in Harness settings shows the same windows,
and a Claude Thread shows a warning beside its context meter near a limit.

`meridian harness connections` lists provider connection IDs, versions and
sign-in status. `harness list` lists imported setups instead. To replace a key
or endpoint, repeat the connect command with `--id CONNECTION_ID --expected-version N`.
Use the current version from `harness connections`. To revoke, use Harness
settings → Provider connections or `meridian harness revoke CONNECTION_ID
--expected-version N --yes`. This interrupts active gateway streams.

The key must come from stdin, never a plaintext command-line argument. On first
launch, choose the connection to authorize it for the Project and harness.
That grant is reused on future launches. Revoke a connection in Settings to stop
active gateway streams and future requests. The revoked row stays, so a
ChatGPT sign-out can still say when OpenAI did not confirm it. Remove that
row with **Remove** in Settings, or `meridian harness disconnect CONNECTION_ID`,
once no Capsule is still running with it. Removal also drops the Project
grants and a workstation-profile default that named it. Replacement keys
retain the same connection identity. Restart active sessions after a daemon
restart or expiry of the 24-hour Capsule lease.

OpenAI Responses and Chat Completions, and Anthropic Messages and token counting
are the supported gateway operations, for official and custom endpoints. Other provider operations and arbitrary
upstream endpoints are unavailable. When a provider rejects a request, the
harness sees the provider's HTTP status and a short reason taken from the
provider's error message, for example `upstream provider rejected the request
(HTTP 400): Unsupported tool type "web_search"`. Meridian keeps at most 300
characters of that message, removes control characters, and replaces URLs,
the upstream host, and anything that looks like a key with `[url]` or
`[redacted]`. Upstream headers and other response content are never passed
on.

### Sign in with ChatGPT

Codex can use your ChatGPT plan instead of an API key. Sign in once and every
Codex Capsule, terminal or Thread, uses it without its own sign-in. This uses
OpenAI's Sign in with ChatGPT plan usage for self-hosted apps, so usage counts
against your plan's Codex limits. It needs the provider gateway, as above.

In **Harness settings → Provider connections**, choose **ChatGPT plan** and
select **Continue with ChatGPT**. Open the sign-in page and approve Meridian.
If your browser runs
on the same computer as `meridiand`, the page reports success and Meridian
updates by itself. Otherwise the browser lands on a `127.0.0.1:1455` page that
fails to load; copy that address into Meridian and select **Finish sign-in**.
From a terminal on the computer where your browser runs:

```console
meridian harness connect chatgpt
```

Then authorize the connection for each Project on its first Codex launch, as
for any other connection.

- The daemon holds the sign-in secrets and exchanges the code itself. The
  token set is sealed with the installation credential key and refreshed on
  the control plane. Capsules, the browser, and the CLI never receive it.
- The gateway allows only `POST /v1/responses` for ChatGPT connections and
  rejects requests without `stream: true` and `store: false`, as OpenAI
  requires. Codex already sends both.
- If the sign-in stops working, for example after you disconnect Meridian in
  ChatGPT or change your password, the connection shows **Sign-in expired**
  and Codex reports that it must sign in again. Select **Sign in again** once;
  running Capsules resume on their next request.
- **Sign out** deletes the tokens and revokes them at OpenAI. If OpenAI does
  not confirm, Meridian says so; disconnect Meridian in ChatGPT's settings.
- On a ChatGPT Business, Enterprise, or Edu workspace, an admin must allow
  the app under **External access** in the Global Admin Console and set
  **Use ChatGPT plan** to **Allowed**. Otherwise OpenAI shows "This app needs
  your organization's permission" (`3p_delegated_access_policy_denied`), or
  Meridian reports that OpenAI rejected the sign-in code. Failures include
  OpenAI's request ID for support.
- OpenAI's terms require that the installation is controlled by you alone.
  Do not share a ChatGPT connection with other people or offer it as a hosted
  service.

Claude login is a separate connection. Choose Anthropic in Provider
connections and use Sign in with Claude, described above. See ADR 0036 for
Claude and ADR 0038 for ChatGPT.

### Sign in with Google (Antigravity)

Antigravity CLI (`agy`) can use your Google AI plan. Sign in once and every
`agy` Capsule in a Project you authorize, terminal or Thread, starts signed
in. It does not need the provider gateway.

In **Harness settings → Provider connections**, choose **Google account
(Antigravity)**, read the note, and select **Sign in with Google**. Meridian
starts a short-lived sign-in Capsule that runs only `agy`'s own login. Select
**Open Google sign-in**, sign in, and allow Antigravity. Google then shows a
code on an Antigravity page; paste it into Meridian and select **Finish
sign-in**. Then authorize the connection for `agy` on each Project, as for
any other connection.

This works differently from the ChatGPT and Claude sign-ins, because
Google's terms do not let a third-party app hold an Antigravity sign-in:

- Meridian keeps `agy`'s own sign-in encrypted and copies it into each `agy`
  Capsule when the harness starts. Code running in that Capsule can read it.
  It includes access to your Google Cloud projects. Use a Google account set
  aside for this, and authorize it only on Projects whose code you trust.
- Meridian never uses the token itself. Only `agy` talks to Google.
- If Google stops accepting the sign-in, the connection shows **Sign-in
  expired** and new `agy` sessions do not start. Select **Sign in again**
  once; new Capsules then receive the new sign-in.
- **Sign out** deletes Meridian's copy. Running Capsules keep theirs until
  they stop. To end the sign-in everywhere, remove Antigravity's access in
  your Google Account (the link is on the connection).
- Signing in inside a Capsule's terminal still works, but lasts only until
  that Capsule stops.

See ADR 0062.

### Self-hosted models (vLLM, Ollama, LiteLLM)

A custom endpoint connection sends a harness's inference requests to your own
OpenAI- or Anthropic-compatible server, such as vLLM on a DGX. Meridian's
control plane makes the upstream request. Capsules receive only the usual
gateway URL and a 24-hour lease, never your server's address or key. See
ADR 0027.

| Type | Use with | Upstream routes |
|---|---|---|
| `openai-compatible` | Codex, OpenCode, Pi, DeepSeek Harness | `/v1/responses` (Codex), `/v1/chat/completions` (OpenCode, Pi, DeepSeek Harness) |
| `anthropic-compatible` | Claude Code, DeepSeek Harness | `/v1/messages`, `/v1/messages/count_tokens` |

The control plane must be able to reach the server; Capsules do not need to.
The examples below serve GLM-5.3-Flash.

**1. Serve the model with tool calling enabled.** Coding harnesses need tool
calls, so vLLM must parse them. GLM-5.3-Flash uses the `glm47` tool and
reasoning parsers and needs vLLM 0.29.0 or later (currently the nightly
image). See the [vLLM recipe](https://recipes.vllm.ai/zai-org/GLM-5.3-Flash)
for sizing; the FP8 checkpoint needs about 306 GiB of GPU memory before KV
cache.

```console
vllm serve zai-org/GLM-5.3-Flash \
  --served-model-name glm-5.3-flash \
  --tensor-parallel-size 8 \
  --enable-auto-tool-choice --tool-call-parser glm47 \
  --reasoning-parser glm47 \
  --host 0.0.0.0 --port 8000 --api-key "$VLLM_KEY"
```

One vLLM server answers `/v1/responses`, `/v1/chat/completions`, and
`/v1/messages`. Point an `openai-compatible` connection and an
`anthropic-compatible` connection at the same base URL to use it from all
four harnesses. Omit `--api-key` (and use `--no-api-key` below) only if the
port is unreachable from anything except the Meridian host.

Ollama cannot serve GLM-5.3-Flash locally. Its library offers only
`glm-5.3-flash:cloud`, which forwards prompts to Ollama's hosted service,
and its local engine does not support the model's architecture. With models
Ollama can run locally, expose it with `OLLAMA_HOST=0.0.0.0:11434 ollama
serve` and use a library tag whose page lists the `tools` capability. Ollama
parses tool calls from the model's template, so it needs no tool-parser flag.
Raise the context with `OLLAMA_CONTEXT_LENGTH` (for example `65536`); the
small default truncates coding-agent prompts.

**2. Connect it.** Over HTTPS with a certificate the control plane trusts,
pipe the key from stdin:

```console
printf %s "$VLLM_KEY" | meridian harness connect openai-compatible \
  --name "DGX GLM" --base-url https://dgx.example.com \
  --model glm-5.3-flash --stdin
printf %s "$VLLM_KEY" | meridian harness connect anthropic-compatible \
  --name "DGX GLM (Claude Code)" --base-url https://dgx.example.com \
  --model glm-5.3-flash --stdin
```

For a plain `http://` server on your LAN or tailnet, the daemon operator must
allow it once, and each connection must opt in too:

```console
meridiand --provider=docker --provider-gateway-allow-private-http
printf %s "$VLLM_KEY" | meridian harness connect openai-compatible \
  --name "DGX GLM" --base-url http://192.168.1.20:8000 --allow-private-http \
  --model glm-5.3-flash --stdin
```

The `--model` value must match the server's model ID: vLLM's
`--served-model-name`, or the Ollama tag. In plain HTTP mode, Meridian
connects only to loopback, RFC 1918 (`10/8`, `172.16/12`, `192.168/16`), IPv6
ULA, and `100.64/10` addresses, after DNS resolution. Plain HTTP sends
prompts, repository content, and the key unencrypted between Meridian and the
server, so use it only on a network you trust. Prefer HTTPS, or a tunnel such
as a tailnet, whenever the path leaves the host. A trailing `/v1` on the base
URL is accepted. Redirects are not followed. Custom endpoints never use
link-local addresses such as cloud metadata services.

The same fields are under **Provider connections** in Harness settings:
choose *OpenAI-compatible endpoint* or *Anthropic-compatible endpoint*, then
enter the base URL, the default model, the optional key, and, when the daemon
allows it, the plain HTTP opt-in. Saving changes to a custom connection
replaces its stored key, so enter the key again. Revoking works as for API
keys.

**3. Authorize it on first launch** as for any other connection.

### Already using OpenCode with a proxy

OpenCode on your computer may already send Chat Completions to a proxy such
as LiteLLM. The config then looks like this: `model` is `proxy/model-id`,
`enabled_providers` lists only that proxy, and `providers.proxy` names
`@opencode/ai/providers/openai-compatible`, a `baseURL`, and an `env` entry
for the key. The key itself stays in an environment variable on that
computer. A Capsule has neither the variable nor that server, so the imported
model cannot answer there.

Import the setup anyway (`meridian import`, or **Import from this computer**
in Harness settings). Meridian keeps the proxy entry, MCP servers, and other
settings, and warns when the default model depends on an environment variable
or a server outside the Capsule. Create a connection with the proxy's base
URL, its key, and the model id (the part of `model` after the slash):

```console
printf %s "$PROXY_KEY" | meridian harness connect openai-compatible \
  --name "Work proxy" --base-url https://proxy.example.com \
  --model model-id --stdin
```

Launch OpenCode with that connection, from a terminal or a Thread. Meridian
adds the `meridian` provider, selects `meridian/model-id`, and adds
`meridian` to `enabled_providers` when that list is present. Your other
settings stay. The Capsule receives the gateway address and a short-lived
lease.

Harness behavior:

- **Codex** uses a `meridian` model provider with `wire_api = "responses"`,
  because Codex 0.167 accepts no other wire API. The default model becomes
  `model`. Codex has no metadata for non-OpenAI models, so it warns at start
  and assumes a 272k-token context window. If the server's context limit is
  smaller (vLLM `--max-model-len`), add `model_context_window` with that limit
  to your imported `~/.codex/config.toml`. Meridian keeps your other settings.
  Codex 0.167 also sends a built-in `web_search` tool and, for multi-agent
  work, a `namespace` tool. Neither is a function tool, and servers that accept
  only function tools reject the whole request; TabbyAPI does. For
  `openai-compatible` connections Meridian therefore writes
  `web_search = "disabled"` and `multi_agent = false` under `[features]`. If
  your imported config sets either key, your value is kept, so set
  `web_search = "live"` or `multi_agent = true` there if your server
  supports those tools. Official `openai` connections are unchanged.
- **OpenCode** and **Pi** need a default model. Meridian registers a
  `meridian` provider that uses Chat Completions and selects that model.
  For OpenCode, that provider is
  `@opencode/ai/providers/openai-compatible` under `providers`, with the
  gateway in `settings.baseURL`. If the imported config lists
  `enabled_providers`, Meridian adds `meridian` to it and removes `meridian`
  from `disabled_providers`, because OpenCode treats that list as "these
  providers only." The connection's model stays selected when a repository
  `opencode.json` names a different one. The terminal and Threads both use
  that model. See [Already using OpenCode with a
  proxy](#already-using-opencode-with-a-proxy) if the imported default model
  already points at one.
- **Claude Code** accepts only `anthropic-compatible`: vLLM's Messages API, or
  a proxy such as LiteLLM. With a default model, Meridian sets
  `ANTHROPIC_MODEL` and the default opus, sonnet, and haiku model variables
  to it. Meridian sends the key as both `X-Api-Key` and a bearer token,
  because vLLM accepts only the latter.
- **DeepSeek Harness** (`dsh`, Threads only) accepts either custom endpoint
  type with a default model, and no official connection. Choose the
  connection in the task form. Meridian declares a `meridian` route for that
  model, makes it the only model for sessions and subagents, and turns off
  DeepSeek's own adapters, web search, and session-log upload. See
  [harness adapters](harness-adapters.md#deepseek-harness).
- **Grok Build** (`grok`, terminals and Threads) accepts **Sign in with Grok**
  (`grok` account connection via RFC 8628 device-code OAuth2 from **Settings →
  Provider connections** or `meridian harness connect grok`, keeping the
  rotating refresh token encrypted on `meridiand` and routing Capsules through
  the provider gateway with a lease-only `auth.json`), an official `xai`
  connection (API key from `console.x.ai`, routed through the provider gateway),
  or an `openai-compatible` / `anthropic-compatible` connection with a default
  model. In a native terminal session you can also run `grok login` (device-code
  flow) to sign in for that Capsule. See
  [harness adapters](harness-adapters.md#grok-build).

**Reasoning effort.** Meridian detects whether a custom endpoint's model
reasons, from the endpoint's model info and from an imported OpenCode
setup's variants and options. A model that reasons offers the standard
levels (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`, plus off) in
the composer's effort menu, starting at medium. When support is unknown,
requests are sent at medium; if the endpoint rejects that parameter, the
request is retried without it. `--effort low,high,max` still saves an
explicit list, and a list already saved on a connection is kept. See ADR
0034.

Model quality and tool-calling support depend on your model and server.
Meridian does not translate between APIs.

Subscription sign-in remains inside the unmodified native harness and may need
repeating for new Capsules. Imported settings do not imply that all local tools
will work remotely: laptop endpoints, external binaries, authentication helpers,
and unrecognized settings appear in the exclusion report. Self-contained
skills, hooks, and extensions run inside the Capsule. Supported npx MCP tools
with exact package versions are listed in the import preview and installed
automatically inside the Capsule. Installation disables npm lifecycle scripts,
requires access to registry.npmjs.org, and times out after two minutes. Imported
tools then use the local npm cache offline. Unpinned packages are excluded;
other dependencies must exist in the image or use the harness's supported
installer. Top-level npm versions are pinned, but transitive versions may vary.

Back up the database together with its installation encryption key. Personal
configuration and provider keys are excluded from workspace Moments. Deleted
setups remain retained for pinned Capsules and are unavailable for new selection.

Project dependency preparation can also be reused independently of your personal
configuration. See [Prepared project environments](prepared-environments.md) for
progress, setup settings, rebuild, and retry behavior.

## Manage your saved setup

In Harness settings, Your setups appears before Import from this computer.
Choose **Edit files and skills** to edit configuration, remove a file, or add a
skill directly in Meridian. **Review changes** shows the sanitized files and
exclusions; **Save changes** creates a revision for future Capsules. Existing
Capsules keep their pinned setup. If another edit changed the setup while you
were editing, saving reports a conflict; close and reopen the editor to load the
latest version before reapplying your changes.

Supported browsers use a read-only folder-access picker and skip dependency
folders such as node_modules without scanning their contents. Other browsers
show their standard file-count confirmation before Meridian filters the files;
the importer explains that prompt in advance. No files are sent until review.
Use **Add skills folder** for a folder such as `~/.agents/skills`. Nested files
are mapped into the selected harness's skills folder. Duplicate destinations
must be resolved explicitly.
