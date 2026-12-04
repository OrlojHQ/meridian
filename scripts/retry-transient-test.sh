#!/usr/bin/env bash
# Decisions and bounds for scripts/retry-transient.sh.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)
script=${root}/scripts/retry-transient.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/meridian-retry-transient.XXXXXX")
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

check_reason() {
  local label=$1 text=$2 want=$3
  local reason
  printf '%s\n' "$text" >"$work/text"
  if ! reason=$("$script" --check "$work/text"); then
    fail "${label}: expected a transient match"
  fi
  if [[ "$reason" != "$want" ]]; then
    fail "${label}: expected ${want}, got ${reason}"
  fi
  printf 'ok %s\n' "$label"
}

check_stable() {
  local label=$1 text=$2
  printf '%s\n' "$text" >"$work/text"
  if "$script" --check "$work/text" >"$work/out" 2>"$work/err"; then
    fail "${label}: unexpectedly transient ($(cat "$work/out"))"
  fi
  printf 'ok %s\n' "$label"
}

check_reason "curl 618" "curl: (618) HTTP/2 stream 0 was not closed cleanly: PROTOCOL_ERROR" "curl transport error"
check_reason "curl error phrase" "Install failed: curl error 618" "curl transport error"
check_reason "curl 28" "curl: (28) Operation timed out" "curl transport error"
check_reason "http/2 stream" "HTTP/2 stream 1 was not closed cleanly" "http/2 stream error"
check_reason "registry blob eof" "Head https://ghcr.io/v2/orlojhq/meridiand/blobs/sha256:abc: EOF" "registry blob transfer ended early"
check_reason "connection reset" "read tcp 10.0.0.1:443: connection reset by peer" "network connection failed"
check_reason "http 503" "HTTP 503 Service Unavailable" "temporary http server error"
check_reason "apt fetch" "E: Failed to fetch https://example.invalid/pool/main/curl.deb" "package download failed"
check_reason "runner" "The job was not acquired by Runner of type hosted even after multiple attempts" "runner did not acquire the job"

check_stable "bare eof" "unexpected EOF"
check_stable "compile error" "main.go:10:5: syntax error: unexpected name"
check_stable "test failure" "--- FAIL: TestPublish (0.01s)"
check_stable "auth failure" "denied: unauthorized"
check_stable "curl 22 http 404" "curl: (22) The requested URL returned error: 404"

count=$work/count
: >"$count"
status=0
"$script" --attempts 3 --wait 0 -- bash -c "printf x >> \"$count\"; echo 'curl: (618) stream'; exit 22" >"$work/out" 2>"$work/err" || status=$?
if [[ "$status" -ne 22 ]]; then
  fail "transient command: expected status 22, got ${status}"
fi
if [[ "$(wc -c <"$count" | tr -d ' ')" -ne 3 ]]; then
  fail "transient command: expected 3 attempts, got $(wc -c <"$count" | tr -d ' ')"
fi
if ! grep -q 'attempt 1/3' "$work/err" || ! grep -q 'attempt 3/3' "$work/err"; then
  fail "transient command: attempts were not logged"
fi
if ! grep -q 'curl transport error' "$work/err"; then
  fail "transient command: the reason was not logged"
fi
printf 'ok transient command retries three times\n'

: >"$count"
status=0
"$script" --attempts 3 --wait 0 -- bash -c "printf x >> \"$count\"; echo 'syntax error'; exit 2" >"$work/out" 2>"$work/err" || status=$?
if [[ "$status" -ne 2 ]]; then
  fail "stable command: expected status 2, got ${status}"
fi
if [[ "$(wc -c <"$count" | tr -d ' ')" -ne 1 ]]; then
  fail "stable command was retried"
fi
if ! grep -q 'not a transient network error' "$work/err"; then
  fail "stable command: the stop reason was not logged"
fi
printf 'ok stable command is not retried\n'

: >"$count"
"$script" --attempts 3 --wait 0 -- bash -c "printf x >> \"$count\"; echo 'curl: (618) stream'; exit 22" >"$work/out" 2>"$work/err" || true
# The line above uses attempts 3. A single allowed attempt must not loop.
: >"$count"
status=0
"$script" --attempts 1 --wait 0 -- bash -c "printf x >> \"$count\"; echo 'curl: (618) stream'; exit 22" >"$work/out" 2>"$work/err" || status=$?
if [[ "$status" -ne 22 || "$(wc -c <"$count" | tr -d ' ')" -ne 1 ]]; then
  fail "one attempt still retried (status ${status})"
fi
printf 'ok a single attempt does not retry\n'

: >"$count"
"$script" --attempts 2 --wait 0 -- bash -c "printf x >> \"$count\"; echo ready" >"$work/out" 2>"$work/err"
if [[ "$(cat "$work/out")" != "ready" ]]; then
  fail "successful stdout was not preserved"
fi
if [[ "$(wc -c <"$count" | tr -d ' ')" -ne 1 ]]; then
  fail "successful command ran more than once"
fi
printf 'ok success runs once\n'

status=0
"$script" --attempts 6 -- true >"$work/out" 2>"$work/err" || status=$?
if [[ "$status" -ne 2 ]]; then
  fail "attempts above 5 should be rejected, got ${status}"
fi
printf 'ok attempt cap is rejected\n'

status=0
"$script" --check "$work/missing-file" >"$work/out" 2>"$work/err" || status=$?
if [[ "$status" -ne 2 ]]; then
  fail "missing check file should exit 2, got ${status}"
fi
printf 'ok missing check file\n'

printf 'ok\n'
