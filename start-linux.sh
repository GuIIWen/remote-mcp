#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

default_config="$SCRIPT_DIR/config.toml"
if [[ ! -f "$default_config" ]]; then
    default_config="$SCRIPT_DIR/config.example.toml"
fi

ARGS=()
if [[ $# -eq 0 ]]; then
    if [[ ! -f "$default_config" ]]; then
        echo "Go MCP configuration not found: $default_config" >&2
        exit 1
    fi
    ARGS=(-config "$default_config")
elif [[ "$1" != -* ]]; then
    config="$1"
    shift
    if [[ ! -f "$config" ]]; then
        echo "Go MCP configuration not found: $config" >&2
        exit 1
    fi
    ARGS=(-config "$config")
    if [[ $# -gt 0 && "$1" != -* ]]; then
        ARGS+=(-listen "$1")
        shift
    fi
    if [[ $# -gt 0 ]]; then
        ARGS+=("$@")
    fi
else
    has_config_or_info=false
    for arg in "$@"; do
        case "$arg" in
            -config|-config=*|--config|--config=*|-version|--version|-h|-help|--help)
                has_config_or_info=true
                break
                ;;
        esac
    done
    if [[ "$has_config_or_info" == false ]]; then
        if [[ ! -f "$default_config" ]]; then
            echo "Go MCP configuration not found: $default_config" >&2
            exit 1
        fi
        ARGS=(-config "$default_config")
    fi
    ARGS+=("$@")
fi

GO_BIN="${REMOTE_MCP_GO_EXE:-go}"
if ! command -v "$GO_BIN" >/dev/null 2>&1; then
    echo "Go 1.25 or newer is required. Add go to PATH or set REMOTE_MCP_GO_EXE." >&2
    exit 1
fi

BUILD_DIR="$SCRIPT_DIR/.build"
mkdir -p "$BUILD_DIR"
TARGET="$BUILD_DIR/remote-mcp-go"
STAGE="$BUILD_DIR/remote-mcp-go.$$"
trap 'rm -f -- "$STAGE"' EXIT

echo "[Remote MCP] Building static Linux binary (CGO_ENABLED=0)..." >&2
(
    cd "$SCRIPT_DIR"
    CGO_ENABLED=0 "$GO_BIN" build -mod=readonly -trimpath -o "$STAGE" .
)
mv -f -- "$STAGE" "$TARGET"
trap - EXIT

echo "[Remote MCP] Build complete. Launching $TARGET..." >&2
exec "$TARGET" "${ARGS[@]}"
