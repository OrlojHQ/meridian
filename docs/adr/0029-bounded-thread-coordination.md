# ADR 0029: Coordinate child Threads under an operator grant

- Status: Accepted
- Date: 2026-11-07
- Amends: ADR 0001
- Extends: ADRs 0012, 0013, 0016, 0019 and 0025

## Context

ADR 0001 excludes delegation and multi-agent orchestration. Users nonetheless
run many Capsules for one goal and track them by hand, and coding harnesses
can plan and split work themselves. The missing piece is not a planner but a
bounded, auditable way for one structured Thread's agent to start, message,
wait on and cancel other Threads, and receive their results, without giving a
hostile Capsule a credential, a host runtime API or control-plane authority.

Three ways to carry a request out of the Capsule were considered:

| Option | Verdict |
| --- | --- |
| Mount the installation bearer or a scoped API token in the Capsule | Rejected. Standing authority readable by any hostile process; the bearer is installation-wide (ADR 0015). |
| HTTPS callback from the Capsule to a host coordination gateway with a leased token | Rejected. Needs a Capsule-reachable host origin, adds Capsule-to-host ingress, puts an exfiltratable bearer in the environment and conflicts with deny-by-default egress. |
| New frame kinds in `meridian.adapter.v1` | Rejected. Harness tools cannot emit adapter frames, so the adapter would have to intercept tool calls, widening a deliberately closed protocol. |
| The daemon pulls requests from a `capsuled` mailbox | Chosen. No credential exists in the Capsule; the requester is the Capsule whose private transport the daemon dialed. |

## Decision

- Amend ADR 0001: Meridian may provide bounded parent/child Thread
  coordination. It still does not implement DAG or workflow engines, task
  routing, planning or an agent loop. The hosted harness decides what to
  delegate; Meridian enforces whether it may.
- An operator-created Coordination Grant, bound to one lead Thread and created
  in the same transaction as that Thread, is the only source of coordination
  authority. It fixes the Project, an allowed harness subset of the Project's
  structured allowlist (default: the lead's harness), depth (1), per-parent
  fan-out (default 4, at most 16), total children (at most 32), live child
  Capsules (at most 16), messages per link (default 50, at most 500), an
  absolute deadline (default 24 hours, 5 minutes to 72 hours) with a deadline
  action, and the spawn approval mode (`auto` or `operator`). Only the operator
  creates, updates or revokes a grant. The operator may loosen or tighten
  limits after creation. Switching `spawnApproval` to `auto` does not start
  spawns already waiting for approval.
- Capsules hold no coordination credential. `meridian-coord`, a CLI and stdio
  MCP server installed in Capsule images, writes requests in the closed,
  versioned, bounded `meridian.coord.v1` protocol to a `capsuled` mailbox on a
  private Unix socket (`$HOME/.meridian/coord.sock`, mode 0600 in a 0700
  directory). The mailbox refuses every request as `coordination_disabled`
  until the daemon configures it for a lead or a subagent and again once the
  grant ends.
  `meridiand` long-polls it over the existing authenticated
  private Capsule transport, identifies the requester by that channel and
  validates each request against the grant, Project policy and the
  requester's links. Capsules never call the public API and no Capsule-to-host
  route is added.
- The mailbox bounds pending requests (64, 2 MiB), request rate (30 a minute),
  record size (256 KiB, prompts 128 KiB) and the reply cache (128 entries),
  and rejects unknown fields. Every mutating request carries a Capsule-scoped
  idempotency key that the daemon records with a digest of the request before
  side effects; a reused key with different content is a conflict.
- A child is an ordinary Project Thread in its own fresh Capsule (ADR 0016),
  linked to its parent by a ThreadLink with an operator-visible name limited
  to `[a-z0-9-]{1,48}`. A Capsule may address only links whose parent is its
  own Thread. With depth fixed at 1, children receive `report`,
  `propose-delivery`, and `whoami`; they cannot spawn, send, wait, cancel,
  list, result, or patch.
- Every Capsule carries an immutable, content-free `role` of `main` or `sub`.
  Sub-Capsules record their lead Thread and link. The UI nests subagents under
  their lead and labels them; `role` is presentation only, is never read by an
  authorization check, and never suppresses attention. A subagent's permission
  and input requests are answered only by the operator.
- A prompt may cross into a Capsule from an explicit client mutation or from a
  coordination request accepted under an active grant. Delegated prompts carry
  encrypted `from_lead` provenance and are never shown as operator input.
  Startup recovery never invents a send; a still-pending accepted request may
  be replayed under its idempotency key.
- Child results return as bounded reports: the daemon derives a report from
  the child's own encrypted transcript (the last assistant message, at most
  16 KiB) when a turn ends, the session ends or the link closes, unless the
  child sent an explicit `report` (`done`, `blocked`, or `failed`) that
  overrides that default. The lead reads reports through `wait` or `result`;
  unread reports wake an idle lead with one coalesced `from_subagents`
  prompt, framed as untrusted data and re-encrypted under the lead's key.
  Delivery acknowledgements are content-free sequence numbers. `patch`
  returns a bounded `git format-patch` series plus the working-tree diff from
  the child's Capsule (default 1 MiB, max 4 MiB), produced with hooks
  disabled. Patch bytes are never stored. Link views carry only HEAD, base
  commit, and a content-free diffstat. Reports and patches are hostile
  input to the lead.
