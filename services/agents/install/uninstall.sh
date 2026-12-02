#!/usr/bin/env bash
set -euo pipefail

# agentd uninstaller
# Stops and removes the agent service, binary, and optionally data.

LABEL="com.cadence.agentd"
CLEANUP_LABEL="com.cadence.agentd-cleanup"
BINARY_NAME="agentd"
CLEANUP_BINARY_NAME="agentd-cleanup"
INSTALL_DIR="/usr/local/bin"

# --- Helpers ---

info()  { printf "\033[1;34m==>\033[0m %s\n" "$1"; }
warn()  { printf "\033[1;33mWarning:\033[0m %s\n" "$1"; }
error() { printf "\033[1;31mError:\033[0m %s\n" "$1" >&2; exit 1; }

confirm() {
    local response
    printf "%s [y/N]: " "$1"
    read -r response
    [[ "$response" =~ ^[Yy]$ ]]
}

detect_os() {
    case "$(uname -s)" in
        Darwin) echo "darwin" ;;
        Linux)  echo "linux" ;;
        *)      error "Unsupported operating system: $(uname -s)" ;;
    esac
}

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=lib-sessions.sh
source "$SCRIPT_DIR/lib-sessions.sh"

# --- Live sessions ---
# Stopping the service no longer ends sessions (#701: KillMode=process on
# systemd; launchd never reached them), so uninstall decides explicitly.

# session_pids <live_sessions-output> — the "pid N" of each line.
session_pids() {
    printf '%s\n' "$1" | sed -n 's/.*, pid \([0-9][0-9]*\))$/\1/p'
}

# terminate_sessions <use_sudo> <pid...> — each pid is a session's PTY child,
# which leads its own session and process group, so signal the whole group:
# TERM, then KILL whatever is left after a grace period.
terminate_sessions() {
    local use_sudo="$1" pid alive
    shift
    _sig() { if [[ "$use_sudo" == "sudo" ]]; then sudo kill "$@"; else kill "$@"; fi; }
    for pid in "$@"; do
        _sig -TERM -- "-$pid" 2>/dev/null || _sig -TERM "$pid" 2>/dev/null || true
    done
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        alive=""
        for pid in "$@"; do
            if _sig -0 "$pid" 2>/dev/null; then alive="$alive $pid"; fi
        done
        [[ -z "$alive" ]] && break
        sleep 0.5
    done
    for pid in $alive; do
        warn "Session process $pid ignored SIGTERM; sending SIGKILL."
        _sig -KILL -- "-$pid" 2>/dev/null || _sig -KILL "$pid" 2>/dev/null || true
    done
}

# handle_live_sessions <os> — run before the service is stopped, while the
# config and the persisted session files still exist.
handle_live_sessions() {
    local os="$1" config use_sudo live status=0
    if [[ "$os" == "darwin" ]]; then
        config="${AGENTD_CONFIG:-$HOME/.config/agentd/config.yaml}"
        use_sudo=""
    else
        config="${AGENTD_CONFIG:-/etc/agentd/config.yaml}"
        use_sudo="sudo"
    fi
    live="$(live_sessions "$config" "$use_sudo")" || status=$?
    if [[ "$status" -ne 0 ]]; then
        warn "Could not check for live agent sessions (config $config, status $status). Any running sessions will keep running after uninstall; set AGENTD_CONFIG if the config lives elsewhere."
        return 0
    fi
    [[ -z "$live" ]] && return 0

    local -a pids
    read -r -a pids <<< "$(session_pids "$live" | tr '\n' ' ')"
    warn "${#pids[@]} live agent session(s) found. Stopping the service does not end them:"
    printf '%s\n' "$live" | sed 's/^/    /' >&2
    if confirm "Terminate these sessions?"; then
        terminate_sessions "$use_sudo" "${pids[@]}"
        info "Sessions terminated."
    else
        warn "Leaving the sessions running. To end one later: ${use_sudo:+sudo }kill -TERM -- -<pid>"
    fi
}

