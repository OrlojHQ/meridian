#!/usr/bin/env bash
# Decide whether a completed release attempt should rerun its failed jobs.
#
# The macOS desktop job is sometimes cancelled before a hosted runner accepts
# it. That attempt has no runner name, no steps, and an annotation that the
# job was not acquired. Rerunning failed jobs starts that job again and also
# starts jobs that depend on it. A job that received a runner, or any other
# job that failed or was cancelled, is left alone.
#
# Usage: scripts/retry-unacquired-release-job.sh JOBS.json ANNOTATIONS.json [LOGS.json]
# JOBS.json is the attempt's jobs array. ANNOTATIONS.json is the annotation
# array for the macOS desktop job (or [] when that job has none).
# LOGS.json is optional. It maps a job name to failed-step text. The release
# retry workflow passes it when RETRY_TRANSIENT=1.
# Env:
#   RUN_ATTEMPT           attempt that just completed (required, starting at 1)
#   MAX_ATTEMPTS          total attempts allowed, including the first (default 3)
#   MACOS_JOB_NAME        job name (default is the release workflow's macOS job)
#   RETRY_TRANSIENT       when 1, also rerun jobs whose failure is a known
#                         transient network error and that did not fail a test
#                         or compile step. Unset keeps the macOS-only decision.
#   IGNORED_FAILURE_JOBS  comma-separated job names that never count as a
#                         failed job. Used for a status job that only mirrors
#                         the macOS result.
# Stdout is one word: rerun, skip, or cap. The reason is on stderr.
# Exits 0 for a decision, 1 when the input cannot be read.
set -euo pipefail

