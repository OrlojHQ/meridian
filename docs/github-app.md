# GitHub App

A GitHub App lets agents inside a Capsule use `gh` and git for one repository without putting your GitHub login in the Capsule. The App's private key stays on the Station. The Capsule receives a token that GitHub expires after one hour, and the Station replaces it before it expires. See [ADR 0061](adr/0061-github-app-installation-tokens.md).

Your GitHub login under Account is unchanged. Clone, an approved push, and a pull request Meridian opens still use that login when a Project does not name its own secret. The App is an additional credential for the session inside the Capsule.

## Create and install the App

Meridian creates a private App. GitHub installs a private App only on the account that owns it. To give Capsules `gh` on repositories owned by your user and by an organization, create one App for each. See [More than one account](#more-than-one-account).

1. Open **Settings → Account → GitHub App**.
2. Choose **Create GitHub App**. Leave Organization empty to create it on your user, or enter an organization login to create it there. On a team Station, an administrator does this.
3. Meridian opens GitHub in this browser, or in the system browser from the desktop app. GitHub asks you to confirm the App. The suggested name includes a short id so it does not collide with another App named Meridian. Confirm it.
4. The private key is stored on the Station and is not shown. On the confirmation page, choose **Continue to Step 2: Install on GitHub** to install the App right away without leaving your browser.
5. Choose your user or organization, then choose **All repositories** if every repository you work on should be available to Capsules, including private ones, without another step (or choose selected repositories to name them).
6. Close the browser tab and return to Meridian. While setup is in progress, Settings automatically checks GitHub when you switch back and shows a **Ready** banner once the installation is active. You can also choose **Refresh installations** anytime after changing repository access on GitHub. Meridian reads up to 1,000 installations.

## More than one account

A Station holds up to ten Apps, one per GitHub account. Under the first App, **Another account** creates an App for another organization or for your user. Enter the organization login, or leave it empty for your user, and choose **Add GitHub App**. Then install that App on its account as above.

Each App has its own card with **Install on GitHub**, **Refresh installations**, and **Remove from this Station**. Removing one App does not affect the others.

For a repository, Meridian uses the App owned by the repository's owner. `OrlojHQ/meridian` uses the OrlojHQ App, and your own repositories use the App on your user. Creating an App again for an account that already has one replaces that account's App. See [ADR 0074](adr/0074-one-github-app-per-account.md).

## What a Capsule can do

Start a new Capsule from a current image. An existing Capsule is still running the previous supervisor and does not see the token.

On the next session, when **Give Capsules a GitHub App token** is on under **Settings → General**, the agent can:

- run `gh` for pull requests, checks, issues, reviews, and comments
- `git fetch` and `git push` to github.com

The token can only see that Capsule's repository. The Project's repository URL may be `https://github.com/...`, `ssh://git@github.com/...`, or `git@github.com:...`. `gh` uses the token either way. `git fetch` and `git push` use it when the remote is HTTPS. An SSH remote still needs its own key; the token is not an SSH credential.

A pull request the agent opens with `gh` is opened by the App. A pull request you approve in Meridian is still opened as your GitHub login.

Turn the switch off to stop handing out session tokens. The next session follows the switch. Clone and Delivery keep working through your GitHub login.

## When it does not apply

The Project page says so:

- **No GitHub App.** Create one in settings. Capsules cannot use `gh`.
- **No GitHub App for this account.** No App on the Station belongs to the repository's owner. Add an App for that account under **Another account**.
- **Not installed on this repository.** Install the App and include the repository, or choose All repositories.
- **Turned off.** Turn it on under What Capsules inherit.
- **Suspended.** Unsuspend the installation on GitHub.

Until then, Capsules do not get a token. Station clone, push, and pull requests still use your GitHub login or a named secret.

## Checks

If this Station has a public HTTPS address (`--public-url`), the App can notify Meridian when checks change. Meridian still polls, so a Station that GitHub cannot reach keeps showing CI. Polling is described in [Project checks](checks.md).
