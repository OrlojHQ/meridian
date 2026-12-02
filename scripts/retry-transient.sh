#!/usr/bin/env bash
# Retry a command when it fails because of a transient network error.
#
# Usage:
#   scripts/retry-transient.sh [--attempts N] [--wait SECONDS] -- command [args...]
#   scripts/retry-transient.sh --check FILE
#
# The command runs up to N times (default 3, maximum 5). A failure is retried
# only when its combined output matches a known transient network failure:
# a registry blob transfer that ends early, curl transport errors such as
# error 618, an HTTP/2 stream reset, or a dropped connection while downloading
# or pushing. Any other failure stops immediately, so a compile error or a
# failed test is not run again.
#
# The wait before the next attempt starts at SECONDS (default 10, maximum 60)
# and doubles. It is capped at 120 seconds. Each attempt is logged on stderr.
# The command's own stdout and stderr are passed through unchanged.
#
# --check reads FILE and exits 0 when the text matches, printing a short
# reason. It exits 1 when the text does not match. It does not run a command.
set -euo pipefail

max_attempts=3
wait_seconds=10
check_file=

usage() {
  echo "usage: scripts/retry-transient.sh [--attempts N] [--wait SECONDS] -- command [args...]" >&2
  echo "       scripts/retry-transient.sh --check FILE" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --attempts)
      [[ $# -ge 2 ]] || usage
      max_attempts=$2
      shift 2
      ;;
    --wait)
      [[ $# -ge 2 ]] || usage
      wait_seconds=$2
      shift 2
      ;;
    --check)
      [[ $# -ge 2 ]] || usage
      check_file=$2
      shift 2
      ;;
    --)
      shift
      break
      ;;
    *)
      usage
      ;;
  esac
done

if [[ -n "$check_file" && $# -gt 0 ]]; then
  usage
fi
if [[ ! "$max_attempts" =~ ^[1-9][0-9]*$ || "$max_attempts" -gt 5 ]]; then
  echo "attempts must be an integer from 1 to 5" >&2
  exit 2
fi
if [[ ! "$wait_seconds" =~ ^[0-9]+$ || "$wait_seconds" -gt 60 ]]; then
  echo "wait must be an integer from 0 to 60" >&2
  exit 2
fi

# Print a short reason when TEXT is a transient network failure.
# The match is line-oriented so an unrelated EOF later in a log does not
# combine with an earlier registry name.
transient_reason() {
  local text=$1
  text=$(printf '%s\n' "$text" | tr '[:upper:]' '[:lower:]')
  if printf '%s\n' "$text" | grep -Eq 'curl: \((618|92|56|55|52|35|28|18|7|6)\)|curl error 618|(^|[^0-9])error: 618([^0-9]|$)'; then
    printf '%s\n' "curl transport error"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq 'http/2 stream'; then
    printf '%s\n' "http/2 stream error"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq 'blobs/sha256[^[:cntrl:]]*eof|ghcr\.io[^[:cntrl:]]*eof'; then
    printf '%s\n' "registry blob transfer ended early"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq 'connection reset by peer|tls handshake timeout|i/o timeout|temporary failure in name resolution|could not resolve host|connection timed out|empty reply from server|use of closed network connection|server misbehaving|operation timed out|transfer closed with outstanding read data|the remote end hung up unexpectedly|early eof|rpc failed|net/http: request canceled'; then
    printf '%s\n' "network connection failed"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq '502 bad gateway|503 service unavailable|504 gateway'; then
    printf '%s\n' "temporary http server error"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq 'temporary failure resolving|hash sum mismatch|e: failed to fetch'; then
    printf '%s\n' "package download failed"
    return 0
  fi
  if printf '%s\n' "$text" | grep -Eq 'not acquired by runner'; then
    printf '%s\n' "runner did not acquire the job"
    return 0
  fi
  return 1
}

if [[ -n "$check_file" ]]; then
  if [[ ! -f "$check_file" ]]; then
    echo "check file must exist" >&2
    exit 2
  fi
  if reason=$(transient_reason "$(cat "$check_file")"); then
    printf '%s\n' "$reason"
    exit 0
  fi
  exit 1
fi

if [[ $# -eq 0 ]]; then
  usage
fi

name=$(basename "$0")
delay=$wait_seconds
attempt=1
while true; do
  out=$(mktemp)
  err=$(mktemp)
  set +e
  "$@" >"$out" 2>"$err"
  status=$?
  set -e
  cat "$out"
  cat "$err" >&2
  if [[ "$status" -eq 0 ]]; then
    rm -f "$out" "$err"
    exit 0
  fi
  combined=$(mktemp)
  cat "$out" "$err" >"$combined"
  if reason=$(transient_reason "$(cat "$combined")"); then
    rm -f "$out" "$err" "$combined"
    if [[ "$attempt" -ge "$max_attempts" ]]; then
      echo "${name}: attempt ${attempt}/${max_attempts} failed with status ${status} (${reason}). Not retrying." >&2
      exit "$status"
    fi
    echo "${name}: attempt ${attempt}/${max_attempts} failed with status ${status} (${reason}). Waiting ${delay}s." >&2
    sleep "$delay"
    if [[ "$delay" -gt 0 ]]; then
      delay=$((delay * 2))
      if [[ "$delay" -gt 120 ]]; then
        delay=120
      fi
    fi
    attempt=$((attempt + 1))
    continue
  fi
  echo "${name}: attempt ${attempt}/${max_attempts} failed with status ${status}. The failure is not a transient network error. Not retrying." >&2
  rm -f "$out" "$err" "$combined"
  exit "$status"
done
