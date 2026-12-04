#!/usr/bin/env bash
# scripts/collect-failed-job-text.py keeps failed-step text by job name.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
script=${root}/scripts/collect-failed-job-text.py
work=$(mktemp -d "${TMPDIR:-/tmp}/meridian-failed-log.XXXXXX")
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

if ! command -v jq >/dev/null 2>&1; then
  fail "jq is required"
fi

job='Build, attest, and draft release'
{
  printf '%s\tBuild and publish draft release\tcompiling\n' "$job"
  printf '%s\tBuild and publish draft release\tHead https://ghcr.io/v2/orlojhq/meridiand/blobs/sha256:abc: EOF\n' "$job"
  printf 'Publish Linux desktop package\tUpload desktop package\thello\n'
  printf 'not a log line\n'
} >"$work/log"

python3 "$script" "$work/log" >"$work/out"
text=$(jq -r --arg job "$job" '.[$job]' "$work/out")
if [[ "$text" != *"blobs/sha256:abc: EOF"* || "$text" != *"compiling"* ]]; then
  fail "registry line was not kept: ${text}"
fi
other=$(jq -r '.["Publish Linux desktop package"]' "$work/out")
if [[ "$other" != "hello" ]]; then
  fail "second job text was ${other}"
fi
printf 'ok grouped log lines\n'

{
  for i in $(seq 1 4000); do
    printf 'Job\tStep\tline %s\n' "$i"
  done
} >"$work/long"
python3 "$script" "$work/long" >"$work/out"
if ! jq -e '.Job | contains("line 4000") and (contains("line 1\n") | not)' "$work/out" >/dev/null; then
  fail "long log did not keep the tail"
fi
printf 'ok long log keeps the tail\n'

printf 'ok\n'
