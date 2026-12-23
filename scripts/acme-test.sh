#!/bin/sh
# Tests automatic certificates against Pebble on this machine. Pebble is a test
# tool: it is not a dependency of the module and is never part of a release.
set -eu
cd "$(dirname "$0")/.."
bin=$(mktemp -d); trap 'rm -rf "$bin"' EXIT
GOBIN=$bin go install github.com/letsencrypt/pebble/v2/cmd/pebble@v2.10.3 github.com/letsencrypt/pebble/v2/cmd/pebble-challtestsrv@v2.10.3
TCLOUD_PEBBLE=$bin go test -count=1 -v -timeout 3m -run '^TestACME$' ./internal/proxy/
