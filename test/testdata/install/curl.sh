#!/usr/bin/env bash
set -euo pipefail
if [[ -n "${CURL_MARKER:-}" ]]; then
    printf 'called\n' > "$CURL_MARKER"
    exit 1
fi
cat "$XDG_BIN_HOME/installer.sh"
