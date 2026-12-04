#!/usr/bin/env bash
# scripts/publish-release.sh with a fake gh. No network and no real release.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
script=${root}/scripts/publish-release.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/meridian-publish-release.XXXXXX")
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  if [[ -f "$work/err" ]]; then
    cat "$work/err" >&2
  fi
  exit 1
}

if ! command -v jq >/dev/null 2>&1; then
  fail "jq is required"
fi

mkdir -p "$work/bin" "$work/repo/deploy/helm/meridian"
cat >"$work/bin/gh" <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "${GH_LOG:?}"
if [ "$1" != "release" ]; then
  echo "unexpected gh command: $1" >&2
  exit 1
fi
case "$2" in
  view)
    if [ ! -f "${GH_STATE:?}" ]; then
      echo "release not found" >&2
      exit 1
    fi
    cat "$GH_STATE"
    ;;
  edit)
    printf '%s\n' "$*" > "${GH_EDIT:?}"
    if [ -n "${GH_AFTER_EDIT:-}" ]; then
      printf '%s\n' "$GH_AFTER_EDIT" > "$GH_STATE"
    fi
    ;;
  *)
    echo "unexpected gh release command: $2" >&2
    exit 1
    ;;
esac
EOF
chmod 0755 "$work/bin/gh"

fixture() {
  local version=$1
  printf 'appVersion: "%s"\n' "$version" >"$work/repo/deploy/helm/meridian/Chart.yaml"
  printf '# Changelog\n\n## [%s] - 2026-01-01\n' "$version" >"$work/repo/CHANGELOG.md"
}

run_publish() {
  env \
    PATH="$work/bin:$PATH" \
    GITHUB_REPOSITORY=OrlojHQ/meridian \
    GH_TOKEN=test-token \
    GH_LOG="$work/gh.log" \
    GH_STATE="$work/state.json" \
    GH_EDIT="$work/edit.txt" \
    GH_AFTER_EDIT="${GH_AFTER_EDIT:-}" \
    PUBLISH_CONFIRM_WAIT=0 \
    "$script" "$@"
}

published='{"isDraft":false,"isPrerelease":false,"tagName":"v1.2.3"}'
draft='{"isDraft":true,"isPrerelease":false,"tagName":"v1.2.3"}'

fixture 1.2.3
rm -f "$work/gh.log" "$work/edit.txt"
printf '%s\n' "$draft" >"$work/state.json"
GH_AFTER_EDIT=$published
if ! run_publish v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "publishing a draft"
fi
if ! grep -q 'Published v1.2.3 as the latest release.' "$work/out"; then
  fail "missing published confirmation"
fi
if [[ ! -f "$work/edit.txt" ]]; then
  fail "gh release edit was not called"
fi
if ! grep -q -- '--draft=false' "$work/edit.txt" \
  || ! grep -q -- '--prerelease=false' "$work/edit.txt" \
  || ! grep -q -- '--latest' "$work/edit.txt"; then
  fail "edit flags were incomplete: $(cat "$work/edit.txt")"
fi
printf 'ok publish draft\n'

fixture 1.2.3
rm -f "$work/gh.log" "$work/edit.txt"
printf '%s\n' "$published" >"$work/state.json"
GH_AFTER_EDIT=$published
if ! run_publish v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "already published release"
fi
[[ -f "$work/edit.txt" ]] || fail "already published release was not updated"
printf 'ok already published\n'

fixture 1.2.3
rm -f "$work/gh.log" "$work/edit.txt"
printf '%s\n' '{"isDraft":true,"isPrerelease":true,"tagName":"v1.2.3"}' >"$work/state.json"
GH_AFTER_EDIT=$published
if run_publish v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "prerelease was published"
fi
if [[ -f "$work/edit.txt" ]]; then
  fail "prerelease called gh release edit"
fi
printf 'ok refuse prerelease\n'

fixture 1.2.3
rm -f "$work/gh.log" "$work/edit.txt"
printf '%s\n' '{"isDraft":true,"isPrerelease":false,"tagName":"v9.9.9"}' >"$work/state.json"
if run_publish v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "mismatched tag was published"
fi
[[ ! -f "$work/edit.txt" ]] || fail "mismatched tag called gh release edit"
printf 'ok refuse mismatched tag\n'

fixture 9.9.9
rm -f "$work/gh.log" "$work/edit.txt"
printf '%s\n' "$draft" >"$work/state.json"
if run_publish v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "gate mismatch was published"
fi
[[ ! -f "$work/gh.log" ]] || fail "gate mismatch called gh"
printf 'ok refuse gate mismatch before gh\n'

fixture 1.2.3
rm -f "$work/gh.log"
if env PATH="$work/bin:$PATH" GITHUB_REPOSITORY='not a repo' GH_TOKEN=test \
  PUBLISH_CONFIRM_WAIT=0 "$script" v1.2.3 "$work/repo" >"$work/out" 2>"$work/err"; then
  fail "bad repository name succeeded"
fi
printf 'ok refuse bad repository\n'

printf 'ok\n'
