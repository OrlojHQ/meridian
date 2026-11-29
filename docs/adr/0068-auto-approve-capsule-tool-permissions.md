# ADR 0068: Auto-approve in-Capsule tool permissions by default

- Status: Accepted; implemented in v0.22.0
- Date: 2026-11-28
- Extends: ADR 0026 (structured official harness packs), ADR 0030 (ACP adapter), ADR 0045 (trusted MCP tools), ADR 0049 (workstation profile), ADR 0061 (GitHub App installation tokens), ADR 0063 (ACP profile MCP tools)

## Context

Each structured harness (`agy`, `claude`, `codex`, `opencode`, `dsh`) runs
inside an isolated Capsule with no host Docker socket, no standing personal
credentials, and explicit human approval for Delivery push/PR, note proposals,
and (when enabled) subagent spawns.

Despite that Capsule isolation, harnesses such as `agy acp`, Claude Code, and
Codex stop and emit `permission_request` frames for routine workspace commands
and file edits (`run_command`, `write_file`, `edit`, `Bash`, etc.), for both
lead and subagent Capsules. When a lead spawns subagents, the operator is
interrupted to click Approve on every command and file write inside throwaway
Capsules.

Operators still want a clear choice: the default should let lead and subagent
sessions work inside their Capsules without per-tool clicks, while keeping a
single switch in Settings to turn per-tool approvals back on whenever the
operator wants to review every tool call.

## Decision

1. **Per-owner switch on `UserProfile`.**
   Add `capsule_auto_approve_tools` (`capsuleAutoApproveTools` in the API) to
   `user_profiles`, defaulting to `1` (`true`), including for existing profiles
   migrated forward. Toggling it writes a `profile.tool_approval` audit record.
   The switch lives in **Settings → General** (and **What Capsules inherit**)
   beside **Give Capsules a GitHub App token**.

2. **Control-plane auto-approval in `SyncThread`.**
   When `meridiand` ingests a `permission_request` frame for a Thread whose
   owner has `CapsuleAutoApproveTools` enabled, `meridiand` answers it
   automatically over `SendStructured` using the adapter's own allow option
   (preferring a session/always allow option when offered, otherwise a
   once/general allow option) and omits the transient `permission_request`
   card from the transcript so the Thread never enters a false "Needs you"
   state. The underlying tool call remains visible in the transcript through
   the harness's `tool_start` and `tool_result` frames.

   If `SendStructured` fails or the request offers no recognized allow option,
   `meridiand` fails closed by persisting the `permission_request` normally so
   the operator can review and answer it.

   Handling this in `meridiand` applies uniformly across all structured
   adapters (`agy`, `claude`, `codex`, `opencode`, `dsh`) and works immediately
   with existing Capsule images as well as running sessions when toggled.

3. **Operator gates that remain manual.**
   Auto-approval never applies to:
   - **Questions and interactive user selections:** `input_request` frames and
     `permission_request` frames whose `kind` is `question`, `select`, or
     `confirm` (Claude `AskUserQuestion`, ACP `elicitation/create`, Codex
     `requestUserInput`, Pi UI dialogs).
   - **Delivery push and pull request approval** (bound to the exact commit
     tree).
   - **Project note proposals** (ADR 0060).
   - **Subagent spawn approval** when "Approve each spawn" is turned on in
     **Settings → Agents**.

## Consequences

- Lead and subagent Capsules run shell commands and edit workspace files
  without interrupting the operator for per-tool approvals by default.
- Turning **Auto-approve in-Capsule tool permissions** off in **Settings →
  General** restores manual approval cards for every tool permission request
  immediately.
- Inside a Capsule, a prompt-injected agent can execute commands and edit
  workspace files without per-command human clicks; if **Give Capsules a GitHub
  App token** is also on, it can run `gh` and HTTPS `git push` against that
  single repository with the short-lived installation token. The Capsule
  boundary, Delivery tree approval, note proposal review, and spawn controls
  remain unchanged (see `docs/threat-model.md`).
