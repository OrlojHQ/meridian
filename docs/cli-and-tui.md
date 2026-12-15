# CLI and terminal dashboard

Meridian exposes the same lifecycle operations through scriptable Cobra
commands and an interactive Bubble Tea dashboard. The dashboard is a client of
the generated public API; it does not load daemon, provider, store, or domain
packages.

## GitHub

`meridian github connect` stores one login for clone, push, and pull
requests. When `gh` is signed in it asks "Use your GitHub CLI login (@user)?"
and stops if you decline. It finds `gh` on `PATH`, in the usual install
locations, and on the login shell's `PATH`. `--gh-path` or `MERIDIAN_GH_PATH`
names an absolute binary. If `gh` is missing, not signed in, or cannot read
its token, the command says which, including the path it searched. `--device`
skips `gh` and shows a device code when the Station has an OAuth client id.
Without a client id it stops after that explanation. `--stdin` reads a token.
`meridian github status` prints the login. `meridian github disconnect --confirm`
deletes it. The token is not printed.

## Launch

Start `meridiand` on its default loopback listener, then run:

```console
meridian tui
meridian tui --harness opencode
```

`--harness` selects that installation pack on New Project. When the
installation has no Projects yet, the dashboard opens that form immediately.
`make try-opencode` builds the OpenCode image, starts the local daemon if
needed, and launches the dashboard with `--harness opencode`.

The dashboard requires terminal stdin and stdout. It fails without emitting
terminal escape sequences when invoked from a pipe, redirected output, or
another non-TTY environment. For automation and noninteractive summaries, use
resource commands with `--json`, for example:

```console
meridian --json project list
meridian --json capsule list PROJECT_ID
meridian --json run list --capsule CAPSULE_ID
```

`--server` and the installation token apply to both the dashboard and
scriptable commands.

On a team mode installation (ADR 0046) the installation token is break-glass
only. Sign in with `meridian login`:

```console
meridian --server https://meridian.example.com login
```

It prints a code to enter at your identity provider, then saves a personal
access token under your user config directory, which later commands use when
`MERIDIAN_TOKEN_FILE` is not set. If the identity provider has no device
sign-in, mint a token under **Account** in the web UI, save it to a file only
you can read, and pass it the same way:

```console
meridian --server https://meridian.example.com --token-file ~/.config/meridian/token project list
MERIDIAN_TOKEN_FILE=~/.config/meridian/token meridian tui
```

A read-only token can list and watch but not change anything.

## Browse, local sync, and Delivery

Ready Capsules expose the supervisor's bounded workspace browser:

```console
meridian capsule files list CAPSULE_ID [PATH] [--after NAME] [--limit N]
meridian capsule files read CAPSULE_ID PATH
```

Private `.git` data, `.meridian-prepared`, symlinks, oversized files, traversal,
and unsupported file types are not readable. `read` writes binary-safe bytes to
stdout; callers decide whether to save or render them.

Local sync streams an authenticated portable archive without putting any token
in the URL:

```console
meridian capsule sync CAPSULE_ID --to /existing/git/worktree
meridian capsule sync CAPSULE_ID --to /existing/git/worktree --force
```

The CLI prints the remote Capsule Git status and bounded diff before mutation.
The target must be the root of an existing Git worktree whose `origin` matches
the Project repository; equivalent GitHub HTTPS/SSH forms are normalized.
Without `--force`, the target must be clean and replacements must already
match. Force mode mirrors non-Git content and deletions, but both modes stage
and validate the full archive in a private sibling directory before publishing,
preserve executable bits and safe relative symlinks, reject special files and
expansion abuse, and never write or remove `.git` or `.meridian-prepared`.

Delivery requires an explicit branch and local approval:

```console
meridian capsule ship CAPSULE_ID \
  --branch feature/reviewed \
  --commit-message "Ship reviewed changes" \
  --yes

meridian capsule ship CAPSULE_ID \
  --branch feature/reviewed \
  --commit-message "Ship reviewed changes" \
  --open-pull-request --title "Reviewed changes" --base main --yes
```