- Revocation, deadline and cancellation are daemon-side state changes that
  take effect on the next request without Capsule cooperation. Closing a link
  by cancellation or revocation cancels the child's run and then pauses its
  Capsule. Closing a link never deletes a transcript, and deletes a child
  Capsule only on the paths the amendments below name (operator remove,
  finished-subagent cleanup, and deleting the lead). An
  optional installation cap (`--max-live-capsules`) refuses coordinated
  spawns when the installation already runs that many Capsules.
- Coordination is advertised only where the provider implements structured
  transport and the mailbox end to end (Docker and Agent Sandbox). Audit
  events for grants, links, forwarded messages, reports and rejections carry
  identifiers, codes and sizes only. Metrics and traces remain content-free.
- Amendment, board and operator notices: `GET /board` lists every Capsule's
  status from Capsule, Thread, Run, Delivery and link rows plus the existing
  in-memory Thread attention (ADR 0025). It reads no transcript text beyond
  that derivation, polls no Git state, and grants nothing; subagents that need
  the operator are listed under their own name. When the operator messages a
  subagent directly, its active link counts the message (`operatorMessages`,
  a plaintext counter) outside `maxMessagesPerLink`, and the lead's next
  report wake says that the operator messaged that subagent and how many times,
  never what was said, although the subagent's own next report may repeat it.
  A notice never wakes a lead on its own. Messages to a
  subagent whose link has closed are not counted and leave the link untouched,
  so resuming a stopped subagent does not restart its stop window.
- Not in this decision, and left for later ADR amendments: depth above 1
  and queueing spawns over capacity. Auto-archive and promotion are covered
  by the subagent lifecycle amendment below. Operator spawn approval and grant
  updates are covered by the amendment after that. Explicit reports and
  bounded patches are covered by the amendment after that. Proposed Deliveries
  are covered by the amendment after that. Delivery approval under ADR 0020 is
  unchanged: an agent may propose a Delivery, and only the operator can approve
  it.

> **Amended by ADR 0059.** The absolute grant deadline described here and in
> the amendments below was replaced by an unattended limit, and the total
> children limit now counts a rolling 24-hour window. See "Amendment:
> unattended limit replaces the deadline" at the end of this ADR. Wakes now
> carry report headlines instead of full reports, and `patch` and `result`
> can write to a file in the lead Capsule; see "Amendment: headline wakes and
> coordination files". A new grant that names no harnesses allows every
> structured harness on the Project allowlist, not only the lead's harness;
> see "Amendment: a new grant allows the Project's structured harnesses".
> The text above is kept as decided at the time.

## Consequences

Users can hand a goal to one lead and supervise the resulting tree, with the
lead as their point of contact and every child remaining a normal reviewable
Thread. Revocation needs no token rotation, and coordination works under
deny-by-default egress.

Any process in a granted Capsule can spend the grant's allowance and send
hostile prompts to its children, and hostile child reports can prompt-inject
the lead. Grants bound but do not prevent cost amplification. Reports copy
child content into the lead transcript, so crypto-shredding a child does not
erase copies already delivered to its lead. Pull-based delivery adds one
long-poll per coordinating Capsule and some latency. This ADR does not claim
untrusted multi-tenant isolation.

## Amendment: OpenCode and Pi leads

Every official pack except `dsh` now exposes `meridian-coord` to its
structured profile, so OpenCode and Pi Threads can lead. (`dsh` followed in
the amendment below.)

- OpenCode registers it as a stdio MCP server in the `mcpServers` list the
  ACP adapter sends on `session/new` and on resume, from the profile's
  `--mcp-server` entry, like the Claude Code and Codex profiles. The
  alternative, an `opencode.json` or `OPENCODE_CONFIG` file, would be
  written into or merged with repository-controlled configuration and would
  outlive the session; the ACP list is per session and comes only from the
  trusted image profile.
- Pi 0.87 has no MCP client. The Pi pack ships a `meridian-coord` Agent Skill
  that describes the CLI, and the structured profile loads it with `--skill`.
  The agent runs the CLI with its bash tool. The skill is instructions only;
  it adds no executable and no authority.
- Pack skills are trusted image content. The pack installer accepts only
  `skills/<name>/SKILL.md` regular files of at most 16 KiB with matching
  `name` and a `description`, and installs them read-only under
  `/usr/local/share/meridian/<pack>/skills/`.

