#!/usr/bin/env bash
# Gates for scripts/check-release-gates.sh.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
script=${root}/scripts/check-release-gates.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/meridian-release-gates.XXXXXX")
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  if [[ -f "$work/err" ]]; then
    cat "$work/err" >&2
  fi
  exit 1
}

fixture() {
  local version=$1
  mkdir -p "$work/repo/deploy/helm/meridian"
  printf 'name: meridian\nappVersion: "%s"\n' "$version" >"$work/repo/deploy/helm/meridian/Chart.yaml"
  printf '# Changelog\n\n## [%s] - 2026-01-01\n\n- note\n' "$version" >"$work/repo/CHANGELOG.md"
}

expect_ok() {
  local label=$1
  shift
  if ! "$@" >"$work/out" 2>"$work/err"; then
    fail "${label} failed"
  fi
  printf 'ok %s\n' "$label"
}

expect_fail() {
  local label=$1
  shift
  if "$@" >"$work/out" 2>"$work/err"; then
    fail "${label} succeeded"
  fi
  printf 'ok %s\n' "$label"
}

fixture 1.2.3
expect_ok "matching tag" "$script" v1.2.3 "$work/repo"
expect_fail "prerelease tag" "$script" v1.2.3-rc1 "$work/repo"
expect_fail "missing patch" "$script" v1.2 "$work/repo"
expect_fail "leading zero" "$script" v01.2.3 "$work/repo"
printf 'appVersion: "9.9.9"\n' >"$work/repo/deploy/helm/meridian/Chart.yaml"
expect_fail "different chart" "$script" v1.2.3 "$work/repo"

fixture 1.2.3
printf '# Changelog\n\n## [Unreleased]\n' >"$work/repo/CHANGELOG.md"
expect_fail "missing changelog section" "$script" v1.2.3 "$work/repo"

expect_fail "no arguments" "$script"

app=$(awk '
  /^appVersion:/ {
    value = $2
    gsub(/"/, "", value)
    print value
    exit
  }
' "$root/deploy/helm/meridian/Chart.yaml")
[[ -n "$app" ]] || fail "repository chart has no appVersion"
expect_ok "repository tree" "$script" "v${app}" "$root"

printf 'ok\n'
