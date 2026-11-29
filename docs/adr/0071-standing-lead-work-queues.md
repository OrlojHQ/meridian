# ADR 0071: Merge-driven work queues on standing leads

- Status: Accepted; implemented in v0.23.0
- Date: 2026-11-28
- Amends: ADR 0059 (standing lead unattended bounds and wakes)
- Extends: ADRs 0001, 0029, 0053, 0057, 0069, and 0070

## Context

Scheduled routines (ADR 0057) run on a clock against fresh Threads, and single
delegated prompts let a standing lead fan out independent work at once. A
common coding workflow fits neither: an operator has an ordered backlog of
coding tasks—such as breaking a ticket into smaller sequential pull requests,
a multi-PR migration, or a short list of GitHub issues—and wants a standing
lead to work through them steadily without opening ten conflicting pull
requests at once or waiting on the operator to paste each next task after the
previous pull request merges.

Meridian already has the building blocks: standing leads (ADR 0059),
autonomous subagent pull requests (ADR 0069), and remote CI polling that
observes pull request state transitions including `merged` and `closed`
(ADR 0053).

## Decision

### 1. Bounded coding work queue per standing lead

Attach at most one flat, ordered work queue to a standing lead's
`CoordinationGrant`:

- **Items.** Each queued item has an ID, position, short sanitized display
  title (1–160 bytes), an encrypted content payload (prompt text up to 64 KiB,
  optional GitHub issue reference, optional harness/model preference), an
  optional `afterItemId` pointing to another item in the same queue (acyclic,
  checked on create/update/reorder), provenance (`operator` or `lead`), linked
  subagent (`linkId`, `capsuleId`) and pull request metadata (`pullNumber`,
  `pullUrl`), and a closed state machine:
  `queued`, `in_progress`, `pr_open`, `done`, `failed`, `skipped`.
- **Product boundary (ADR 0001).** No scripts, expressions, conditionals,
  loops, retries-with-backoff DSL, or general DAG engine. Dependencies are a
  single optional `afterItemId` on another item in the same queue so chained
  small PRs wait for their predecessor to merge cleanly onto the default
  branch before starting.
- **Hard bounds.** A queue holds at most 64 items in total and at most 32
  non-terminal (`queued`, `in_progress`, `pr_open`) items. `maxConcurrent`
  defaults to 1 (range 1–8) and is always capped by the grant's
  `maxLiveCapsules`. `failurePauseThreshold` defaults to 2 (range 1–10): when
  that many consecutive items fail, `meridiand` pauses the queue with
  `pauseReason = "failure_threshold"` and surfaces the lead in **Needs you**.

### 2. Interaction with `unattendedLimit` and grant budgets

A work queue never creates an unbounded loop and never extends unattended
authority:

- **No silent presence refresh.** Queue advancement, PR merge detection, and
  lead wakes do **not** update `coordination_grants.last_operator_at`. Only
  operator actions (messaging the lead, approving a spawn, changing grant
  settings, or mutating the queue via operator API/CLI) refresh
  `lastOperatorAt`.
- **Grant limits stay authoritative.** Before dispatching the next queued
  item, `meridiand` checks that the grant is active and not lapsed
  (`grant.Usable(now)`), that `spawnsInWindow < min(maxChildren, maxDescendants)`
  in the rolling 24-hour window, that active queue items are below
  `min(queue.maxConcurrent, grant.maxLiveCapsules)`, and that the installation
  `--max-live-capsules` cap has room. When `spawnApproval = "operator"`, each
  subagent spawn still waits for human approval.
- **Human-only merging.** Meridian never merges pull requests. An item
  advances from `pr_open` to `done` automatically only after a human merges
  the pull request on GitHub (observed via remote CI polling), or when the
  operator explicitly marks it done.

### 3. Merge-driven advancement and lead wakes

- **Dispatch.** During coordination ticks (and immediately after a PR merge is
  observed), when the queue is not paused, the grant is usable, capacity is
  available, and the lead Thread is idle with nothing awaiting the operator,
  `meridiand` selects the lowest-position `queued` item whose `afterItemId`
  (if any) is `done`. It transitions the item to `in_progress`, decrypts the
  prompt, and wakes the lead with a bounded prompt carrying the item ID,
  title, optional issue reference, and task prompt (including any recently
  merged PR headline).
- **Subagent and PR binding.** `meridian_spawn` accepts an optional
  `queueItem` ID to bind the new subagent link and Capsule to an `in_progress`
  queue item. If omitted and exactly one `in_progress` item has no bound link,
  `meridiand` binds that item automatically. When `RemoteCI` records an open
  pull request on the bound Capsule, the item moves to `pr_open`. When
  `RemoteCI` observes `merged`, the item moves to `done`, consecutive failures
  reset to 0, and `meridiand` immediately triggers the next advancement pass.
  When `RemoteCI` observes `closed` (unmerged) or the bound subagent fails or
  closes without a pull request, the item moves to `failed` and increments
  `consecutiveFailures`.

### 4. Encrypted prompt storage at rest

Queue item prompts, optional GitHub issue references, and optional
harness/model preferences are sealed with the installation key
(`AES-256-GCM`) using AAD label `"work_queue_item\x00" + itemID + "\x00" +
projectID` (the same envelope discipline as routine prompts in ADR 0057,
allowing departed-member ownership transfer without re-sealing). Audit events
and board summaries carry only identifiers, counts, and status codes—never
titles or prompt text.

### 5. Operator and lead interfaces

- **Operator UI & CLI.** On lead Threads, the right-hand resizable drawer adds
  a `Queue` tab (absent on plain Threads and subagents) showing collapsible
  status groups (`In progress`, `PR open`, `Queued`, `Done`, `Failed /
  Skipped`), inline `+ Add task` creation with optional `After` dependency,
  `maxConcurrent` / `failurePauseThreshold` settings, Pause/Resume, reorder,
  edit, retry, and skip/cancel controls. A compact progress summary also
  appears in the lead's Agents panel. The CLI adds `meridian queue`
  (`list`, `add`, `pause`, `resume`, `update`, `cancel`, `reorder`).
- **Lead coordination tools.** A standing lead receives `meridian_queue_add`
  and `meridian_queue_list` (plus `meridian-coord queue-add` / `queue-list`
  for shell-only harnesses) and brief instructions so an operator can
  brainstorm a ticket breakdown in chat and have the lead populate the queue
  directly. Lead-initiated `meridian_queue_add` calls are rate-limited (at
  most 32 additions per grant per rolling hour), respect all queue size caps,
  and never bypass grant limits or pause state.

## Consequences

- Operators can line up ordered or chained small-PR backlogs either manually
  in the side drawer/CLI or collaboratively with the lead in chat, and let
  merges drive steady progress without opening conflicting PRs all at once.
- A broken repository or failing subagent stops burning spend automatically
  once `failurePauseThreshold` is reached, surfacing the lead in **Needs you**
  until the operator inspects and resumes.
- Queue state is strictly tied to a lead's `CoordinationGrant`, deleted on
  Project purge, and transferred cleanly on departed-member ownership
  transfer.
