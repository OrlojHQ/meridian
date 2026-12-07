#!/usr/bin/env bash
# The release workflow publishes only after every job succeeds, and the
# retry workflow stays wired to that publish path.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
release=${root}/.github/workflows/release.yml
homebrew=${root}/.github/workflows/homebrew.yml
retry=${root}/.github/workflows/release-retry.yml
goreleaser=${root}/.goreleaser.yaml
ci=${root}/.github/workflows/ci.yml
gitleaks=${root}/.github/workflows/gitleaks.yml

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

need() {
  local file=$1 text=$2
  if ! grep -F "$text" "$file" >/dev/null; then
    fail "${file#"${root}/"} is missing: ${text}"
  fi
}

need "$release" 'needs: [verify, release, harness-images, desktop-macos, desktop-linux, desktop-checksums]'
need "$release" "!contains(github.ref_name, '-')"
for job in verify release harness-images desktop-macos desktop-linux desktop-checksums; do
  need "$release" "needs.${job}.result == 'success'"
done
need "$release" 'scripts/publish-release.sh'
need "$release" 'scripts/check-release-gates.sh'
need "$release" 'scripts/retry-transient.sh'
need "$release" 'uses: ./.github/workflows/homebrew.yml'
need "$release" 'secrets: inherit'
need "$release" 'uses: ./.github/actions/install-cosign'
need "$release" 'needs: publish'
need "$release" "needs.publish.result == 'success' && !contains(github.ref_name, '-')"
# The tag expression is workflow syntax, not a shell expansion.
# shellcheck disable=SC2016
need "$release" 'tag: ${{ github.ref_name }}'
need "$homebrew" 'workflow_call:'
need "$homebrew" 'workflow_dispatch:'
need "$homebrew" "inputs.tag != ''"
need "$homebrew" "(github.event_name == 'release' && github.event.release.prerelease == false)"
if grep -F "github.event_name == 'workflow_call'" "$homebrew" >/dev/null; then
  fail "homebrew.yml must not gate on github.event_name == workflow_call; a called workflow sees the caller's event"
fi
need "$goreleaser" 'use_existing_draft: true'
need "$goreleaser" 'replace_existing_artifacts: true'
need "$goreleaser" 'draft: true'
need "$retry" 'workflows: ["release", "desktop"]'
need "$retry" 'RETRY_TRANSIENT=1'
need "$retry" 'MACOS_JOB_NAME="Build desktop bundle (macOS)"'
need "$retry" 'IGNORED_FAILURE_JOBS="Build desktop (macOS)"'
need "${root}/.github/workflows/desktop.yml" 'name: Build desktop bundle (macOS)'
need "${root}/.github/workflows/desktop.yml" 'name: Build desktop (macOS)'
need "${root}/.github/workflows/desktop.yml" 'No desktop or shared frontend changes. The macOS build was skipped.'
need "$retry" 'Publish desktop update manifest and checksums'
need "$ci" 'uses: ./.github/actions/install-goreleaser'
need "$gitleaks" 'scripts/retry-transient.sh'
need "${root}/scripts/publish-harness-images.sh" 'scripts/retry-transient.sh'
need "${root}/scripts/fetch-opencode.sh" 'scripts/retry-transient.sh'

if grep -F 'gh release edit' "$release" >/dev/null; then
  fail "release.yml must publish through scripts/publish-release.sh"
fi

printf 'ok\n'