# --- Service removal ---

remove_launchd() {
    local plist="$HOME/Library/LaunchAgents/$LABEL.plist"

    if [[ -f "$plist" ]]; then
        info "Stopping and removing launchd service..."
        launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
        rm -f "$plist"
        info "launchd service removed."
    else
        info "No launchd service found."
    fi

    local cleanup_plist="$HOME/Library/LaunchAgents/$CLEANUP_LABEL.plist"
    if [[ -f "$cleanup_plist" ]]; then
        info "Removing launchd cleanup timer..."
        launchctl bootout "gui/$(id -u)/$CLEANUP_LABEL" 2>/dev/null || true
        rm -f "$cleanup_plist"
        info "launchd cleanup timer removed."
    fi
}

remove_systemd() {
    local unit="/etc/systemd/system/agentd.service"

    if [[ -f "$unit" ]]; then
        info "Stopping and removing systemd service..."
        sudo systemctl stop agentd 2>/dev/null || true
        sudo systemctl disable agentd 2>/dev/null || true
        sudo rm -f "$unit"
        sudo systemctl daemon-reload
        info "systemd service removed."
    else
        info "No systemd service found."
    fi

    local cleanup_service="/etc/systemd/system/agentd-cleanup.service"
    local cleanup_timer="/etc/systemd/system/agentd-cleanup.timer"
    if [[ -f "$cleanup_timer" ]] || [[ -f "$cleanup_service" ]]; then
        info "Removing systemd cleanup timer..."
        sudo systemctl stop agentd-cleanup.timer 2>/dev/null || true
        sudo systemctl disable agentd-cleanup.timer 2>/dev/null || true
        sudo rm -f "$cleanup_service" "$cleanup_timer"
        sudo systemctl daemon-reload
        info "systemd cleanup timer removed."
    fi
}

# --- Binary removal ---

remove_binary() {
    local binary="$INSTALL_DIR/$BINARY_NAME"
    if [[ -f "$binary" ]]; then
        info "Removing binary $binary..."
        sudo rm -f "$binary"
        info "Binary removed."
    else
        info "No binary found at $binary."
    fi

    local cleanup_binary="$INSTALL_DIR/$CLEANUP_BINARY_NAME"
    if [[ -f "$cleanup_binary" ]]; then
        info "Removing cleanup script $cleanup_binary..."
        sudo rm -f "$cleanup_binary"
        info "Cleanup script removed."
    fi
}

# --- Data removal ---

remove_data() {
    echo
    warn "The following directories may contain agentd data:"

    local dirs=()
    [[ -d "/var/lib/agentd" ]] && dirs+=("/var/lib/agentd")
    [[ -d "$HOME/.config/agentd" ]] && dirs+=("$HOME/.config/agentd")
    [[ -d "/etc/agentd" ]] && dirs+=("/etc/agentd")
    [[ -d "$HOME/Library/Logs/agentd" ]] && dirs+=("$HOME/Library/Logs/agentd")
    [[ -d "/var/log/agentd" ]] && dirs+=("/var/log/agentd")

    if [[ ${#dirs[@]} -eq 0 ]]; then
        info "No data directories found."
        return
    fi

    for dir in "${dirs[@]}"; do
        echo "  - $dir"
    done
    echo

    if confirm "Remove these directories?"; then
        for dir in "${dirs[@]}"; do
            sudo rm -rf "$dir"
            info "Removed $dir"
        done
    else
        info "Data directories preserved."
    fi
}

# --- Main ---

main() {
    info "agentd uninstaller"
    echo

    local os
    os="$(detect_os)"

    handle_live_sessions "$os"

    case "$os" in
        darwin) remove_launchd ;;
        linux)  remove_systemd ;;
    esac

    remove_binary
    remove_data

    echo
    info "Uninstall complete."
}

main "$@"
