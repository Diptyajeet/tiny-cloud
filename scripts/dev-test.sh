#!/bin/sh
# Runs privileged tests in a disposable container that only sees this
# repository, read-only. Usage: scripts/dev-test.sh [go test arguments]
# Remove everything it creates with: scripts/dev-test.sh --clean
set -eu
cd "$(dirname "$0")/.."
if [ "${1:-}" = --clean ]; then
	docker rm -f $(docker ps -aq --filter label=tcloud-dev) 2>/dev/null || true
	docker volume rm tcloud-dev-go tcloud-dev-data 2>/dev/null || true
	docker image rm tcloud-dev 2>/dev/null || true
	exit 0
fi
docker image inspect tcloud-dev >/dev/null 2>&1 || docker build -q -t tcloud-dev -f scripts/dev.Dockerfile scripts
[ $# -gt 0 ] || set -- ./...
export MSYS_NO_PATHCONV=1
# One package at a time: the leak test counts every network interface it sees.
exec docker run --rm --init --privileged --cgroupns=private --label tcloud-dev \
	-v "$(pwd -W 2>/dev/null || pwd):/src:ro" -v tcloud-dev-go:/go -v tcloud-dev-data:/data -w /src \
	-e TCLOUD_TEST_RACE="${TCLOUD_TEST_RACE:-}" -e TCLOUD_BENCH="${TCLOUD_BENCH:-}" -e TCLOUD_PRIVILEGED=1 -e TCLOUD_TEST_DATA=/data -e GOCACHE=/go/cache -e GOFLAGS=-buildvcs=false \
	tcloud-dev sh scripts/dev-entry.sh go test -count=1 -p 1 "$@"