Registration changes how the agent discovers the tool, not what any process
in a Capsule may do: `meridian-coord` was already on every Capsule's `PATH`
and the mailbox still refuses everything outside an active grant.

## Amendment: DeepSeek Harness leads

The `dsh` structured profile registers `meridian-coord` the same way as
OpenCode: one `--mcp-server` entry in the trusted image profile, sent in the
`mcpServers` list of ACP `session/new` and of the resume call. Every official
pack now exposes the tool, so a `dsh` Thread can lead. Nothing is written
into `dsh`'s home or the workspace for it, and the Cordis patch that
`capsuled` writes for a provider connection is unchanged. A `dsh` child
needs a usable provider connection like any other `dsh` Thread.

## Amendment: subagent lifecycle

Finished subagents are archived automatically, and the operator can promote a
subagent to a main Capsule.

- **Auto-archive.** A grant's `archiveAfter` (default 1 hour, originally 24
  hours; see the cleanup amendment below; 0 disables
  it; otherwise 1 minute to 30 days in whole seconds) can be changed later by
  the operator, like the other grant limits. A subagent is archived once it has been idle for that long
  after it finished: its link is active and its last report is `turn_ended`
  or `done`, or its link closed as cancelled, ended or revoked. Subagents that need the
  operator, are working, have a delivery in flight, failed (report, Run or
  Capsule), or were promoted are never archived; failed subagents stay until the
  operator acts. A daemon sweep every 30 seconds marks the link `archivedAt`,
  moves an idle Thread to `paused` and cancels its session, and leaves the
  Capsule to ADR 0019 idle pause. `paused` rather than `archived` keeps the
  subagent resumable. Archiving never sends a message, never deletes a
  workspace or transcript, and never resumes a stopped Capsule. The link is
  marked before the session is cancelled, and the report scan skips archived
  links, so ending the session is not reported to the lead as the subagent
  ending. Resuming the subagent's Thread clears `archivedAt`. While archived,
  the lead's `send` is refused as unavailable; only the operator brings a
  subagent back.
- **Promotion.** `POST /capsules/{id}/promote` turns a sub-Capsule into a main
  Capsule (`promotedAt`). By default the link stays open, so the lead can
  still message the subagent and still receives its reports. `detach` also
  closes the link as `detached`; a promoted Capsule that kept its link can be
  detached later. A detached Capsule leaves the tree's live-Capsule count and
  counts only toward installation limits. Promotion is permanent; there is no
  demote. A promoted subagent is never auto-archived, and closing its link by
  cancellation or revocation no longer stops it, because the operator has
  taken it over. Promotion grants no coordination authority: the Capsule
  gets no grant of its own and its agent's requests are still refused.
- **Store rules.** Triggers allow a Capsule's role to change only from `sub`
  to `main` with `promotedAt` set, and its lead and link to be cleared only
  together, on a promoted Capsule. A link's `promotedAt` is permanent, a link
  can close as `detached` only once promoted, and a link is never archived
  and promoted at once. Promotion and archive events carry identifiers only.
- **Presentation.** The sidebar and Inbox list main Capsules
  (`role=main`) plus subagents that need the operator or whose lead is gone,
  and take every lead's rollup from one board read, so hidden subagents add no
  per-Capsule polling. Rollups count archived subagents (also counted as done),
  and the board and the lead's Subagents panel fold them under "Archived (n)".
  A promoted Capsule is its own row, labelled as promoted from its lead, and
  is badged in the lead's fold while it keeps its link.

## Amendment: terminology

A lead Thread's children are called subagents, pairing with the lead agent
that starts them; earlier revisions of this ADR called them helpers. The
rename covers the API, CLI, browser, `meridian-coord` and documentation.
Two stored names keep the old word: migration `0016_helper_lifecycle.sql`,
whose file name is recorded in `schema_migrations`, and the coordination
origin kind `from_helpers` inside transcripts encrypted before the rename,
which reads back as `from_subagents`. Neither changes authority.

## Amendment: operator spawn approvals and grant updates

The operator can require a click before each spawn starts, and can change an
active grant's limits.

- **Spawn approval.** `spawnApproval: auto` (the default) starts each accepted
  spawn. `operator` records the child Capsule, encrypted prompt and ThreadLink
  as `pending_approval` and does not provision it until
  `POST /coordination-requests/{id}/approve`. Deny closes the link as `denied`
  without deleting the Capsule; the spawn still counts toward
  `descendantsCreated`. Pending children do not count as live, are skipped by
  recover and intent lookup, cannot be promoted, and surface on the board as
  `needs_you` / `spawn_approval`. Switching a grant to `auto` leaves already
  queued spawns queued. The lead may cancel a pending spawn. Capsules cannot
  approve or deny their own requests.
