#!/usr/bin/env bash

set -euo pipefail
umask 077

root=${CLYDE_RESET_TEST_ROOT:?The reset fixture requires CLYDE_RESET_TEST_ROOT.}
if [[ "$root" != /tmp/clyde-reset-* || "${root#/tmp/}" == */* ]]; then
    printf '%s\n' 'The reset fixture root must be a direct child of /tmp.' >&2
    exit 1
fi

manager=${0##*/}
if [[ "$manager" == systemctl && ${1:-} == --user ]]; then
    shift
fi

printf '%s %s\n' "$manager" "$*" >> "$root/commands"
case ${1:-} in
    print|status)
        if [[ -e "$root/installed" ]]; then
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
