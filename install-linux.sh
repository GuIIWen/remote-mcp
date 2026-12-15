#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
BUILD_DIR="$SCRIPT_DIR/.build"
BIN_PATH="$BUILD_DIR/remote-mcp-go"
KEYS_BIN_PATH="$BUILD_DIR/setup-ssh-keys"

SERVICE_NAME="remote-mcp"
CONFIG_PATH="$SCRIPT_DIR/config.toml"
LISTEN_ADDR=""
LOG_FILE="$HOME/.local/state/remote-mcp/daemon.log"
SSH_AUTH_SOCK_OPT=""
INSTALL_CLIENT=""
LAZY=false
GPU_POLL=false
ENABLE_LINGER=true
DO_BUILD=true
FOLLOW_LOGS=false

usage() {
    cat <<'EOF'
Usage: ./install-linux.sh [command] [options]

Commands:
  install     Build static binary, install & start systemd --user service, verify /healthz (default)
  uninstall   Stop, disable, and remove the systemd --user service unit
  status      Show systemd service status and check /healthz
  reload      Send SIGHUP via systemd to hot-reload config.toml
  restart     Rebuild binary (unless --no-build), restart service, and verify /healthz
  logs        Show recent journalctl logs (add -f / --follow to stream)
  build       Build static Linux binaries (.build/remote-mcp-go and .build/setup-ssh-keys) only

Options:
  --config <path>              Path to config.toml (default: <repo>/config.toml)
  --listen <127.0.0.1:PORT>    Override loopback listen address
  --log-file <path>            Daemon log file path (default: ~/.local/state/remote-mcp/daemon.log)
  --service-name <name>        systemd user unit name without .service (default: remote-mcp)
  --ssh-auth-sock <path|auto>  Embed SSH_AUTH_SOCK in unit ("auto" uses current $SSH_AUTH_SOCK)
  --install-client <target>    Register MCP server in client(s): claude, codex, antigravity, all
  --lazy                       Start daemon with -lazy (connect on demand)
  --gpu-poll                   Start daemon with -gpu-poll (enable background GPU polling)
  --no-linger                  Skip enabling loginctl linger
  --no-build                   Reuse existing .build/remote-mcp-go without rebuilding
  -f, --follow                 Follow logs continuously (for the logs command)
  -h, --help                   Show this help message

Examples:
  ./install-linux.sh
  ./install-linux.sh install --config ~/remote-mcp/config.toml --install-client all
  ./install-linux.sh install --ssh-auth-sock auto --lazy
  ./install-linux.sh status
  ./install-linux.sh reload
  ./install-linux.sh logs -f
  ./install-linux.sh uninstall
EOF
}

CMD="install"
if [[ $# -gt 0 ]]; then
    case "$1" in
        install|uninstall|status|reload|restart|logs|build)
            CMD="$1"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
    esac
fi

while [[ $# -gt 0 ]]; do
    case "$1" in
        --config)
            [[ $# -ge 2 ]] || { echo "Error: --config requires a path" >&2; exit 2; }
            CONFIG_PATH="$2"
            shift 2
            ;;
        --config=*)
            CONFIG_PATH="${1#*=}"
            shift
            ;;
        --listen)
            [[ $# -ge 2 ]] || { echo "Error: --listen requires 127.0.0.1:PORT" >&2; exit 2; }
            LISTEN_ADDR="$2"
            shift 2
            ;;
        --listen=*)
            LISTEN_ADDR="${1#*=}"
            shift
            ;;
        --log-file)
            [[ $# -ge 2 ]] || { echo "Error: --log-file requires a path" >&2; exit 2; }
            LOG_FILE="$2"
            shift 2
            ;;
        --log-file=*)
            LOG_FILE="${1#*=}"
            shift
            ;;
        --service-name)
            [[ $# -ge 2 ]] || { echo "Error: --service-name requires a value" >&2; exit 2; }
            SERVICE_NAME="$2"
            shift 2
            ;;
        --service-name=*)
            SERVICE_NAME="${1#*=}"
            shift
            ;;
        --ssh-auth-sock)
            [[ $# -ge 2 ]] || { echo "Error: --ssh-auth-sock requires a path or 'auto'" >&2; exit 2; }
            SSH_AUTH_SOCK_OPT="$2"
            shift 2
            ;;
        --ssh-auth-sock=*)
            SSH_AUTH_SOCK_OPT="${1#*=}"
            shift
            ;;
        --install-client)
            [[ $# -ge 2 ]] || { echo "Error: --install-client requires claude|codex|antigravity|all" >&2; exit 2; }
            INSTALL_CLIENT="$2"
            shift 2
            ;;
        --install-client=*)
            INSTALL_CLIENT="${1#*=}"
            shift
            ;;
        --lazy)
            LAZY=true
            shift
            ;;
        --gpu-poll)
            GPU_POLL=true
            shift
            ;;
        --no-linger)
            ENABLE_LINGER=false
            shift
            ;;
        --no-build)
            DO_BUILD=false
            shift
            ;;
        -f|--follow)
            FOLLOW_LOGS=true
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "Error: unknown option: $1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

