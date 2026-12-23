#!/bin/sh
# Prints a benchmark table. Needs root on a disposable Linux machine; locally:
# TCLOUD_BENCH=1 scripts/dev-test.sh -v -run TestBenchmarks ./internal/e2e
set -eu
cd "$(dirname "$0")/.."
TCLOUD_BENCH=1 TCLOUD_PRIVILEGED=1 go test -count=1 -v -timeout 10m -run '^TestBenchmarks$' ./internal/e2e | tee /dev/stderr | sed -n '/BENCH-BEGIN/,/BENCH-END/p' | grep -v BENCH- >"$1"