if [[ $# -ne 2 && $# -ne 3 ]]; then
  echo "usage: scripts/retry-unacquired-release-job.sh JOBS.json ANNOTATIONS.json [LOGS.json]" >&2
  exit 1
fi

jobs_file=$1
annotations_file=$2
logs_file=${3:-}
script_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)

if [[ ! -f "$jobs_file" || ! -f "$annotations_file" ]]; then
  echo "jobs and annotations files must exist" >&2
  exit 1
fi

if ! command -v jq >/dev/null 2>&1; then
  echo "jq is required" >&2
  exit 1
fi

MAX_ATTEMPTS=${MAX_ATTEMPTS:-3}
macos_job_name=${MACOS_JOB_NAME:-Publish macOS desktop app}

if [[ ! "${RUN_ATTEMPT:-}" =~ ^[1-9][0-9]*$ ]]; then
  echo "RUN_ATTEMPT must be a positive integer" >&2
  exit 1
fi
if [[ ! "$MAX_ATTEMPTS" =~ ^[1-9][0-9]*$ ]]; then
  echo "MAX_ATTEMPTS must be a positive integer" >&2
  exit 1
fi
if [[ -z "$macos_job_name" ]]; then
  echo "MACOS_JOB_NAME is empty" >&2
  exit 1
fi

if ! jq -e 'type == "array" and all(type == "object")' "$jobs_file" >/dev/null; then
  echo "jobs file must be a JSON array of job objects" >&2
  exit 1
fi
if ! jq -e 'type == "array"' "$annotations_file" >/dev/null; then
  echo "annotations file must be a JSON array" >&2
  exit 1
fi
if [[ -n "$logs_file" ]]; then
  if [[ ! -f "$logs_file" ]]; then
    echo "logs file must exist" >&2
    exit 1
  fi
  if ! jq -e 'type == "object"' "$logs_file" >/dev/null; then
    echo "logs file must be a JSON object" >&2
    exit 1
  fi
fi

# A job GitHub never handed to a runner has an empty runner name, runner id
# 0 (or no id), and no steps. The jobs API uses "" and 0, not null.
never_started() {
  jq -e '
    (.runner_name // "") == ""
    and ((.runner_id // 0) == 0)
    and (
      .steps == null
      or ((.steps | type) == "array" and (.steps | length) == 0)
    )
  ' <<<"$1" >/dev/null
}

not_acquired() {
  jq -e '
    [ .[]? | select(type == "object")
      | (.message // "" | tostring), (.title // "" | tostring)
      | ascii_downcase
    ] | any(contains("not acquired"))
  ' "$annotations_file" >/dev/null
}

shorten() {
  local text=$1
  text=${text//$'\n'/ }
  if ((${#text} > 200)); then
    printf '%s' "${text:0:197}..."
  else
    printf '%s' "$text"
  fi
}

finish() {
  printf '%s\n' "$2" >&2
  printf '%s\n' "$1"
  exit 0
}

# IGNORED_FAILURE_JOBS is a comma-separated list. Job names do not contain
# commas. Empty entries are ignored.
job_ignored() {
  local name=$1 list entry
  list=",${IGNORED_FAILURE_JOBS:-},"
  while [[ "$list" == *,* ]]; do
    list=${list#*,}
    entry=${list%%,*}
    entry=${entry#"${entry%%[![:space:]]*}"}
    entry=${entry%"${entry##*[![:space:]]}"}
    if [[ -n "$entry" && "$entry" == "$name" ]]; then
      return 0
    fi
  done
  return 1
}

# These steps are the test, lint, or compile work. A network signature in
# their log must not rerun the job. Names are exact, so "Build and publish
# draft release" stays eligible.
step_blocks_retry() {
  case "$1" in
    "Verify generated source, tests, and policy" | \
      "Race test" | \
      "Vulnerability check" | \
      "Check release gates" | \
      "Apple signing hook" | \
      "Build universal disk image and app zip" | \
      "Build amd64 package" | \
      "Bootstrap" | \
      "Build" | \
      "Test" | \
      "Test UI" | \
      "Lint" | \
      "Build UI" | \
      "Check the embedded UI is current" | \
      "Test Helm policy" | \
      "Check whitespace" | \
      "Require every check" | \
      "Validate snapshot release" | \
      "Check desktop release scripts" | \
      "Test the shell" | \
      "Build the desktop app" | \
      "Check the Linux package name and files" | \
      "Build the universal release bundle" | \
      "List harness packs" | \
      "Build Capsule and pack images" | \
      "Scan working tree" | \
      "Scan full git history" | \
      "Scan dependency manifests" | \
      "Gate fixable high-severity vulnerabilities" | \
      "Upload SARIF")
      return 0
      ;;
  esac
  return 1
}

log_text_for() {
  local name=$1 text=""
  if [[ -n "$logs_file" ]]; then
    text=$(jq -r --arg name "$name" '.[$name] // ""' "$logs_file")
  fi
  if [[ "$name" == "$macos_job_name" ]]; then
    local annotations
    annotations=$(jq -r '
      [ .[]? | select(type == "object")
        | (.message // "" | tostring), (.title // "" | tostring)
      ] | join("\n")
    ' "$annotations_file")
    text="${text}"$'\n'"${annotations}"
  fi
  printf '%s\n' "$text"
}

text_matches() {
  local text=$1 pattern=$2
  printf '%s\n' "$text" | grep -Eqi -- "$pattern"
}

# RETRY_TRANSIENT=1 reruns failed jobs when every real failure is either a
# runner that never accepted the job or a known transient network error.
# A test or compile failure, or any other failure, leaves the run alone.
decide_transient() {
  local dupes job name conclusion text denied step reason
  dupes=$(jq -r '[group_by(.name)[] | select(length > 1) | .[0].name // "(unnamed job)"] | .[]' "$jobs_file")
  if [[ -n "$dupes" ]]; then
    echo "Duplicate job names:" >&2
    printf '%s\n' "$dupes" >&2
    exit 1
  fi

  local -a retryable=() blockers=()
  while IFS= read -r job; do
    name=$(jq -r '.name // ""' <<<"$job")
    if [[ -z "$name" ]]; then
      name="(unnamed job)"
    fi
    if job_ignored "$name"; then
      echo "  ${name} is ignored for the retry decision." >&2
      continue
    fi
    conclusion=$(jq -r '.conclusion // ""' <<<"$job")
    case "$conclusion" in
      success | skipped | neutral | "")
        continue
        ;;
    esac
    text=$(log_text_for "$name")
    if never_started "$job" && text_matches "$text" 'higher priority|concurrency group|canceling since'; then
      echo "  ${name} was cancelled by a newer run." >&2
      continue
    fi
    if [[ "$conclusion" == "cancelled" || "$conclusion" == "failure" ]] && never_started "$job"; then
      if text_matches "$text" 'not acquired'; then
        retryable+=("${name} was not acquired by a runner")
      else
        blockers+=("${name} was cancelled before a runner accepted it")
      fi
      continue
    fi
    if [[ "$conclusion" == "cancelled" ]]; then
      blockers+=("${name} concluded cancelled")
      continue
    fi
    denied=""
    while IFS= read -r step; do
      [[ -z "$step" ]] && continue
      if step_blocks_retry "$step"; then
        denied=$step
        break
      fi
    done < <(jq -r '[.steps[]? | select(type == "object" and .conclusion == "failure") | .name // empty] | .[]' <<<"$job")
    if [[ -n "$denied" ]]; then
      blockers+=("${name} failed in ${denied}")
      continue
    fi
    reason_file=$(mktemp)
    printf '%s\n' "$text" >"$reason_file"
    if reason=$("$script_dir/retry-transient.sh" --check "$reason_file" 2>/dev/null); then
      rm -f "$reason_file"
      retryable+=("${name} failed with a transient network error (${reason})")
      continue
    fi
    rm -f "$reason_file"
    blockers+=("${name} concluded ${conclusion}")
  done < <(jq -c '.[]' "$jobs_file")

  local joined_blockers="" joined_retryable=""
  if ((${#blockers[@]} > 0)); then
    joined_blockers=$(printf '%s; ' "${blockers[@]}")
    joined_blockers=${joined_blockers%; }
  fi
  if ((${#retryable[@]} > 0)); then
    joined_retryable=$(printf '%s; ' "${retryable[@]}")
    joined_retryable=${joined_retryable%; }
  fi
  if ((${#blockers[@]} > 0)); then
    extra=""
    if [[ -n "$joined_retryable" ]]; then
      extra=" Retryable jobs were also present: ${joined_retryable}."
    fi
    finish skip "Skip: a job failed outside the transient network class: ${joined_blockers}.${extra}"
  fi
  if ((${#retryable[@]} == 0)); then
    finish skip "Skip: no job failed with a transient network error or an unacquired runner."
  fi
  if ((RUN_ATTEMPT >= MAX_ATTEMPTS)); then
    finish cap "Cap: ${joined_retryable}. Attempt ${RUN_ATTEMPT} has reached the cap of ${MAX_ATTEMPTS}."
  fi
  finish rerun "Rerun: ${joined_retryable}."
}

printf 'Attempt %s of %s.\n' "$RUN_ATTEMPT" "$MAX_ATTEMPTS" >&2
echo "Jobs:" >&2
jq -r '
  def runner:
    if (.runner_name // "") == "" then "none" else .runner_name end;
  def nsteps:
    if (.steps | type) == "array" then (.steps | length) else 0 end;
  .[]
  | "  \(.name // "(unnamed job)"): conclusion=\(.conclusion // "none"), runner=\(runner), steps=\(nsteps)"
' "$jobs_file" >&2

macos_jobs=()
while IFS= read -r line; do
  macos_jobs+=("$line")
done < <(jq -c --arg name "$macos_job_name" '.[] | select(.name == $name)' "$jobs_file")

if ((${#macos_jobs[@]} > 1)); then
  echo "Expected one job named ${macos_job_name}, found ${#macos_jobs[@]}." >&2
  exit 1
fi

if [[ "${RETRY_TRANSIENT:-}" == "1" ]]; then
  decide_transient
fi

blockers=()
while IFS= read -r job; do
  name=$(jq -r '.name // ""' <<<"$job")
  if [[ -z "$name" ]]; then
    name="(unnamed job)"
  fi
  if [[ "$name" == "$macos_job_name" ]]; then
    continue
  fi
  if job_ignored "$name"; then
    continue
  fi
  conclusion=$(jq -r '.conclusion // ""' <<<"$job")
  case "$conclusion" in
    success|skipped|neutral|"")
      ;;
    cancelled)
      if never_started "$job"; then
        blockers+=("${name} was cancelled before a runner accepted it")
      else
        blockers+=("${name} concluded cancelled")
      fi
      ;;
    *)
      blockers+=("${name} concluded ${conclusion}")
      ;;
  esac
done < <(jq -c '.[]' "$jobs_file")

joined=""
if ((${#blockers[@]} > 0)); then
  joined=$(printf '%s; ' "${blockers[@]}")
  joined=${joined%; }
fi

if ((${#macos_jobs[@]} == 0)); then
  finish skip "Skip: this attempt has no job named ${macos_job_name}."
fi

macos=${macos_jobs[0]}
conclusion=$(jq -r '.conclusion // ""' <<<"$macos")
runner=$(jq -r 'if (.runner_name // "") == "" then "none" else .runner_name end' <<<"$macos")
steps=$(jq -r 'if (.steps | type) == "array" then (.steps | length) else 0 end' <<<"$macos")
failed_step=$(jq -r '[.steps[]? | select(type == "object" and .conclusion == "failure") | .name // empty] | first // empty' <<<"$macos")

if [[ "$conclusion" == "cancelled" || "$conclusion" == "failure" ]] && never_started "$macos" && not_acquired; then
  if ((${#blockers[@]} > 0)); then
    finish skip "Skip: ${macos_job_name} was not acquired by a runner, but other jobs are not that kind of miss: ${joined}."
  fi
  if ((RUN_ATTEMPT >= MAX_ATTEMPTS)); then
    finish cap "Cap: ${macos_job_name} was not acquired by a runner, and attempt ${RUN_ATTEMPT} has reached the cap of ${MAX_ATTEMPTS}."
  fi
  quote=$(jq -r '
    [ .[]? | select(type == "object")
      | (.message // "" | tostring), (.title // "" | tostring)
      | select(ascii_downcase | contains("not acquired"))
      | gsub("\\s+"; " ")
    ][0] // "the job was not acquired"
  ' "$annotations_file")
  quote=$(shorten "$quote")
  finish rerun "Rerun: ${macos_job_name} concluded ${conclusion} before a runner accepted it. Annotation: ${quote}. No other job failed or was cancelled."
fi

summary=$(jq -r '
  [ .[]? | select(type == "object")
    | (.message // "" | tostring), (.title // "" | tostring)
    | gsub("^\\s+|\\s+$"; "")
    | select(length > 0)
    | gsub("\\s+"; " ")
  ] | unique | join(" | ")
' "$annotations_file")
if [[ -z "$summary" ]]; then
  summary="none"
fi
summary=$(shorten "$summary")

if [[ "$conclusion" == "cancelled" || "$conclusion" == "failure" ]] && never_started "$macos"; then
  extra=""
  if ((${#blockers[@]} > 0)); then
    extra=" Other jobs: ${joined}."
  fi
  finish skip "Skip: ${macos_job_name} never started (conclusion=${conclusion}), and its annotations do not say the job was not acquired. Annotations: ${summary}.${extra}"
fi

extra=""
if ((${#blockers[@]} > 0)); then
  extra=" Other jobs: ${joined}."
fi
if [[ -n "$failed_step" ]]; then
  finish skip "Skip: ${macos_job_name} concluded ${conclusion:-none} after it started (runner=${runner}, steps=${steps}, failed step=${failed_step}).${extra}"
fi
finish skip "Skip: ${macos_job_name} concluded ${conclusion:-none} (runner=${runner}, steps=${steps}).${extra}"
