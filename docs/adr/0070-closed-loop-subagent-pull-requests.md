# ADR 0070: Closed-loop subagent pull requests

- Status: Accepted; implemented in v0.23.0
- Date: 2026-11-28
- Extends: ADR 0029 (delegated coordination), ADR 0053 (remote CI on pull requests), ADR 0059 (standing leads), ADR 0061 (GitHub App installation tokens), ADR 0069 (autonomous subagent pull requests)
- Tracks: #313

## Context

ADR 0069 enables standalone code subagents to push branches and open their own
pull requests, and `remote_ci_watches` polls each open PR's check runs, commit
statuses, and `pull_state` (`open`, `draft`, `merged`, `closed`) every 15
seconds (woken immediately by GitHub App webhooks when a public URL is
configured).

Today that observation loop stops at rendering a colored `#number` badge:

1. **CI failures on subagent PRs do not self-heal.** `domain.ShouldAutoRework`
   returns `false` for `role == CapsuleSub`, and a failing remote check neither
   reworks the subagent nor wakes the lead.
2. **PR review comments never reach the owning subagent.** When an operator or
   authorized teammate reviews a subagent PR on GitHub (including from GitHub
   Mobile) and requests changes or leaves inline comments, the idle subagent
   Capsule—which still holds the branch, build cache, and conversation
   context—is never woken.
3. **Merge conflicts sit unattended.** When the base branch advances and GitHub
   marks a subagent PR `dirty` / non-mergeable, nothing asks the subagent to
   rebase and re-verify.
4. **Merged or closed PRs leave the lead unaware and the Capsule lingering.**
   When a PR merges, the lead is not notified to kick off dependent work, and
   `subagentWorkSaved` only treats Delivery-shipped or zero-file Capsules as
   safe to clean up.

## Decision

Extend `remote_ci_watches` and the coordination lifecycle so open subagent PRs
(`capsule.Role == CapsuleSub`, non-promoted, with an active `ThreadLink` and a
usable `CoordinationGrant`) close four lifecycle loops inside `meridiand`, while
preserving human-only merge authority and strict untrusted-input boundaries:

### 1. Subagent PR CI rework and lead escalation

- Add `domain.ShouldAutoReworkRemoteCI`, which permits bounded remote CI rework
  for `CapsuleSub` PRs as well as `CapsuleMain` Delivery PRs (leaving local
  check rework rules for `ShouldAutoRework` unchanged).
- For `CapsuleSub` PRs, remote CI rework uses the Project's `AutoRework` and
  `MaxReworkAttempts` settings (defaulting to on with 3 attempts when the
  Project has not saved custom local checks, and disabled whenever `AutoRework`
  is false, `MaxReworkAttempts == 0`, or the Capsule's **Stop auto-fix**
  control is set).
- When `pollRemoteCI` observes a new `HeadSHA` on an open PR, it creates a
  fresh watch row for that commit (carrying forward PR-level wake counters and
  notified markers) and supersedes the old watch, so `CountRemoteCIFailures`
  accurately bounds rework attempts across multiple commits on the same PR.
