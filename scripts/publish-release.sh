#!/usr/bin/env bash
# Publish one stable draft release as the latest release.
#
# Usage: scripts/publish-release.sh TAG [ROOT]
# Requires gh on PATH and GH_TOKEN or GITHUB_TOKEN in the environment.
# GITHUB_REPOSITORY (or GH_REPO) must be owner/name.
#
# Refuses unless scripts/check-release-gates.sh passes for TAG. Refuses a
# prerelease, a missing release, and a release whose tag name does not match.
# Sets the release to not-draft, not-prerelease, and latest, then confirms
# the release is no longer a draft. Running it again on an already published
# stable release sets latest again and succeeds.
#
# PUBLISH_CONFIRM_WAIT is the seconds between confirmation checks (default 5).
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: scripts/publish-release.sh TAG [ROOT]" >&2
  exit 1
fi

tag=$1
if [[ $# -eq 2 ]]; then
  root=$2
else
  root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
fi
script_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
repo=${GITHUB_REPOSITORY:-${GH_REPO:-}}
confirm_wait=${PUBLISH_CONFIRM_WAIT:-5}

if [[ ! "$repo" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "repository name is unexpected" >&2
  exit 1
fi
if [[ ! "$confirm_wait" =~ ^[0-9]+$ ]]; then
  echo "PUBLISH_CONFIRM_WAIT must be a non-negative integer" >&2
  exit 1
fi
if ! command -v gh >/dev/null 2>&1; then
  echo "gh is required" >&2
  exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
  echo "jq is required" >&2
  exit 1
fi

"$script_dir/check-release-gates.sh" "$tag" "$root"

view_release() {
  "$script_dir/retry-transient.sh" -- \
    gh release view "$tag" --repo "$repo" --json isDraft,isPrerelease,tagName
}

json=$(view_release)
draft=$(jq -r '.isDraft' <<<"$json")
prerelease=$(jq -r '.isPrerelease' <<<"$json")
name=$(jq -r '.tagName' <<<"$json")

if [[ "$name" != "$tag" ]]; then
  echo "release tag is ${name:-<empty>}, expected ${tag}" >&2
  exit 1
fi
if [[ "$prerelease" != "false" ]]; then
  echo "${tag} is a prerelease; not publishing it as the latest release" >&2
  exit 1
fi
if [[ "$draft" != "true" && "$draft" != "false" ]]; then
  echo "unexpected draft state for ${tag}: ${draft}" >&2
  exit 1
fi

echo "Publishing ${tag} (draft=${draft}) as the latest release."
"$script_dir/retry-transient.sh" -- \
  gh release edit "$tag" --repo "$repo" --draft=false --prerelease=false --latest

attempt=1
while [[ "$attempt" -le 5 ]]; do
  json=$(view_release)
  draft=$(jq -r '.isDraft' <<<"$json")
  prerelease=$(jq -r '.isPrerelease' <<<"$json")
  if [[ "$draft" == "false" && "$prerelease" == "false" ]]; then
    echo "Published ${tag} as the latest release."
    exit 0
  fi
  echo "Release ${tag} is still draft=${draft} prerelease=${prerelease} (check ${attempt}/5)." >&2
  if [[ "$attempt" -eq 5 ]]; then
    break
  fi
  sleep "$confirm_wait"
  attempt=$((attempt + 1))
done

echo "Release ${tag} was not published." >&2
exit 1