- **Grant updates.** `PATCH /coordination-grants/{id}` lets the operator loosen
  or tighten spawn approval, fan-out, descendants, live Capsules, messages per
  link, allowed harnesses, remaining deadline, deadline action and
  `archiveAfter`. Identity (project, lead, depth, createdAt) stays fixed.
  Deadline is remaining time from now, between 5 minutes and 72 hours, and
  cannot pass `createdAt+72h`. Only an active grant can be patched. Every
  mutation uses `expectedResourceVersion` and `Idempotency-Key`.

## Amendment: subagent reports and patches

A subagent can send an explicit result to its lead, and the lead can fetch a
bounded patch of the subagent's git work. Report text and patch bytes are
hostile.

- **Explicit report.** `report {status: done|blocked|failed, summary}` is a
  mutating, Capsule-scoped request a subagent mailbox will relay. The summary
  (at most 16 KiB) is persisted as an assistant response on the child's
  encrypted transcript and is not delivered to the child's harness. It
  becomes `ThreadLink.last_report_status` and overrides the turn-end default
  until a later assistant message is recorded (since "a report settles its
  turn" below, one that follows a new prompt). Ending the child's session
  without a new assistant message does not replace `done`, `blocked`, or
  `failed`. `done` is an archive-eligible finish, like `turn_ended`.
  `blocked` and `failed` stay until the operator or a later report. Leads
  cannot report.
- **Mailbox for subagents.** The daemon enables the mailbox on a Ready
  sub-Capsule with `role=sub` and `depth=1`. Subagents see `report`,
  `propose-delivery`, and `whoami`. The lead still cannot approve a subagent's permission or
  input requests. meridiand polls Ready children the same way it polls the
  lead: pull-only, no Capsule credential, not counted as activity.
- **Patch.** `patch {link, maxBytes}` is a lead-only remote read. `capsuled`
  runs `git format-patch --stdout` from the child's stored `base_commit`
  (HEAD when the Capsule became Ready) plus `git diff HEAD`, with
  `core.hooksPath=/dev/null` and no shell. Default 1 MiB, maximum 4 MiB;
  oversized output is truncated and flagged. The response includes HEAD,
  base commit, and a content-free diffstat. Patch bytes are never written to
  SQLite; only those counts and SHAs are. The board still does not poll Git.
- **Store.** Migration 0018 widens `last_report_status` with `done` and
  `blocked`, records `base_commit`/`head` (lowercase hex, 7–64) and
  non-negative diffstat counts, and allows coordination request kind
  `report`. `base_commit` is immutable once set. Report summaries stay in
  transcript ciphertext.

## Amendment: proposed Deliveries

A coordinated Thread may propose a Delivery of its own Capsule for the
operator to approve. The agent never ships.

- **`propose-delivery {title, body, branch}`.** Mutating and Capsule-scoped.
  Lead and subagent mailboxes both relay it. meridiand inspects git, refuses
  a protected or default branch, and persists a Delivery in state `proposed`
  with `proposedBy: agent`. Title (≤512) and body (≤64 KiB) are hostile
  plaintext. They are stored as bounded PR metadata the same way operator
  ship already stores them. The mailbox response is content-free: id, state,
  and branch. Expected HEAD, tree, Capsule version, and `approvedAt` stay
  empty until the operator approves. The proposal does not acquire the
  capture lock, does not check delivery secrets, and is never executed.
  Recovery skips `proposed` and `rejected`. One proposed or in-flight
  Delivery at a time per Capsule.
- **Operator approval.** `POST /deliveries/{id}/approve` binds
  `expectedResourceVersion` (the Delivery), `expectedCapsuleVersion`,
  `expectedHead`, and `expectedTree`, optionally edits title/body/branch, and
  then follows the existing queued execute path (ADR 0020).
  `POST /deliveries/{id}/reject` is terminal. Both are installation-bearer
  operator APIs; a Capsule cannot call them. There is no auto-approve.
- **Board.** A proposed Delivery is `needs_you` / `proposed_delivery`. The
  UI sanitizes title and body before display and requires the operator to
  type `approve` and bind the freshly inspected HEAD and tree. Auto-archive
  still skips a Capsule that needs the operator or has a Delivery in flight.
- **Store.** Migration 0019 rebuilds `deliveries`: states `proposed` and
  `rejected`, `proposed_by` agent|operator, `approved` 0|1, nullable approval
  facts until approve, and identity that keeps `proposed_by` immutable.
  Approval fields may change only from `proposed`.

## Amendment: operator removes one subagent

The operator can stop and remove a single subagent without revoking its
lead's grant. Grant-wide revocation stays the only way to stop the lead from
spawning.

- **`POST /thread-links/{id}/remove`.** An installation-bearer operator API
  with `expectedResourceVersion` and an idempotency key; there is no
  coordination request kind for it, so no Capsule can call it. It closes that
  one link as `cancelled` with a failed/cancelled report, the same record the
  lead's own `cancel` writes, so the lead hears that the subagent was
  cancelled. It then cancels the subagent's session and deletes its Capsule
  once no Run is active there. The grant, its limits, and sibling links are
  unchanged; the deleted Capsule leaves the live Capsule count, so the lead
  can spawn into the freed slot.
- **Closing a link alone never deletes a Capsule.** This remove is the
  operator's explicit Capsule delete, scoped to a subagent: the workspace goes
  with the Capsule and encrypted Thread history is kept, exactly as
  `POST /capsules/{id}/delete`. Lead cancel, the lead's own revocation, the
  deadline, and auto-archive still only cancel and pause; the later
  amendments add finished-subagent cleanup and deleting the lead.
- **Refusals.** A promoted subagent is a main Capsule and is refused; the
  operator deletes it from its Capsule. A Capsule that is not running while a
  session is still live is refused before anything changes, because ending a
  session needs the Capsule running and deletion waits for the session.
- **Ordering and crashes.** The link closes first, in one transaction with
  the replay record. Deletion is attempted in the request and retried by the
  coordination tick while the session finishes cancelling. The pending
  deletion is held in memory only: if the daemon restarts, or the session does
  not end within the cancel grace, the closed link falls back to the existing
  cancel-and-pause sweep, and the operator can remove it again. Nothing is
  left running in either case.
- **Visibility.** Link views carry a derived, content-free `capsuleRemoved`
  flag. The lead's Agents panel moves removed subagents to a Removed fold and
  offers the per-row stop only on subagents that are neither promoted nor
  removed.

## Amendment: the live limit is the one the operator sees

Leads behave like hosted cloud-agent coordinators: the lead starts subagents
without asking, and the limit the operator sees and adjusts is how many run
at once.

- **Defaults.** The default grant deadline is 24 hours instead of 8, so a lead
  started from the web UI rarely ends mid-task. Fan-out, total, live, message
  and deadline hard bounds are unchanged, and the schema still enforces them.
- **Panel.** The lead's Agents panel no longer shows a started-of-total meter.
  Its settings button holds a "Run at once" choice (1 to 16, patching
  `maxLiveCapsules`), the spawn-approval switch, and a line with the lifetime
  total and the time left. Removing a subagent frees a live slot, so the live
  limit is the one an operator meets in practice.
- **Why the limits stay.** Hosted coordinators bound runaway leads with
  account concurrency caps and billing. Meridian runs subagents on the
  operator's own machine with the operator's provider credentials, so the
  grant's limits are the only bound on a compromised or looping lead. They
  stay enforced; only their presentation and the deadline default change.

## Amendment: finished subagents are cleaned up

Subagents do one task and report back. Once one is done, its Capsule has no
further use, so auto-archive now also deletes it when deleting loses nothing.
Main Capsules the operator starts are unchanged and keep idle pause.

- **When.** After the archive sweep has archived a subagent and its session
  has ended, the same sweep deletes the subagent's Capsule if its workspace
  holds nothing unsaved: its last report's diffstat changed no files, or the
  latest Delivery of that Capsule succeeded. A subagent with unsaved changes
  is archived and paused exactly as before and kept until the operator
  removes it, promotes it, or resumes it.
- **Default.** `archiveAfter` defaults to 1 hour instead of 24, so a finished
  subagent is gone about an hour after it last did anything. The operator
  changes it per lead in the Agents panel (15 minutes, 1 hour, 4 hours, 1
  day, or Never) or with `--archive-after`. 0 disables archiving and cleanup.
  Existing grants keep their stored value.
- **What stays.** The link and the subagent's encrypted Thread history stay,
  as with any Capsule delete. No report is written, so the lead is not woken;
  its `send` to an archived subagent was already refused and stays refused.
  Link views mark the subagent `capsuleRemoved`, the lead's rollup stops
  counting it, and the Agents panel moves it to the Removed fold.
- **Durability.** The deletion is derived from stored state (archived link,
  live sub-Capsule, saved work) and retried every sweep, so a daemon restart
  only delays it. A session that is still stopping is refreshed from the
  runtime first; deletion waits for it to end.
- **Trust.** The diffstat comes from the Capsule and is untrusted. Understating
  it can only delete that subagent's own workspace, which the Capsule could
  already destroy. Promoted and failed subagents, and subagents that need the
  operator or have a Delivery in flight, are never archived and so never
  cleaned up.

## Amendment: unattended limit replaces the deadline

ADR 0059 section 1 replaces the absolute deadline so a lead conversation can
last weeks. The bound on a runaway lead moves from grant age to unattended
time plus a rolling spawn window.

- **Unattended limit.** A grant records `lastOperatorAt` and
  `unattendedLimit` (default 24 hours, 5 minutes to 72 hours, whole seconds),
  which replace `deadlineSeconds` and `deadlineAt`. Only operator API calls
  move `lastOperatorAt`: a message to the lead Thread, approving a spawn, and
  `PATCH /coordination-grants/{id}`. Wakes, reports, routines, and every
  coordination request leave it alone.
- **Lapse.** Once `now - lastOperatorAt` passes the limit, the grant is
  lapsed: mutating mailbox requests are refused as `coordination_lapsed`,
  reads still answer, the lead is not woken with reports, and the
  coordination loop applies `onDeadline` once (`cancel_and_pause` closes open
  links as revoked so the sweep cancels and pauses subagents;
  `stop_new_work` leaves them running; queued spawns close either way). The
  store keeps the grant `active` with `lapsed_at` set, and the API presents
  it as `lapsed`. The next operator message to the lead, or a grant update,
  clears `lapsed_at` and reopens it. Revocation and `lead_ended` stay
  terminal; idle pause of the lead ends nothing. `expired` remains only on
  grants that passed a deadline before this amendment.
- **Rolling window.** `maxDescendants` (default 8, at most 32) counts spawns
  created in the last 24 hours instead of over the grant's lifetime. With
  depth fixed at one every spawn is the lead's own child, so the fan-out
  check (`maxChildren`) counts the same window; counting every sibling ever
  would have kept a lifetime cap of at most 16. Denied, cancelled, and
  removed spawns still count while they are in the window.
  `descendantsCreated` stays as a lifetime count for display, and grant views
  add `spawnsInWindow`. Live Capsules, depth, and messages per link are
  unchanged.
- **Migration.** Migration 0036 adds the attendance columns and drops
  `deadline_at`. Active grants take their remaining deadline, capped at 72
  hours and at least 5 minutes, as the limit, with `lastOperatorAt` set so
  they still stop when their deadline would have passed. Triggers refuse a
  `lastOperatorAt` that moves backwards, an unparsable one, and any change to
  an ended grant's attendance fields.
- **Interfaces.** `meridian thread spawn --lead` and `meridian grant update`
  take `--unattended-limit`; `--lead-deadline` is a deprecated alias with the
  same meaning ("lapse this long from now"). The API refuses
  `deadlineSeconds` with a message naming `unattendedLimitSeconds`. The
  `meridian.coord.v1` `whoami` field `deadlineAt` keeps its name, because
  Capsule mailboxes decode configuration strictly, and now carries when the
  grant lapses as of its last configuration. The lead's Agents panel shows
  spawns in the current window and "pauses after N without you", lets the
  operator change the limit, and shows a lapsed lead as Paused.

## Amendment: headline wakes and coordination files

ADR 0059 section 3 keeps large coordination output out of a lead's
transcript, so a lead conversation that lasts weeks fills its context more
slowly.

- **Headline wakes.** A wake lists each new report's subagent name, link,
  status, reason, content-free diffstat, and the first 2 KiB of its summary,
  at most 16 reports and 16 KiB in all (formerly 8 full reports and 64 KiB).
  A complete summary is labeled `[complete]`; cut summaries point to
  `result`. Use a complete summary directly unless a newer sequence or an
  explicit reread is needed. Reports that do not fit are counted and remain
  pending.
- **Batching.** On the two-second coordination tick, an eligible idle lead
  wakes after four quiet seconds. While another active, unarchived sibling
  has yet to report for the first time, allow it to join the batch. In either
  case the oldest pending report makes the batch due at ten seconds. This
  uses the lead's tree, not prompt similarity; an unrelated first task can
  add latency up to that cap. A pending `blocked` or `failed` report
  bypasses both delays. Show these first, then routine reports, oldest first
  within each group. The window uses the latest pending sequence per link,
  rechecked after refreshing mailbox reads. Neither urgency nor age overrides
  the grant, operator attention, active-turn or wake-size limits.
- **Quiet coordination.** The board and Agents panel derive progress from
  link phase and Thread attention. Progress needs no lead prompt. A report,
  including a fallback `turn_ended` that may contain the only answer, still
  reaches the lead. Briefs and wake instructions ask for one concise update
  for related outcomes, not a narration of the handoff. Work queue dispatch
  still sends the task; PR failures, closed/merged notifications, direct
  questions and approval routes remain independent.
  The browser groups adjacent routine report wakes, queue dispatches and
  recognized successful coordination receipts under **Agent activity**.
  Mixed and urgent batches retain a separate marker naming all exceptional
  statuses. This is presentation only: it neither reads the mailbox nor
  changes the encrypted transcript. The lead chooses its words; no classifier
  suppresses assistant prose. Only an exact echo immediately following the
  original wake is redundant.
- **Report receipts.** The MCP and CLI tools omit `reports` from successful
  `report` replies by default. `link.reportSeq` and `link.lastReportStatus`
  identify the latest result. `full: true` or `--full` restores the original
  reply. This is local formatting, not a change to `meridian.coord.v1`, the
  request key or digest, the stored report, or error handling.
- **Delivery.** A report is marked delivered only when `wait` or `result`
  returns it, never by a wake. Migration 0037 adds a content-free
  `report_headlined_seq` that a wake moves in the same transaction as its
  message. A report that was headlined and not yet read does not wake the
  lead again; the next wake for something new lists it as still unread (since "a report
  settles its turn" below, only if its headline was cut).
  `wait` resolves aliases and returns each matching unread link once in
  first-requested order, even if both name and ID were passed. `result`
  always returns the latest report, even if already read.
  Operator notices are unchanged and still never wake a lead on their own.
- **`toFile`.** `patch` and `result` accept `toFile: true` in
  `meridian.coord.v1`, `meridian_patch` and `meridian_result`, and
  `--to-file` on the CLI. The lead Capsule's own mailbox handles it: it strips
  the field before relaying a patch request, so meridiand never sees it, writes
  the bytes to `$HOME/.meridian/coord/<link>/<seq>.patch` or `<seq>.md`
  (directories 0700, files 0600; `seq` is the link's latest report sequence,
  and a later fetch at the same sequence replaces the file), and returns
  `file`, `fileBytes`, HEAD, base commit and the diffstat instead of the
  content. An empty patch writes no file. Files are capped at 16 MiB per
  Capsule, oldest removed first. A report written to a file counts as read.
  Patch bytes are still never written to SQLite.
- **Lead brief.** The lead brief and the Pi skill tell the lead to read
  diffstats before patches, use `toFile` and the shell for large output,
  spawn a reviewer subagent rather than reading a large diff, and keep a
  running notes file in `$HOME/.meridian/notes/`.

## Amendment: notes attached to a spawn

ADR 0059 section 4 lets a lead attach its own notes to a spawn instead of
retyping shared conventions and findings into every prompt.

- **`contextFiles`.** `spawn` accepts `contextFiles` in `meridian.coord.v1`
  and `meridian_spawn`, and repeatable `--context-file` on the CLI: 1 to 8
  distinct slash-separated paths of at most 255 bytes, relative to
  `$HOME/.meridian/notes/` in the lead Capsule, with no empty, `.` or `..`
  element, backslash, or control character. No other request accepts it.
- **Resolution.** The lead Capsule's own mailbox reads each file through an
  `os.Root` on the notes directory (which must be a real directory outside
  `/workspace`, not a symlink), accepts only regular UTF-8 files without NUL,
  and appends each to the prompt under a `## Notes attached by the lead`
  heading as `### <path> (<n> bytes)` followed by a backtick fence one longer
  than the longest backtick run in the note (at least three). It then removes
  the field and relays an ordinary spawn. meridiand refuses a spawn that
  still names `contextFiles`.
- **Limits.** The combined prompt must fit the existing 128 KiB limit. A
  spawn that does not fit is refused as `context_too_large`, never cut. A
  missing file or notes directory is `not_found`; any other unreadable path
  is `invalid_request`. Messages name the path, never the content.
- **Provenance and storage.** The combined prompt is encrypted and delivered
  under `from_lead` provenance like any prompt. Meridian stores nothing new.
- **Idempotency.** The mailbox reads the files again on each retry and the
  key's digest covers the combined prompt, so a retry with the same key after
  a note changed is a `conflict`, not a second spawn.

## Amendment: existing Threads become leads

ADR 0059 section 2 lets the operator give an existing plain Thread a grant,
so "created in the same transaction as that Thread" no longer holds for
every grant.

- **`POST /threads/{threadId}/coordination-grant`.** An operator-only API
  (a user principal; the break-glass admin, a Capsule, and the system see the
  Thread as not found) with `expectedResourceVersion` and an
  `Idempotency-Key`. It takes the same policy as a new lead and gives the
  same authority. No `meridian.coord.v1` verb reaches it.
- **Refusals.** The Thread must be active, in a main Capsule with no lead or
  link, with a structured harness on the Project's allowlist. A Thread or
  Capsule that holds any grant, including a revoked one, is refused, so
  revocation stays terminal and a Capsule has at most one grant.
- **Role delivery.** The daemon stops and resumes the session with the lead
  role under ADR 0058's renewal conditions, now or before the next prompt.

## Amendment: a report settles its turn

Harnesses almost always end a turn with a closing reply after the subagent
calls `report`. Under the explicit-report rule above, that reply was a later
assistant message, so it became a second `turn_ended` report: the lead woke a
second time with the same content, and the link lost its `done`, `blocked`, or
`failed` status.

- **Closing reply.** An explicit report now settles the turn that made it. A
  later assistant message replaces it only when a user prompt (a lead `send`
  or an operator message) reached the subagent after the report. Until then,
  ending the turn or the session records nothing new, as when there was no
  later message. The check reads the content-free role and kind of the
  subagent's messages; no transcript content is read.
- **Still unread.** A wake's "still unread" line lists only earlier reports
  whose headline was cut. A headline that carried the whole report left
  nothing to read. Delivery is unchanged: only `wait` and `result` mark a
  report delivered.
- **Lead brief.** The brief, the `send` tool description, and the Pi skill
  say a subagent that reported is idle and keeps its context, so a lead sends
  it more work instead of spawning a new subagent.

## Amendment: deleting a lead deletes its subagents

A subagent exists only to do part of its lead's task. Once the operator
deletes the lead's Capsule there is no lead to report to, and the subagents
used to be left behind paused: the lead's deletion revoked its grant as
`lead_ended`, which closed the links as revoked, and the closed-link sweep
only cancelled and paused. They now go with the lead.

- **What is deleted.** Every subagent Capsule whose lead Capsule is deleted,
  being deleted, or gone, whatever its state: idle, working, paused, or
  failed, with or without unsaved changes, and archived or not. A promoted
  subagent is a main Capsule that belongs to the operator and is kept.
- **How.** Each subagent is deleted as the operator's forced Capsule delete
  would delete it: its sessions are ended (a harness that does not answer is
  ended locally), then its Capsule and workspace are deleted through the
  provider and its encrypted Thread history is kept. The path is
  provider-neutral, so it is the same on Docker and Agent Sandbox. The grant
  is still revoked as `lead_ended` and its links still close as revoked.
- **Durability and depth.** The coordination tick derives the work from
  stored state (an unpromoted sub-Capsule that still exists under a removed
  parent Capsule) and retries each tick, so a daemon restart or a subagent in
  maintenance only delays it. A deleted subagent is itself a removed parent,
  so the cascade reaches any depth the link schema allows, although grants
  still allow depth 1.
- **Trust.** Only deleting the lead's Capsule starts it, and that is an
  operator API call or the operator's own Routine cleanup. No coordination
  request kind reaches it, so neither a lead nor a subagent can delete a
  sibling or itself through it beyond what it could already destroy in its
  own workspace. Revoking a grant without deleting the lead still only
  cancels and pauses.
- **Visibility.** The delete confirmation for a lead says its subagents are
  deleted too and promoted ones are kept. Link views mark the deleted
  subagents `capsuleRemoved`, as for any other subagent delete.

## Amendment: a new grant allows the Project's structured harnesses

A new Coordination Grant that names no `allowedHarnesses` allows every
structured harness on the Project's harness allowlist that can run a
subagent, and always the lead's own harness. The operator can narrow that
list afterwards. An explicit list is stored as sent and still has to be a
subset of the Project's structured allowlist, including the harness new
workers use by default.

A Project with no harness allowlist still defaults to the lead's harness.
There is no Project list to copy, and the default does not become every
pack the installation knows.

Existing grants are not rewritten. A lead created before this change keeps
the allowlist it was given.

The lead brief and `whoami` name structured Project harnesses that this
grant does not enable, so a lead can ask the operator to allow one instead
of treating the grant's list as the whole Project. That list grants
nothing: a spawn still has to name a harness the grant allows, and the
grant still cannot name a harness the Project does not allow.

## Amendment: a turn without a report is nudged once

Subagents ended turns mid-task: they announced a next step, or started a
background command and waited to be woken, and stopped. Nothing wakes a
subagent when background work finishes, so the turn-end report carried a
progress line like "starting static analysis", and the lead had to notice and
send the subagent back to work.

- **Nudge.** When a subagent's turn ends with a new assistant message and no
  explicit `report` covers it, the daemon first sends the subagent one fixed
  reminder: carry on in the foreground, or call `report`. The turn-end report
  waits for the subagent's next turn. If that turn ends without a report too,
  it becomes the `turn_ended` report as before, and no second nudge is sent.
  An explicit report after the nudge is the only report.
- **Once per prompt.** A nudge is keyed to the latest user prompt the
  subagent received (the task, a lead `send`, a pull request wake, or an
  operator message), so each such prompt earns at most one. The decision
  reads the link, message sequences, and the nudge's idempotency record; no
  transcript content is read.
- **Trusted daemon text.** The nudge is fixed text from the daemon, stored as
  a system status like a Check rework prompt rather than a user prompt, so it
  is never shown as operator input and does not count against the link's
  message limit. It carries no lead or repository content, and names both
  the MCP and the `meridian-coord` spelling of `report` because the daemon
  does not know which one the subagent's harness uses.
- **No nudge** when the subagent's session has ended, when it is waiting on
  the operator, or when its link is closed or archived. A failed send falls
  back to the turn-end report.
- **Briefs.** The subagent brief says that ending a turn stops the subagent
  until the lead writes, to keep working until it reports, and to run long
  commands in the foreground. The lead brief and the `spawn` description say
  to keep the default harness unless the operator asks for another or the
  task needs that harness's own tooling, and to tell the operator when it
  picks one.