The CLI refuses before API access when `--yes` is absent, prints status/diff,
and binds approval to the freshly inspected Capsule resource version, HEAD, and
tree. Dirty trees require a commit message. Delivery credentials come only from
the Project's named purpose-scoped secrets. TUI browse, sync, and ship controls
are intentionally deferred; use these scriptable commands or the browser review
UI.

A coordinated Thread may propose a Delivery (`meridian-coord propose-delivery
--title TEXT --branch BRANCH`). That creates an unapproved Delivery and never
ships. Approve or reject it as the operator:

```console
meridian capsule approve-delivery DELIVERY_ID --yes
meridian capsule reject-delivery DELIVERY_ID --expected-version N --yes
```

`--yes` is required. Approve inspects Git and binds the exact HEAD and tree.
There is no auto-approve.

## Project-first sessions

The primary session command accepts a Project, structured harness, and first
prompt in one authenticated action:

```console
printf '%s' 'inspect this project' | meridian thread spawn PROJECT_ID \
  --harness opencode \
  --prompt-stdin \
  --name review-session \
  --follow
```

Without `--name`, the Capsule is named from the start of the prompt, as the
web UI names a Thread from its first message. That name is plaintext metadata,
unlike the encrypted transcript; pass `--name` to choose another.

Each accepted mutation reserves stable intent, Capsule, Thread, Run, and
message IDs, then provisions a fresh Capsule and Timeline. `--follow` polls the
durable intent, attaches to the encrypted Thread after promotion, and exits when
the first turn goes idle or the session ends. `meridian thread follow THREAD_ID`
keeps streaming; add `--after SEQUENCE --until-idle` to wait for the turn that
answers the next prompt. Retry an
ambiguous mutation with the same `--idempotency-key`; a replay never allocates
a second Capsule. Capsule-scoped `thread create` remains available for
power-user workflows.

### Leads and subagents

`--lead` gives the new Thread a Coordination Grant, so its agent can start
subagent Threads in their own Capsules and read their reports (ADR 0029):

```console
printf '%s' 'split the review across subagents' | meridian thread spawn PROJECT_ID \
  --harness claude --prompt-stdin --lead --max-children 3 --unattended-limit 4h
```

`--max-children` (default 4, at most 16) and `--max-descendants` (default 8,
at most 32) count spawns in any 24 hours, not over the lead's lifetime.
`--unattended-limit` (default 24h, 5m to 72h) is how long the lead keeps
coordinating after your last message, spawn approval, or grant update; past
it the lead pauses (its grant lapses) until you message it again.
`--lead-deadline` is a deprecated alias. `--max-live-capsules`,
`--max-messages-per-link`, repeatable `--allow-harness` (default: every
structured harness on the Project allowlist, or the lead's harness when the
Project has no allowlist), `--on-deadline` (what a pause does to running subagents:
`cancel_and_pause` or `stop_new_work`), and `--spawn-approval`
(`auto`, the default, or `operator`) bound the grant. With `operator`, each
spawn waits until you approve it (`meridian approvals list` /
`approve` / `deny`). `meridian thread links THREAD_ID` lists a lead's
subagents, `meridian grant show GRANT_ID` shows the grant,
`meridian grant update GRANT_ID --expected-version N` changes limits or spawn
approval, and `meridian grant revoke GRANT_ID --expected-version N` ends it
and stops the subagents (`--keep-subagents` leaves them running).
`meridian capsule list PROJECT_ID --role sub` lists subagent Capsules.
`thread links` shows the latest report and reason separately from the live
phase, so an idle worker that reported a blocker is distinct from a finished one.
A subagent is an ordinary Thread: its permission and input requests come to you, never to its
lead. If you message a subagent directly, the lead's next report wake says so
(without your text), and the message does not count against
`--max-messages-per-link`. The lead or a subagent can
`meridian-coord propose-delivery --title TEXT --branch BRANCH` for its own
Capsule; you still approve that Delivery.

