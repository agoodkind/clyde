#!/usr/bin/env bash

set -euo pipefail

cd -- "${0%/*}/.."

CLYDE_TEST_DIRECTORY=$(mktemp -d)
trap 'rm -rf -- "$CLYDE_TEST_DIRECTORY"' EXIT

export CLYDE_TEST_BINARY="$CLYDE_TEST_DIRECTORY/clyde"
printf '%s\n' 'Build the Clyde executable for subprocess tests.' >&2
time go build -ldflags=-w -o "$CLYDE_TEST_BINARY" ./cmd/clyde

export CLYDE_TEST_RESET_SERVICE_MANAGER="$CLYDE_TEST_DIRECTORY/reset-service-manager"
printf '%s\n' 'Build the reset service manager fixture.' >&2
time go build -ldflags=-w -o "$CLYDE_TEST_RESET_SERVICE_MANAGER" ./internal/daemon/testdata/reset-service-manager

printf '%s\n' 'Start the executable once before subprocess tests.' >&2
time env CLYDE_SELF_RELOAD_PROBE=1 "$CLYDE_TEST_BINARY" __clyde_self_reload_probe__ >&2

if [[ ${1:-} == --make ]]; then
    shift
    make test "GO_TEST_TARGETS=$*"
else
    go test "$@"
fi