SERVICE_NAME="${SERVICE_NAME%.service}"
if [[ ! "$SERVICE_NAME" =~ ^[a-zA-Z0-9._-]+$ ]]; then
    echo "Error: invalid --service-name '$SERVICE_NAME' (allowed: a-zA-Z0-9._-)" >&2
    exit 2
fi
UNIT_NAME="${SERVICE_NAME}.service"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
UNIT_PATH="$UNIT_DIR/$UNIT_NAME"

expand_path() {
    local p="$1"
    if [[ "$p" == "~" ]]; then
        p="$HOME"
    elif [[ "$p" == "~/"* ]]; then
        p="$HOME/${p#~/}"
    fi
    if [[ "$p" != /* ]]; then
        p="$PWD/$p"
    fi
    if command -v realpath >/dev/null 2>&1; then
        realpath -m -- "$p"
    else
        printf '%s\n' "$p"
    fi
}

systemd_quote() {
    local s="$1"
    s="${s//\\/\\\\}"
    s="${s//\"/\\\"}"
    s="${s//%/%%}"
    printf '"%s"' "$s"
}

require_systemd_user() {
    if ! command -v systemctl >/dev/null 2>&1; then
        echo "Error: systemctl not found; use ./start-linux.sh on non-systemd hosts." >&2
        exit 1
    fi
    if ! systemctl --user show-environment >/dev/null 2>&1; then
        echo "Error: systemd --user session is not reachable (check XDG_RUNTIME_DIR / D-Bus)." >&2
        exit 1
    fi
}

build_binaries() {
    local go_bin="${REMOTE_MCP_GO_EXE:-go}"
    if ! command -v "$go_bin" >/dev/null 2>&1; then
        echo "Error: Go 1.25+ is required. Add go to PATH or set REMOTE_MCP_GO_EXE." >&2
        exit 1
    fi
    mkdir -p "$BUILD_DIR"
    local stage_main="$BUILD_DIR/remote-mcp-go.$$"
    local stage_keys="$BUILD_DIR/setup-ssh-keys.$$"
    trap 'rm -f -- "${stage_main:-}" "${stage_keys:-}"' RETURN
    echo "[Remote MCP] Building static Linux binaries (CGO_ENABLED=0)..." >&2
    (
        cd "$SCRIPT_DIR"
        CGO_ENABLED=0 "$go_bin" build -mod=readonly -trimpath -o "$stage_main" .
        CGO_ENABLED=0 "$go_bin" build -mod=readonly -trimpath -o "$stage_keys" ./cmd/setup-ssh-keys
    )
    mv -f -- "$stage_main" "$BIN_PATH"
    mv -f -- "$stage_keys" "$KEYS_BIN_PATH"
    echo "[Remote MCP] Built: $BIN_PATH ($("$BIN_PATH" -version))" >&2
}

detect_listen_addr() {
    if [[ -n "$LISTEN_ADDR" ]]; then
        printf '%s\n' "$LISTEN_ADDR"
        return
    fi
    local cfg="$1"
    local port=""
    if [[ -f "$cfg" ]]; then
        if command -v python3 >/dev/null 2>&1; then
            port="$(python3 - "$cfg" <<'PY' 2>/dev/null || true
import sys
try:
    import tomllib
except ImportError:
    sys.exit(0)
with open(sys.argv[1], "rb") as f:
    doc = tomllib.load(f)
p = doc.get("daemon", {}).get("port")
if isinstance(p, int) and 1 <= p <= 65535:
    print(p)
PY
)"
        fi
        if [[ -z "$port" ]]; then
            port="$(awk '
                /^[[:space:]]*\[daemon\][[:space:]]*(#.*)?$/ { in_d=1; next }
                /^[[:space:]]*\[/ { in_d=0 }
                in_d && /^[[:space:]]*port[[:space:]]*=[[:space:]]*[0-9]+/ {
                    sub(/^[^=]*=[[:space:]]*/, "")
                    sub(/[^0-9].*$/, "")
                    print; exit
                }
            ' "$cfg" 2>/dev/null || true)"
        fi
    fi
    if [[ -z "$port" ]]; then
        port="8765"
    fi
    printf '127.0.0.1:%s\n' "$port"
}

