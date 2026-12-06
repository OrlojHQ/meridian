# ADR 0074: One GitHub App per GitHub account

- Status: Accepted
- Date: 2026-12-05
- Amends: ADR 0061 (GitHub App installation tokens)
- Extends: ADR 0070 (closed-loop subagent pull requests)

## Context

ADR 0061 lets a Station register one GitHub App. Meridian creates it through
GitHub's manifest flow as a private App. GitHub installs a private App only
on the account that owns it.

A person who works in their own repositories and in an organization's
repositories cannot cover both with one private App. An App owned by their
user account cannot be installed on the organization, and an App owned by the
organization cannot be installed on their user account. The Project page said
"The GitHub App is not installed on OrlojHQ/meridian", but installing it there
was impossible. The two ways out were to make the App public, so anyone could
install it, or to give up Capsule `gh` access for one of the accounts.

## Decision

A Station stores up to ten GitHub Apps, at most one per GitHub account. Each
App stays private.

### Storing Apps

`github_apps` holds one row per App. The owner login is unique without regard
to case. Each installation names the App it belongs to.

Each App's private key, webhook secret, and client secret are a separate
envelope under the installation KEK. As in ADR 0061, the associated data
binds the row id, GitHub's App id, and the slug, so one App's ciphertext does
not open as another's.

The App stored before this change keeps the row id `station`. Its envelope
binds that id, so migration 0050 copies the row and does not need to reseal
it. New Apps get a random id.

### Creating Apps

Settings lists one card per App. An administrator in team mode, or the user
in single-user mode, can add an App for another account through the same
manifest flow. When GitHub returns the App:

- If the Station has an App owned by that account, the new App replaces it
  and keeps its row. That App's installations are cleared until the next
  refresh or webhook.
- Otherwise it is added, unless the Station already has ten Apps.

An organization setup is refused before GitHub is opened when the Station is
full and that organization has no App. A setup for the user's own account is
checked when GitHub returns the App, because only then is the login known.

### Choosing an App for a repository

To mint a token, check access, or clone, the Station first asks the App owned
by the repository's owner whether it is installed on that repository. If that
App does not cover the repository, or no App belongs to that owner, the other
Apps are asked, oldest first. Each answer is cached per App and repository,
as in ADR 0061. The first App that covers the repository mints a token
scoped to that one repository with the same permissions. A failure to open
one App or to reach GitHub for it does not stop the others from being asked.

Asking every App covers an App that its owner has made public on GitHub. In
practice, private Apps mean only the owner's App can answer yes.

When no App on the Station belongs to the repository's owner, the access
check returns `no_app_for_owner` and names the account that needs an App.
Before this change, the Project page said only "not installed".

### Webhooks

All Apps share the webhook path `/github/app/webhook`, because that URL is in
each App's manifest. GitHub sends the App's numeric id in
`X-GitHub-Hook-Installation-Target-ID`. The Station uses that header only to
choose whose webhook secret to check. The HMAC signature still authorizes the
delivery. A missing or unknown id, or a signature that does not match that
App's secret, gets 401. An installation event changes only that App's
installations.

### Self-authored pull request feedback

ADR 0070 ignores review feedback written by the Station's own App. Every
Station App's bot account is now treated as the Station's own.

## Consequences

- One Station can give Capsules `gh` on a user account's repositories and on
  organizations' repositories without any App being public.
- The Station holds up to ten App private keys instead of one. Each is under
  the same KEK and boundary as before. Losing the KEK loses all of them, and
  each App must be created again.
- A repository that no App covers costs up to one installation lookup per
  App, cached for a minute, instead of one lookup.
- The management API changes. `GET /github/apps` replaces `GET /github/app`.
  Delete and installation refresh take an App id:
  `DELETE /github/apps/{appId}` and
  `POST /github/apps/{appId}/installations/sync`. Setup, access, handoff,
  callback, setup-complete, and webhook routes keep their paths.
- Audit records for creating and deleting an App name that App's row id.

## Alternatives considered

- **Make the App public.** This works without any Meridian change, and GitHub
  never hands out the private key. But anyone can find the App and install
  it, which gives the Station access to their repositories. Rejected as the
  default. Someone who wants this can still make their App public on GitHub,
  and routing will use it.
- **A separate URL for each App's webhook.** This needs the App's id before
  the App exists, or a per-setup token in the manifest URL. The target-id
  header gives the same choice with one route, and the signature is still the
  authority.
- **Pick an App by trying every webhook secret.** This makes each delivery do
  one HMAC check per App and gives no clearer failure. Rejected for the
  header.
- **No limit on the number of Apps.** A Station with many Apps makes
  uncovered lookups slower and holds more keys. Ten covers a person or small
  team with several organizations. The limit is a constant and can be
  raised.
