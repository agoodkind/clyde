#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" != "update status" ]]; then
    printf 'Unexpected command: %s\n' "$*" >&2
    exit 1
fi
printf '%s\n' "$BUILD_STATUS"