detect_unit_listen_addr() {
    if [[ -n "$LISTEN_ADDR" ]]; then
        printf '%s\n' "$LISTEN_ADDR"
        return
    fi
    if [[ -f "$UNIT_PATH" ]]; then
        local unit_listen=""
        unit_listen="$(grep -oE -- '-listen[[:space:]]+"?127\.0\.0\.1:[0-9]+"?' "$UNIT_PATH" 2>/dev/null | head -n 1 | sed -E 's/^-listen[[:space:]]+"?//; s/"$//' || true)"
        if [[ -n "$unit_listen" ]]; then
            printf '%s\n' "$unit_listen"
            return
        fi
        local unit_cfg=""
        unit_cfg="$(grep -oE -- '-config[[:space:]]+"[^"]+"' "$UNIT_PATH" 2>/dev/null | head -n 1 | sed -E 's/^-config[[:space:]]+"//; s/"$//' || true)"
        if [[ -n "$unit_cfg" && -f "$unit_cfg" ]]; then
            detect_listen_addr "$unit_cfg"
            return
        fi
    fi
    detect_listen_addr "$(expand_path "$CONFIG_PATH")"
}

probe_healthz_once() {
    local addr="$1"
    local url="http://${addr}/healthz"
    if command -v curl >/dev/null 2>&1; then
        curl -fsS --noproxy '*' --max-time 2 "$url" 2>/dev/null
        return $?
    elif command -v python3 >/dev/null 2>&1; then
        python3 - "$url" <<'PY' 2>/dev/null
import sys, urllib.request
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
with opener.open(sys.argv[1], timeout=2) as r:
    if r.status != 200:
        sys.exit(1)
    sys.stdout.write(r.read().decode())
PY
        return $?
    fi
    return 127
}

wait_healthz() {
    local addr="$1"
    local i out="" rc=0
    for i in $(seq 1 40); do
        rc=0
        out="$(probe_healthz_once "$addr")" || rc=$?
        if [[ $rc -eq 0 ]]; then
            echo "[Remote MCP] Health check OK (http://${addr}/healthz): ${out}" >&2
            return 0
        fi
        if [[ $rc -eq 127 ]]; then
            echo "[Remote MCP] Warning: neither curl nor python3 is available; skipping /healthz probe." >&2
            return 0
        fi
        sleep 0.25
    done
    echo "Error: service did not pass /healthz at http://${addr}/healthz within 10s." >&2
    journalctl --user -u "$UNIT_NAME" -n 30 --no-pager >&2 || true
    return 1
}

maybe_enable_linger() {
    if [[ "$ENABLE_LINGER" != true ]]; then
        return 0
    fi
    if ! command -v loginctl >/dev/null 2>&1; then
        return 0
    fi
    local cur=""
    cur="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || true)"
    if [[ "$cur" == "yes" ]]; then
        echo "[Remote MCP] loginctl linger is already enabled for $USER." >&2
        return 0
    fi
    if loginctl enable-linger "$USER" >/dev/null 2>&1; then
        echo "[Remote MCP] Enabled loginctl linger for $USER (service persists after SSH logout)." >&2
    else
        echo "[Remote MCP] Warning: could not enable linger automatically; run 'sudo loginctl enable-linger $USER' to keep the daemon running after SSH logout." >&2
    fi
}

render_unit() {
    local cfg_abs="$1"
    local log_abs="$2"
    local sock_val=""
    if [[ "$SSH_AUTH_SOCK_OPT" == "auto" ]]; then
        sock_val="${SSH_AUTH_SOCK:-}"
        if [[ -z "$sock_val" ]]; then
            echo "[Remote MCP] Warning: --ssh-auth-sock auto requested, but SSH_AUTH_SOCK is currently unset." >&2
        fi
    elif [[ -n "$SSH_AUTH_SOCK_OPT" ]]; then
        sock_val="$(expand_path "$SSH_AUTH_SOCK_OPT")"
    fi

    local exec_cmd
    exec_cmd="$(systemd_quote "$BIN_PATH") -config $(systemd_quote "$cfg_abs")"
    if [[ -n "$LISTEN_ADDR" ]]; then
        exec_cmd+=" -listen $(systemd_quote "$LISTEN_ADDR")"
    fi
    if [[ -n "$log_abs" ]]; then
        exec_cmd+=" -log-file $(systemd_quote "$log_abs")"
    fi
    if [[ "$LAZY" == true ]]; then
        exec_cmd+=" -lazy"
    fi
    if [[ "$GPU_POLL" == true ]]; then
        exec_cmd+=" -gpu-poll"
    fi

    mkdir -p "$UNIT_DIR"
    if [[ -n "$log_abs" ]]; then
        mkdir -p "$(dirname -- "$log_abs")"
        chmod 700 "$(dirname -- "$log_abs")" 2>/dev/null || true
    fi

    local stage_unit="$UNIT_DIR/.${UNIT_NAME}.$$"
    trap 'rm -f -- "${stage_unit:-}"' RETURN
    {
        echo "# Generated by $SCRIPT_DIR/install-linux.sh"
        echo "[Unit]"
        echo "Description=Remote MCP Go Daemon ($SERVICE_NAME)"
        echo "After=network-online.target"
        echo "Wants=network-online.target"
        echo ""
        echo "[Service]"
        echo "Type=simple"
        echo "WorkingDirectory=${SCRIPT_DIR//%/%%}"
        if [[ -n "$sock_val" ]]; then
            echo "Environment=$(systemd_quote "SSH_AUTH_SOCK=$sock_val")"
        fi
        echo "ExecStart=$exec_cmd"
        echo "ExecReload=/bin/kill -HUP \$MAINPID"
        echo "KillSignal=SIGTERM"
        echo "TimeoutStopSec=15"
        echo "Restart=on-failure"
        echo "RestartSec=3"
        echo ""
        echo "[Install]"
        echo "WantedBy=default.target"
    } > "$stage_unit"
    chmod 600 "$stage_unit"
    mv -f -- "$stage_unit" "$UNIT_PATH"
    echo "[Remote MCP] Installed systemd user unit: $UNIT_PATH" >&2
}

case "$CMD" in
    build)
        build_binaries
        ;;
    install)
        require_systemd_user
        CFG_ABS="$(expand_path "$CONFIG_PATH")"
        if [[ ! -f "$CFG_ABS" ]]; then
            echo "Error: configuration file not found: $CFG_ABS" >&2
            echo "Hint: cp \"$SCRIPT_DIR/config.example.toml\" \"$SCRIPT_DIR/config.toml\" and edit it, or pass --config <path>." >&2
            exit 1
        fi
        if [[ "$DO_BUILD" == true || ! -x "$BIN_PATH" ]]; then
            build_binaries
        fi
        LOG_ABS=""
        if [[ -n "$LOG_FILE" ]]; then
            LOG_ABS="$(expand_path "$LOG_FILE")"
        fi
        render_unit "$CFG_ABS" "$LOG_ABS"
        systemctl --user daemon-reload
        systemctl --user enable "$UNIT_NAME" >/dev/null
        systemctl --user restart "$UNIT_NAME"
        maybe_enable_linger
        ADDR="$(detect_listen_addr "$CFG_ABS")"
        wait_healthz "$ADDR"
        if [[ -n "$INSTALL_CLIENT" ]]; then
            CLIENT_ARGS=(-config "$CFG_ABS" -install-client "$INSTALL_CLIENT")
            if [[ -n "$LISTEN_ADDR" ]]; then
                CLIENT_ARGS+=(-listen "$LISTEN_ADDR")
            fi
            "$BIN_PATH" "${CLIENT_ARGS[@]}"
        fi
        echo "[Remote MCP] Service '$UNIT_NAME' is active. MCP endpoint: http://${ADDR}/mcp" >&2
        ;;
    uninstall)
        require_systemd_user
        systemctl --user disable --now "$UNIT_NAME" >/dev/null 2>&1 || true
        if [[ -f "$UNIT_PATH" ]]; then
            rm -f -- "$UNIT_PATH"
            echo "[Remote MCP] Removed $UNIT_PATH" >&2
        fi
        systemctl --user daemon-reload
        systemctl --user reset-failed "$UNIT_NAME" >/dev/null 2>&1 || true
        echo "[Remote MCP] Uninstalled '$UNIT_NAME'." >&2
        ;;
    status)
        require_systemd_user
        systemctl --user status "$UNIT_NAME" --no-pager || true
        ADDR="$(detect_unit_listen_addr)"
        if out="$(probe_healthz_once "$ADDR")"; then
            echo "Health check OK (http://${ADDR}/healthz): $out"
        else
            echo "Health check FAILED (http://${ADDR}/healthz)" >&2
            exit 1
        fi
        ;;
    reload)
        require_systemd_user
        systemctl --user reload "$UNIT_NAME"
        echo "[Remote MCP] Sent SIGHUP reload to '$UNIT_NAME'." >&2
        ;;
    restart)
        require_systemd_user
        if [[ "$DO_BUILD" == true || ! -x "$BIN_PATH" ]]; then
            build_binaries
        fi
        systemctl --user restart "$UNIT_NAME"
        ADDR="$(detect_unit_listen_addr)"
        wait_healthz "$ADDR"
        ;;
    logs)
        require_systemd_user
        if [[ "$FOLLOW_LOGS" == true ]]; then
            exec journalctl --user -u "$UNIT_NAME" -f
        else
            exec journalctl --user -u "$UNIT_NAME" -n 50 --no-pager
        fi
        ;;
esac
