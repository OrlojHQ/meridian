#!/usr/bin/env bash
# Exercise the actual multi-command recipe without changing either client.
set -euo pipefail
cd "$(dirname "$0")/.."

go() { [[ $scenario != go-error ]]; }
bun() { [[ $scenario != ts-error ]]; }
diff() {
  case $2 in
    pkg/client) [[ $scenario != go-drift && $scenario != both ]] ;;
    frontend/src/api/generated) [[ $scenario != ts-drift && $scenario != both ]] ;;
    *) return 2 ;;
  esac
}
export -f go bun diff
export scenario=match
make -s check-generated
for scenario in go-drift ts-drift both go-error ts-error; do
  if make -s check-generated >/dev/null 2>&1; then
    echo "check-generated incorrectly passed: $scenario" >&2
    exit 1
  fi
done
