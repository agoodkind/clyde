#!/usr/bin/env bash
# Thin installer. It validates Clyde component selection before routing to the
# hosted release installer.
set -euo pipefail

usage() {
    printf 'usage: install.sh [--switch-to-release] ((--daemon | --hooks | --mcp)... | --binary-only)\n' >&2
}

fail() {
    usage
    printf 'install.sh: %s\n' "$1" >&2
    exit 1
}

installed_kind() {
    local binary="$1" output first
    if [[ ! -f "$binary" || ! -x "$binary" ]]; then
        return 1
    fi
    if ! output=$("$binary" update status </dev/null); then
        return 1
    fi

    first=${output%%$'\n'*}
    case "$first" in
        "build kind: development" | "build kind: release")
            printf '%s\n' "${first#build kind: }"
            return
            ;;
    esac

    # Older binaries report only their version. Recognize the published tag
    # formats and Git's local suffix without assuming that unknown text is a release.
    local tag='([0-9]{12}-[[:xdigit:]]+-[[:xdigit:]]{7,40}|v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?)'
    if [[ "$first" =~ ^current\ version:[[:space:]]+$tag$ ]]; then
        printf 'release\n'
    elif [[ "$first" =~ ^current\ version:[[:space:]]+$tag(-[0-9]+-g[[:xdigit:]]+(-dirty)?|-dirty)$ ]]; then
        printf 'development\n'
    else
        return 1
    fi
}

check_installation() {
    local binary="$1" target="$2" kind
    if [[ ! -e "$binary" && ! -L "$binary" ]]; then
        return
    fi

    if ! kind=$(installed_kind "$binary"); then
        printf 'Clyde cannot identify the build at %s. Check the installation before replacing it.\n' "$binary" >&2
    elif [[ "$kind" == "$target" ]]; then
        return
    else
        printf 'Clyde will not replace the %s build at %s with a %s build.\n' "$kind" "$binary" "$target" >&2
    fi

    if [[ "$target" == development ]]; then
        printf '%s\n' 'Run clyde update apply to update an official release.' \
            'Run ./install.sh --binary-only to reinstall an official release.' \
            'For local testing, run make build and then ./dist/clyde daemon sandbox.' \
            'To switch intentionally, run make deploy SWITCH_TO_DEVELOPMENT=1.' >&2
    else
        printf '%s\n' 'Use make deploy to update a development build.' \
            'Add --switch-to-release only for an intentional switch to an official release.' >&2
    fi
    exit 1
}

# Make uses this check without downloading the release installer.
if [[ "${1:-}" == --check-development ]]; then
    if [[ "${3:-}" != "command line" || "${4:-}" != 1 ]]; then
        check_installation "${2:?provide the installation path}" development
    fi
    printf 'allowed\n'
    exit 0
fi

BINARY_ONLY="0"
SWITCH_TO_RELEASE="0"
COMPONENT_ARGS=()
while (($# > 0)); do
    case "$1" in
        --daemon | --hooks | --mcp)
            COMPONENT_ARGS+=("$1")
            shift
            ;;
        --binary-only)
            BINARY_ONLY="1"
            shift
            ;;
        --switch-to-release)
            SWITCH_TO_RELEASE="1"
            shift
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *)
            fail "unknown argument: $1"
            ;;
    esac
done

if [[ "$BINARY_ONLY" == "1" && ${#COMPONENT_ARGS[@]} -gt 0 ]]; then
    fail "--binary-only cannot be combined with a component"
fi
if [[ "$BINARY_ONLY" == "0" && ${#COMPONENT_ARGS[@]} -eq 0 ]]; then
    fail "select at least one component"
fi

if [[ "$SWITCH_TO_RELEASE" == "0" ]]; then
    check_installation "${XDG_BIN_HOME:-${HOME}/.local/bin}/clyde" release
fi

INSTALLER_ARGS=(--repo agoodkind/clyde --binary clyde)
if [[ "$BINARY_ONLY" == "0" ]]; then
    INSTALLER_ARGS+=(-- install setup)
    INSTALLER_ARGS+=("${COMPONENT_ARGS[@]}")
fi

curl -fsSL https://raw.githubusercontent.com/agoodkind/go-makefile/main/install.sh \
    | bash -s -- "${INSTALLER_ARGS[@]}"
