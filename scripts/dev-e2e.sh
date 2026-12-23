#!/bin/sh
# Runs each end-to-end test in a disposable container of its own, two at a
# time. Usage: scripts/dev-e2e.sh <log directory> [test names]
set -u
cd "$(dirname "$0")/.."
out=$1; shift; mkdir -p "$out"
[ $# -gt 0 ] || set -- $(grep -ho '^func Test[A-Z][A-Za-z]*(t ' internal/e2e/*_test.go | sed 's/func //;s/(t //')
printf '%s\n' "$@" | xargs -P "${JOBS:-2}" -I{} sh -c 'scripts/dev-test.sh -v -timeout 4m -run "^{}\$" ./internal/e2e >"'"$out"'/{}.log" 2>&1; grep -E "^(---|ok|FAIL|panic)" "'"$out"'/{}.log" | tr "\n" " "; echo'