A finished subagent is archived once it has been idle for `--archive-after`
(default 1h, 1m to 720h; `0` disables it). Its Thread moves to paused and its
session ends. If nothing in its workspace is unsaved (its last report changed
no files, or a Delivery of it succeeded), its Capsule is then deleted;
otherwise idle pause stops the Capsule later and the workspace stays. The
transcript always stays. Subagents that need you, failed, or are still
working are never archived. Resume the subagent's Thread to bring it back.
`meridian capsule promote CAPSULE_ID --expected-version N` makes a subagent a
main Capsule: it joins your sidebar, is never archived or stopped by its lead,
and keeps its link so the lead can still message it. `--detach` also closes the
link, now or later. Promotion is permanent and gives the subagent no
coordination authority. `thread links` marks promoted and archived subagents,
and `grant show` prints the archive period.

`meridian thread lead THREAD_ID` makes an existing plain Thread a lead, for a
conversation that turned out to be worth keeping and splitting up (ADR 0059).
It takes the same limit flags as `thread spawn --lead`, without `--lead`,
reads the current version unless you pass `--expected-version`, takes
`--idempotency-key`, and prints the Thread (with `--json`, the grant, the
Thread, and `restarted`). The agent learns its role only when its session
starts, so Meridian restarts the session: now, if the Thread is idle and
waiting on nothing, otherwise before your next message. A running turn is
never interrupted, and the harness resumes its own conversation. The Thread
must be active and belong to a main Capsule that holds no grant; subagents,
promoted subagents that kept their link, and Threads whose grant was revoked
are refused. The conversation keeps everything it already read, including
repository and tool output, and gains the same authority as a new lead.

