#!/usr/bin/env bash

set -euo pipefail
umask 077

FIXTURE_ROOT=${CLYDE_RESET_TEST_ROOT:?The reset fixture requires CLYDE_RESET_TEST_ROOT.}
if [[ "$FIXTURE_ROOT" != /tmp/clyde-reset-* || "${FIXTURE_ROOT#/tmp/}" == */* ]]; then
    printf '%s\n' 'The reset fixture root must be a direct child of /tmp.' >&2
    exit 1
fi

MANAGER=${0##*/}
if [[ "$MANAGER" == systemctl && ${1:-} == --user ]]; then
    shift
fi

printf '%s %s\n' "$MANAGER" "$*" >> "$FIXTURE_ROOT/commands"
case ${1:-} in
    print|status)
        if [[ -e "$FIXTURE_ROOT/installed" ]]; then
            printf '%s\n' 'fixture daemon is running'
        else
            printf '%s\n' 'fixture old registration'
        fi
        ;;
    show)
        printf '%s\n' loaded
        ;;
    disable|daemon-reload|enable)
        ;;
    bootout)
        if (( $# != 3 )); then
            exec "${0%/*}/reset-service-manager" "$@"
        fi
        ;;
    *)
        exec "${0%/*}/reset-service-manager" "$@"
        ;;
esac
