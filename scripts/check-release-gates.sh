#!/usr/bin/env bash
# Confirm a stable tag matches the Helm chart appVersion and the changelog.
#
# Usage: scripts/check-release-gates.sh TAG [ROOT]
# TAG is vMAJOR.MINOR.PATCH with no prerelease suffix. ROOT defaults to the
# repository root. The chart gate reads deploy/helm/meridian/Chart.yaml.
# The changelog gate requires a Keep a Changelog section "## [VERSION]".
# Exits 0 when both gates pass. Exits 1 with the reason on stderr otherwise.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: scripts/check-release-gates.sh TAG [ROOT]" >&2
  exit 1
fi

tag=$1
if [[ $# -eq 2 ]]; then
  root=$2
else
  root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
fi

if [[ ! "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
  echo "tag ${tag} is not a stable vMAJOR.MINOR.PATCH release" >&2
  exit 1
fi
version=${tag#v}

chart=${root}/deploy/helm/meridian/Chart.yaml
changelog=${root}/CHANGELOG.md
if [[ ! -f "$chart" || ! -f "$changelog" ]]; then
  echo "missing chart or changelog under ${root}" >&2
  exit 1
fi

app=$(awk '
  /^appVersion:/ {
    value = $2
    gsub(/"/, "", value)
    print value
    exit
  }
' "$chart")

if [[ "$app" != "$version" ]]; then
  echo "chart appVersion is ${app:-<empty>}, tag is ${version}" >&2
  exit 1
fi

if ! grep -Eq "^## \\[${version}\\]([[:space:]]|\$)" "$changelog"; then
  echo "CHANGELOG.md has no section for ${version}" >&2
  exit 1
fi

echo "Release gates passed for ${tag}: chart appVersion ${app}, changelog section present."