`meridian thread pin THREAD_ID` pins a Thread you keep coming back to, such as
a lead for one part of a large repository, so the web sidebar lists it above
the Project's other Threads, by name (ADR 0059). `meridian thread unpin
THREAD_ID` clears it. Both read the current version unless you pass
`--expected-version`, take `--idempotency-key`, and print the Thread
(`pinned` in text output, `pinnedAt` with `--json`). Any live Thread of a main
Capsule can be pinned; a subagent cannot until it is promoted. A pin grants
nothing, and archiving or crypto-shredding the Thread clears it.

### Notes

Project notes are Markdown files that reach every Thread of a Project as
files under `$HOME/.meridian/project-notes/` (ADR 0060). Only you write
them; agents propose changes, which you review one at a time.

```console
meridian notes list PROJECT_ID
meridian notes show PROJECT_ID tests [--revision N]
meridian notes edit PROJECT_ID tests [--file note.md|-]
meridian notes history PROJECT_ID tests
meridian notes restore PROJECT_ID tests 3
meridian notes delete PROJECT_ID tests [--with-history]
meridian notes delivery PROJECT_ID all_threads|leads_only|off
meridian notes shred PROJECT_ID --yes
```

`edit` opens `$EDITOR` without `--file` and is refused if the note changed
since it was read. A note is at most 32 KiB; a Project holds at most 32 live
notes and 128 KiB. `delivery` sets which Threads receive them: all Threads
(the default), lead Threads and their subagents, or none. `thread spawn` and
`capsule thread` take no flag for the per-Thread choice yet; the web dialog
has it.

```console
meridian notes proposals [PROJECT_ID] [--all]
meridian notes proposal PROPOSAL_ID
meridian notes approve PROPOSAL_ID --digest DIGEST [--file edited.md]
meridian notes reject PROPOSAL_ID
```

`proposal` prints the note's current text and the proposed text with
control, bidirectional and zero-width characters shown as escapes, a warning
for credential-shaped content, and the proposal's digest. `approve` takes
that digest, so it approves exactly the text you read, and the note's current
revision; a proposal whose note changed since is stale and cannot be
approved. `--file` approves your edited text instead. There is no approve-all
and no reason field. A pending proposal expires after 7 days.

`meridian grant notes GRANT_ID` lists a lead tree's working notes, and
`meridian grant notes GRANT_ID NAME` prints one. `meridian routine create`
and `update` take `--include-notes` to give scheduled Threads the Project's
notes (off by default). Every command takes `--json`.

Inside a Capsule, a lead or subagent uses `meridian-coord write-note NAME
--base REV (--stdin | --content TEXT | --from-file PATH | --delete)`,
`meridian-coord sync-notes`, and `meridian-coord propose-note NAME --base REV`
(also `--from-working-note NAME`). `whoami` lists the states of the Thread's
recent proposals, never their text.

### Board

`meridian board` lists every Capsule across Projects by status: needs you
(oldest first), working, PR open, ready for review, idle, paused and sealed.
Leads show a subagent rollup; subagents stay folded under their lead unless they
need you, in which case they get their own row. `--all` lists every subagent,
`--expand none` lists only main Capsules, and `--project PROJECT_ID` limits the
board to one Project. Rollups also count archived subagents. The browser has the
same view in the browser Inbox at `/ui/` (`/ui/board` redirects there), with "Show all subagents" and a per-lead subagent fold
whose archived subagents sit in an "Archived (n)" fold; the command palette's
"Next item needing me" (`g` then `n` in the browser) cycles through items that
need you, oldest first. The browser
sidebar lists main Capsules, each lead with its subagent rollup, plus subagents
that need you nested under their lead. A subagent's Thread view and its
needs-you board row offer "Promote to main"; a promoted subagent that kept its
link offers "Detach from lead".

The CLI and browser follow `GET /board` continuations automatically. API
clients should reuse the same filters and send `nextCursor` as `cursor` until
it is absent. Each page scans up to 500 Capsules before folding subagents,
so even an empty page can have a continuation. Pages are not a frozen
snapshot; refresh from the beginning after a fleet change.

Inside a lead Capsule the agent uses `meridian-coord`, which official packs
register as an MCP server for Claude Code, Codex, and OpenCode. Pi has no MCP
client, so the Pi pack loads a skill that teaches it the CLI form:
`meridian-coord spawn --name NAME --harness H` (prompt on stdin), `send`,
`wait LINK... | --all`, `result`, `patch`, `status`, `list`, `cancel`, and
`whoami` (allowed harnesses, and any Project harnesses this grant does not
enable). `LINK` is the link ID `spawn` returned or the subagent's name. A subagent uses `meridian-coord report --status done|blocked|failed`
(summary on stdin). Success returns a short JSON receipt with `link.reportSeq`
and `link.lastReportStatus`. Scripts that need the original `reports` array
can pass `report --full` (`full: true` on `meridian_report`).
Reports and patches are untrusted data. The tool talks only to
the Capsule's local mailbox; it holds no credential. A lead is woken with
report headlines (the first 2 KiB of each). Use complete reports directly;
`result` reads the latest full report even after a previous read. `wait`
returns unread reports, including those shown in wakes, once per link even
when both name and ID are given. `result --to-file` and `patch --to-file`
write the report or patch to a private file under `$HOME/.meridian/coord/`
in the lead Capsule, outside
`/workspace`, and print its path instead (16 MiB kept per Capsule, oldest
removed first). `spawn --context-file PATH` (repeatable, at most 8)
attaches a note from `$HOME/.meridian/notes/` in the lead Capsule: the mailbox
appends each file to the prompt as a fenced block, and the prompt with its
notes must still fit 128 KiB or the spawn is refused as `context_too_large`.

See **Board** or **Agents** for progress without asking the lead to narrate
each step. In web chat, expand **Agent activity** for routine reports, queued
tasks and coordination actions. Open a worker's Thread for its full output.
Blocked and failed reports stay visible by name. Ask the lead for a status
update at any time.

## Sessions and Capsules

The dashboard is a Project and Capsule launcher, not a wrapper around each
harness. It opens on a Projects home with the transit mark. Enter opens the
selected Project's Capsule fleet; Esc returns to Projects. The stable header,
contextual footer, and temporary command surface use the terminal as one
composed screen. Inside a Project, Enter hands the terminal to the selected
Capsule's native harness TUI. Deleted Capsules stay off the fleet unless you
show them from the action palette.

At 80 columns the fleet uses the full content width. At 100×20 or larger,
a compact inspector appears beside it with the selected Capsule's harness,
lifecycle, active Run, activity, Moments, failure, and primary Enter action.
At 140 columns the page gains wider gutters rather than filling the space with
more operational chrome. Loading, empty, disconnected, and attach-wait states
keep the same header, body, command slot, and footer anchors. `NO_COLOR`
preserves labels, borders, selection markers, and readable state text without
ANSI color.

`/project` creates a Project (name, repository, harness). Outside a Git
worktree, type `owner/repo` or a clone URL and press Enter to save with the
suggested name, or Tab to enter a different name. Use Shift-Tab to change the
repository source. Saving does not launch a Capsule. When the dashboard
starts inside a Git worktree with an `origin`, the form proposes its directory
name and a portable clone URL; GitHub SSH origins become HTTPS. The fields stay
editable, and `owner/repository` GitHub shorthand is accepted. ← → picks a pack
from the installation catalog. `/switch` opens a Project when more than one
exists, and `/harness` applies more packs later. `/new` asks for a Capsule name
and one applied harness; from Projects home it opens the highlighted Project
first. Use ← → to change harness, then Enter to launch. No first prompt is
required. The daemon creates the Capsule with that pack's allowlisted image,
starts its native PTY profile when Ready, and the dashboard attaches as soon
as the Run is available. Packs labeled **Thread only** (such as `dsh`) can be
applied to a Project, but need `meridian thread spawn` instead of `/new`.

The scriptable equivalent creates and auto-starts without attaching:

```console
meridian capsule create PROJECT_ID review --harness opencode
```

A Project can require a minimum isolation class for every Capsule it creates
(ADR 0050). `meridian project create` accepts the class once at creation; later
commands cannot change it, and the daemon refuses the Project when its provider
verified a weaker class:

```console
meridian project create --require-isolation sandbox
```

Valid classes are `container`, `sandbox`, and `microvm`; a stronger class
satisfies a weaker requirement. `project list` and the other Project output add
`required-isolation=CLASS` when a Project has one.

A Project can also list checks. The commands run inside the Capsule when an
agent finishes, and a failure can be sent back a bounded number of times:

```console
meridian project checks set PROJECT_ID --check "test=make test" --max-attempts 3
meridian project checks show PROJECT_ID
meridian capsule checks CAPSULE_ID --run --follow
```

`capsule get` adds `checks=PHASE` and `attempt=N/M` when the Project has
checks. The terminal dashboard shows the same summary on the Capsule row.
Configuration stays in this command and the desktop Project page.

The fleet shows subagent reports, lead counts and operator requests. Enter
on a permission or input request opens its Thread; use `:` to answer it.
Enter on a failed Capsule shows the full reason and retry instructions.
After addressing the cause, choose `:` → Retry Capsule and confirm with `y`,
or use `meridian capsule retry CAPSULE_ID --expected-version N` with the
current version from `capsule get`. Retrying failed preparation of a spawned
Thread reuses the original task.

Otherwise, Enter on an existing Capsule attaches its active native Run. If the
Capsule is Ready and idle, Enter starts a new Run from its frozen launcher harness and
attaches. Creating/Preparing Capsules wait for their initial Run. A legacy
Capsule without a frozen launcher harness, or a selected profile that is
missing, structured-only, or non-PTY, fails closed instead of opening Meridian
chat.

`/` opens an ephemeral bordered command component; there is no idle chat
composer. `/help` and `/refresh` are the other everyday commands. `:` opens
grouped Capsule, structured Thread, history, Project, and view actions.
Selecting history leaves the launcher for an explicitly labeled structured
history view; Esc returns to the same Capsule. Only one native Run or structured
Thread session can be live in a Capsule at a time. Arrow keys move command
menus; Esc closes them.

## Keybindings

- `j`/`k` or arrow keys: move in the focused list
- `Enter`: open the selected Project, or the selected Capsule's native harness
- `Esc`: return to Projects, or close command entry, a modal, or structured history
- `/`: temporary launcher commands (`/new`, `/project`, `/switch`, `/harness`, `/help`, `/refresh`)
- `:`: grouped actions, including encrypted structured history. Type to
  filter, use arrows to select, and press Enter. Confirm prompts require `y`.
- `PageUp` / `PageDown`: scroll help, Git diffs or a bounded structured transcript
- `r`: refresh immediately
- `Ctrl-O` or `?`: help
- `q` or `Ctrl-C`: leave the dashboard

Single-letter operator keys from earlier builds still work as hidden aliases
on the launcher for one release. They are not advertised in the contextual
footer; prefer `:`. They never steal keys from structured input.

Forms validate required fields before sending an API mutation and use the
Capsule resource version shown by the latest dashboard refresh. A conflict
means the resource changed; refresh and review its current state before
retrying. Rewind creates a new Timeline and does not delete later history.

The dashboard polls fleet summaries, preserves selection where possible,
and keeps the last snapshot visible while reconnecting. It fetches details for
the selected Capsule and transcript blocks only for the selected Thread.
Unchanged polls reuse those details; `r` forces a fresh read. Provider identity and
resource usage are displayed as unavailable because the current public API
does not expose them; no values are inferred.

Thread replay also preserves the durable message cursor. Duplicates are
discarded, streamed assistant deltas are collapsed, and an authoritative final
message replaces matching deltas. Transcript rendering is bounded. Tool and
unknown blocks are summaries/text only, and terminal control characters are
removed before display. A replay gap is explicit and is never filled by
scraping PTY output.

Thread mutation clients must retry with the same idempotency key after an
ambiguous transport or daemon failure. A durable content-free delivery
acknowledgement distinguishes a pending persisted message from one already
accepted: retry may deliver the pending message once, but an acknowledged
replay does not resend it. Startup recovery never auto-sends Thread input.

When a structured session reaches a terminal state, its Thread becomes
`paused`; resume starts a new adapter session from the latest encrypted resume
state. This frees the Capsule's single active-Thread slot without archiving or
deleting history.

Transcript `locked` means the daemon installation key is missing or does not
match; restore the correct operator key and retry. `corrupt` means the encrypted
transcript failed validation; stop using that Thread and restore from a trusted
backup. Neither state displays ciphertext or key identifiers.

The local daemon decrypts requested transcript pages for the trusted local
user. Encryption protects SQLite and backups at rest; it is not an
authorization boundary against local daemon/API access.

## Native PTY attach

The dashboard releases the terminal and starts the existing native
`meridian run attach` command after `/new` or Enter. Bubble Tea does not proxy
or render PTY bytes. When attachment ends, the dashboard reacquires and redraws
the terminal, restores the selected Capsule, and briefly reports
`Detached · Run still active`.
This path remains independent from structured Threads: structured text is
consumed only through Thread block APIs and is never PTY-scraped.

Before handoff, Meridian identifies the Capsule and harness in the local
terminal title when the terminal supports OSC titles. It restores a Meridian
Project title on detach, disconnect, and attach errors. If a harness emits its
own title, attach reasserts the Meridian title after the complete output frame.
The remote frame is written unchanged and Meridian does not parse or filter it.
Standalone callers can set `--title` and `--restore-title`, or disable this
local metadata with `MERIDIAN_TERMINAL_TITLE=0`. `NO_COLOR` does not disable
terminal titles.

Press `Ctrl-P`, release it, then press `Ctrl-Q` to detach locally. `Ctrl-\` and
`Ctrl-]` are alternatives. `Ctrl-C` remains a byte sent to the remote PTY
while attached. When the remote Run exits, attachment returns to the dashboard
after rendering its final output. On an abnormal disconnect, attach reports the
highest rendered output cursor:

```console
meridian run attach RUN_ID --after CURSOR
```

Terminal mode is restored before attach errors are printed, including on
server failure, cancellation, `SIGTERM`, `SIGHUP`, and `SIGQUIT`. Replay gaps
are reported on the diagnostic stream without mixing the notice into PTY
output.

## Security boundary

PTY bytes and Git diffs are untrusted content and may contain secrets. They are
not written to normal durable events or logs. Attach tickets remain short-lived
and Run-scoped.

The Docker provider remains for trusted, single-user local development only.
It is not an untrusted multi-tenant isolation boundary, and Capsule workloads
must never receive the host Docker socket.
