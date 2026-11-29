# ADR 0069: Autonomous subagent pull requests and live PR status badges

- Status: Accepted; implemented in v0.22.0
- Date: 2026-11-28
- Extends: ADR 0029 (delegated coordination), ADR 0053 (remote CI on pull requests), ADR 0061 (GitHub App installation tokens)

## Context

Each subagent runs in its own Capsule with its own git checkout and, when the
Station's GitHub App is installed, a short-lived repository-scoped `gh` and
HTTPS `git push` token. Previously, the coordination brief instructed leads to
pull subagent patches into the lead Capsule and open pull requests from there,
and `RemoteCIWatch` only tracked PRs created through Meridian's Delivery action
without tracking whether a PR was merged or closed.

For standalone code tasks, having the subagent push its own branch and open
its own PR directly (unless told to hold off) avoids unnecessary patch copies
through the lead, lets the operator or lead request follow-up commits on the
same subagent branch, and makes each subagent row in the Subagents panel a
clear status view of its PR.

## Decision

1. **Coordination brief guidance.**
   Update the lead and subagent briefs (`internal/harnessadapter/coordination_brief.go`)
   so standalone code subagents work on a dedicated branch, push, open a PR with
   `gh pr create` when GitHub access is available, and include the PR URL in
   their report—unless the task explicitly asks them not to open a PR yet (or
   multiple subagents' changes belong in one combined PR). Follow-up changes go
   to the same subagent via `meridian_send` to push onto its existing branch.

2. **PR lifecycle tracking on `remote_ci_watches`.**
   Add `pull_state` (`open`, `draft`, `merged`, `closed`) to `remote_ci_watches`
   (migration 0046). Extend `githubci.Client` with `PullRequestReader`
   (`ReadPullRequest` and `FindPullRequestForCommit`). While a PR is `open` or
   `draft`, `pollRemoteCI` refreshes its PR state and head SHA alongside commit
   checks, and stops polling once the PR is `merged` or `closed`.

3. **Automatic subagent PR discovery (same repository only).**
   When a subagent reports (`coordReport`) or its HEAD advances
   (`refreshChildGit`), `meridiand` looks for a PR in the Project's own
   `github.com` repository—either from a same-repo PR URL in the report summary
   or via GitHub's `/commits/{sha}/pulls` lookup—and attaches a `RemoteCIWatch`
   to the subagent Capsule. Foreign repository URLs in report text are ignored.

4. **Subagent PR badge on `ThreadLink` and the Subagents panel.**
   Expose `pullRequest` (`number`, `url`, `state`, `ciState`, `ciLabel`) on
   `ThreadLink` and render a clickable PR icon + `#number` badge on each
   subagent row in `ThreadSubagents`:
   - green when open (checks passing or none)
   - amber when open with CI waiting
   - red when open/draft with CI failing
   - purple when merged
   - muted grey when draft or closed without merge