- Subagent CI rework prompts tell the subagent that the text is GitHub CI
  output, to fix the failure, verify locally, commit and push to the same PR
  branch, and report back (`PushReview` stays `false` for subagent PRs; Delivery
  PRs on `CapsuleMain` keep ADR 0053's exact wording and `PushReview = true`).
- When CI fails on a subagent PR and rework is disabled, stopped, or exhausted,
  `meridiand` wakes the lead once per failing commit (`ci_lead_notified_head`)
  with a compact `from_pr_event` notice naming the subagent, PR, and failing
  check names (no raw logs).

### 2. Authorized PR review feedback wakes the owning subagent

- Extend `githubci` with an optional `PullRequestFeedbackReader` interface that
  reads PR reviews (`/pulls/{n}/reviews`), inline review comments
  (`/pulls/{n}/comments`), and PR conversation comments (`/issues/{n}/comments`),
  plus collaborator repository permission
  (`/repos/{o}/{r}/collaborators/{login}/permission`).
- Add `pull_request_review_comment` to the GitHub App manifest default events
  and webhook wake list (ADR 0061) alongside `pull_request`,
  `pull_request_review`, and `issue_comment`.
- Before any review or comment enters a Capsule:
  1. **Dedupe:** Check `remote_ci_pr_feedback` keyed by
     `(capsule_id, pull_number, feedback_id)`. That table stores only IDs,
     outcomes (`delivered`, `ignored_unauthorized`, `ignored_bot`,
     `ignored_limit`), and timestamps—never comment bodies or usernames.
  2. **Loop prevention:** Ignore items authored by bots (`type == "Bot"` or
     `[bot]` suffix) or matching the Station's configured GitHub App slug.
  3. **Collaborator authorization (fail closed):** Query the author's repository
     permission and accept only `admin`, `maintain`, or `write`. Any weaker
     permission or lookup failure records `ignored_unauthorized` and writes a
     denied `subagent_pr.review_wake` audit record; the text never enters the
     Capsule.
  4. **Bounds:** Cap review wakes at `RemoteCIMaxReviewWakes` (5) per PR per
     operator epoch, at most 16 items and 16 KiB per wake (4 KiB per item),
     sanitized and redacted with the same controls as CI output.
- Deliver authorized feedback only when the subagent Thread is idle, the link
  is active, the lead's grant is usable (`grant.Usable(now)`), and **Stop
  auto-fix** is off. Mark the message with `from_pr_review` provenance so the
  transcript clearly distinguishes GitHub review feedback from local operator
  messages, and audit `subagent_pr.review_wake` (IDs only).

### 3. Merge conflict auto-rebase

- Extend `githubci.PullRequest` with `BaseRef`, `BaseSHA`, `Mergeable`, and
  `MergeableState` from the existing `GET /pulls/{n}` poll (no extra API call).
- When an active subagent PR reports `mergeable_state == "dirty"` (or
  `mergeable == false`), and the link is active, the grant is usable, **Stop
  auto-fix** is off, and the subagent Thread is idle:
  - Send at most one rebase-and-retest prompt (`from_pr_event` provenance) per
    distinct base SHA (`conflict_rework_base_sha`), capped at
    `RemoteCIMaxConflictWakes` (3) per PR per epoch.
  - Audit `subagent_pr.conflict_wake`.

### 4. Terminal PR wakes (merged / closed) and subagent cleanup

- When a watched subagent PR transitions to `merged` or `closed` and
  `terminal_notified_state` is empty:
  - Wake the lead (once it is idle and its grant is usable) with a concise
    `from_pr_event` headline naming the subagent, link, PR number/URL, and
    terminal state, and record `terminal_notified_state` + audit
    `subagent_pr.terminal_wake`.
  - Keep polling due while the lead is busy until the terminal wake is
    delivered or the grant/lead ends.
- Extend `subagentWorkSaved` in the subagent archive/cleanup sweep to treat a
  `merged` `RemoteCIWatch` as saved work (alongside zero files changed and a
  succeeded Delivery). When a subagent PR merges and the subagent is unpromoted,
  idle, and not needing the operator, mark it archived immediately so the
  existing cleanup sweep ends its idle session and deletes the Capsule (keeping
  its encrypted transcript) and writes `subagent_pr.cleanup`.

### Provenance and schema

- Add `from_pr_review` and `from_pr_event` to `ThreadOrigin.kind` in
  `api/openapi.yaml` and the web UI transcript labels.
- Add forward-only migration `0047_closed_loop_subagent_prs.sql` extending
  `remote_ci_watches` with conflict/review/notification tracking columns and
  adding `remote_ci_pr_feedback`.

## Consequences

- Subagent PRs automatically fix bounded CI failures, address authorized GitHub
  PR reviews (including from GitHub Mobile), rebase on merge conflicts, notify
  their lead on merge/close, and release their Capsule after merge.
- No PR is ever merged by Meridian; human merge on GitHub remains mandatory.
- Unauthorized GitHub commenters cannot trigger agent turns or inject prompts
  into Capsules.
- All external feedback and CI details remain encrypted inside Thread
  transcripts only—never stored in plaintext rows, audit records, or
  notifications.
