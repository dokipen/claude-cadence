#!/usr/bin/env bash
set -euo pipefail

# agentd interactive installer
# Installs the agent service as a system daemon using launchd (macOS) or systemd (Linux).

LABEL="com.cadence.agentd"
CLEANUP_LABEL="com.cadence.agentd-cleanup"
BINARY_NAME="agentd"
CLEANUP_BINARY_NAME="agentd-cleanup"
DEFAULT_ROOT_DIR="/var/lib/agentd"
DEFAULT_CONFIG_DIR=""
DEFAULT_LOG_DIR=""
INSTALL_DIR="/usr/local/bin"
DAEMON_PATH=""

FORCE="false"

# --- Helpers ---

info()  { printf "\033[1;34m==>\033[0m %s\n" "$1"; }
warn()  { printf "\033[1;33mWarning:\033[0m %s\n" "$1"; }
error() { printf "\033[1;31mError:\033[0m %s\n" "$1" >&2; exit 1; }

prompt() {
    local var_name="$1" prompt_text="$2" default="$3"
    local value
    printf "%s [%s]: " "$prompt_text" "$default"
    read -r value
    printf -v "$var_name" '%s' "${value:-$default}"
}

validate_username() {
    local name="$1"
    if [[ ! "$name" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]]; then
        error "Invalid username '$name'. Must match [a-z_][a-z0-9_-]{0,31}."
    fi
}

SCRIPT_DIR_LIB="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib-sessions.sh
source "$SCRIPT_DIR_LIB/lib-sessions.sh"

# Refuse to replace a running agentd while it has live sessions (unless --force).
check_live_sessions() {
    local os="$1"
    local config_path="$AGENTD_CONFIG_DIR/config.yaml"
    # Fresh install: nothing running, nothing to protect.
    [[ -e "$INSTALL_DIR/$BINARY_NAME" ]] || return 0
    local sudo_arg="sudo" live status=0
    [[ "$os" == "darwin" ]] && sudo_arg=""
    live="$(live_sessions "$config_path" "$sudo_arg")" || status=$?
    guard_live_sessions "$FORCE" "this host" "$live" "$status"
}

confirm() {
    local response
    printf "%s [y/N]: " "$1"
    read -r response
    [[ "$response" =~ ^[Yy]$ ]]
}

# --- Platform detection ---

detect_os() {
    case "$(uname -s)" in
        Darwin) echo "darwin" ;;
        Linux)  echo "linux" ;;
        *)      error "Unsupported operating system: $(uname -s)" ;;
    esac
}

# --- Prerequisite checks ---

check_prerequisites() {
    info "Checking prerequisites..."
    local missing=()

    command -v git >/dev/null 2>&1 || missing+=("git")

    if [[ ${#missing[@]} -gt 0 ]]; then
        error "Required tools not found: ${missing[*]}. Please install them and re-run."
    fi

    command -v vault >/dev/null 2>&1 || warn "vault CLI not found (optional, needed for private repos)"

    info "Prerequisites satisfied."
}

# --- gh detection ---

detect_gh_dir() {
    if command -v gh >/dev/null 2>&1; then
        dirname "$(command -v gh)"
    else
        warn "gh CLI not found — launchd PATH will use system defaults only"
        warn "Install gh (https://cli.github.com) and re-run to enable gh credential helper support"
        echo ""
    fi
}

# --- User management ---

setup_user() {
    local os="$1"
    prompt AGENTD_USER "User to run the service as" "$(whoami)"
    validate_username "$AGENTD_USER"

    if ! id "$AGENTD_USER" >/dev/null 2>&1; then
        info "User '$AGENTD_USER' does not exist."
        if confirm "Create system user '$AGENTD_USER'?"; then
            if [[ "$os" == "darwin" ]]; then
                # Find next available UID above 500 (system range).
                local next_uid
                next_uid=$(dscl . -list /Users UniqueID | awk '{if ($2 >= 500) max=$2} END {print max+1}')
                sudo dscl . -create "/Users/$AGENTD_USER"
                sudo dscl . -create "/Users/$AGENTD_USER" UniqueID "$next_uid"
                sudo dscl . -create "/Users/$AGENTD_USER" PrimaryGroupID 20
                sudo dscl . -create "/Users/$AGENTD_USER" UserShell /usr/bin/false
                sudo dscl . -create "/Users/$AGENTD_USER" NFSHomeDirectory "/var/empty"
                sudo dscl . -create "/Users/$AGENTD_USER" RealName "agentd service"
                info "Created user '$AGENTD_USER' (UID=$next_uid) on macOS."
            else
                sudo useradd --system --shell /usr/bin/false --create-home "$AGENTD_USER"
                info "Created system user '$AGENTD_USER'."
            fi
        else
            error "User '$AGENTD_USER' does not exist. Aborting."
        fi
    fi

    AGENTD_GROUP="$(id -gn "$AGENTD_USER")"
}

# --- Directory setup ---

setup_directories() {
    local os="$1"

    if [[ "$os" == "darwin" ]]; then
        DEFAULT_CONFIG_DIR="$HOME/.config/agentd"
        DEFAULT_LOG_DIR="$HOME/Library/Logs/agentd"
    else
        DEFAULT_CONFIG_DIR="/etc/agentd"
        DEFAULT_LOG_DIR="/var/log/agentd"
    fi

    prompt AGENTD_ROOT_DIR "Root directory for repos and worktrees" "$DEFAULT_ROOT_DIR"
    prompt AGENTD_CONFIG_DIR "Config directory" "$DEFAULT_CONFIG_DIR"
    prompt AGENTD_LOG_DIR "Log directory" "$DEFAULT_LOG_DIR"
    validate_yaml_string "$AGENTD_LOG_DIR" "log.path"

    info "Creating directories..."
    sudo mkdir -p "$AGENTD_ROOT_DIR/repos" "$AGENTD_ROOT_DIR/worktrees"
    sudo chown -R "$AGENTD_USER:$AGENTD_GROUP" "$AGENTD_ROOT_DIR"

    sudo mkdir -p "$AGENTD_CONFIG_DIR"
    sudo mkdir -p "$AGENTD_LOG_DIR"
    sudo chown "$AGENTD_USER:$AGENTD_GROUP" "$AGENTD_CONFIG_DIR" "$AGENTD_LOG_DIR"
}

# --- Hub configuration ---

validate_yaml_string() {
    local value="$1" field="$2"
    if [[ "$value" == *'"'* || "$value" == *$'\n'* ]]; then
        error "$field must not contain double-quotes or newlines"
    fi
}

setup_hub() {
    echo
    info "Hub configuration (optional — connects this agent to an agent-hub)"
    if confirm "Connect this agent to an agent-hub?"; then
        prompt HUB_URL "Hub WebSocket URL" "wss://cadence.whatisbackdoor.com/ws/agent"
        validate_yaml_string "$HUB_URL" "hub.url"
        prompt HUB_NAME "Agent name (identifier for this machine)" "$(hostname -s)"
        validate_yaml_string "$HUB_NAME" "hub.name"
        printf "Hub agent token (input hidden): "
        read -rs HUB_AGENT_TOKEN
        echo
        # Strip any accidentally-captured newlines (e.g. from terminal paste).
        HUB_AGENT_TOKEN="${HUB_AGENT_TOKEN//$'\n'/}"
        HUB_AGENT_TOKEN="${HUB_AGENT_TOKEN//$'\r'/}"
        if [[ -z "$HUB_AGENT_TOKEN" ]]; then
            warn "No hub token provided. The plist EnvironmentVariables will have an empty token; update it before starting the service."
        fi
    else
        HUB_URL=""
        HUB_NAME=""
        HUB_AGENT_TOKEN=""
    fi
}

# Returns 0 if the IP is private or link-local: RFC 1918, 169.254/16, IPv6
# ULA (fc00::/7) or link-local (fe80::/10).
is_lan_ip() {
    local ip
    ip="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
    [[ "$ip" =~ ^10\.[0-9]+\.[0-9]+\.[0-9]+$ ]]                    && return 0
    [[ "$ip" =~ ^172\.(1[6-9]|2[0-9]|3[01])\.[0-9]+\.[0-9]+$ ]]    && return 0
    [[ "$ip" =~ ^192\.168\.[0-9]+\.[0-9]+$ ]]                      && return 0
    [[ "$ip" =~ ^169\.254\.[0-9]+\.[0-9]+$ ]]                      && return 0
    [[ "$ip" =~ ^f[cd][0-9a-f]{0,2}: ]]                            && return 0
    [[ "$ip" =~ ^fe[89ab][0-9a-f]: ]]                              && return 0
    return 1
}

# Print a host's addresses, one per line (nothing if it doesn't resolve).
resolve_with_dscacheutil() { # macOS
    dscacheutil -q host -a name "$1" 2>/dev/null |
        awk '$1 == "ip_address:" || $1 == "ipv6_address:" { print $2 }'
}
resolve_with_getent() { # Linux
    getent ahosts -- "$1" 2>/dev/null | awk '{ print $1 }' | sort -u
}
resolve_host_ips() {
    local host="$1"
    [[ "$host" != -* ]] || return 0
    if command -v dscacheutil >/dev/null 2>&1; then
        resolve_with_dscacheutil "$host"
    elif command -v getent >/dev/null 2>&1; then
        resolve_with_getent "$host"
    fi
}

# Returns 0 if the URL points to a LAN/internal host: an internal TLD, or a
# host that is or resolves to a private address. A public-looking hostname can
# resolve to a LAN address on the home network (split DNS), and macOS still
# blocks it without the Local Network permission (#801).
is_lan_url() {
    local url="$1" host
    host="${url#*://}"
    host="${host%%/*}"
    host="${host##*@}"
    if [[ "$host" == \[*\]* ]]; then
        host="${host#\[}"
        host="${host%%\]*}"
    else
        host="${host%%:*}"
    fi
    [[ -n "$host" ]] || return 1
    # Common internal/private TLD suffixes
    [[ "$host" =~ \.(local|internal|lan|home|localdomain|corp)$ ]] && return 0
    is_lan_ip "$host" && return 0
    local ip
    while IFS= read -r ip; do
        [[ -n "$ip" ]] && is_lan_ip "$ip" && return 0
    done < <(resolve_host_ips "$host")
    return 1
}

# --- Config generation ---

DEFAULT_PROFILE_REPO="https://github.com/dokipen/claude-cadence.git"

# The repo for the default profile, from a git remote URL: an https:// URL
# with any user:token@ removed (config.yaml is not a secret store), else
# upstream. SSH URLs fall back too: agentd clones over HTTPS without keys.
profile_repo_url() {
    local url="$1"
    if [[ "$url" =~ ^https://[^[:space:][:cntrl:]\"\\]+$ ]]; then
        url="$(printf '%s' "$url" | sed -E 's#^https://[^/@]*@#https://#')"
        printf '%s' "$url"
    else
        printf '%s' "$DEFAULT_PROFILE_REPO"
    fi
}

# The default profile's repo: the origin of the clone this installer runs from.
default_profile_repo() {
    local repo_root url
    repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
    url="$(git -C "$repo_root" remote get-url origin 2>/dev/null || true)"
    profile_repo_url "$url"
}

generate_config() {
    local os="$1"
    local config_path="$AGENTD_CONFIG_DIR/config.yaml"

    if [[ -f "$config_path" ]]; then
        warn "Config already exists at $config_path"
        if ! confirm "Overwrite?"; then
            info "Keeping existing config."
            # Configs from older installers have no profiles (#801).
            if grep -qE '^profiles:[[:space:]]*\{\}' "$config_path"; then
                warn "$config_path has no profiles (profiles: {}). agentd will not start until you add one."
            fi
            return
        fi
    fi

    info "Generating config at $config_path..."
    cat > "$config_path" <<EOF
# agentd configuration — generated by install.sh

root_dir: "$AGENTD_ROOT_DIR"

log:
  level: "info"
  format: "json"
EOF

    if [[ "$os" == "darwin" ]]; then
        cat >> "$config_path" <<EOF
  path: "$AGENTD_LOG_DIR/agentd.log"
EOF
    fi

    # agentd refuses to start with no profiles, and launchd/systemd would then
    # restart it forever (#801). Start with a shell profile on this clone's repo.
    local repo_url
    repo_url="$(default_profile_repo)"
    cat >> "$config_path" <<EOF

# Agent profiles. agentd needs at least one; add your agent profiles here
# (see config.example.yaml). The shell profile gives anyone who can start
# sessions on this agentd (through the hub, if connected) a login shell as
# this user. Remove it once you have another profile if you don't want that.
profiles:
  shell:
    type: shell
    repo: "$repo_url"
    command: "bash -l"
    description: "Login shell in a worktree of claude-cadence"
EOF

    if [[ -n "$HUB_URL" ]]; then
        cat >> "$config_path" <<EOF

# agent-hub connection
hub:
  url: "$HUB_URL"
  name: "$HUB_NAME"
  token_env_var: "HUB_AGENT_TOKEN"
  reconnect_interval: "5s"
EOF
        info "Hub config written (url=$HUB_URL, name=$HUB_NAME)"
    fi

    info "Config written to $config_path"
    CONFIG_WRITTEN="true"
}

# --- Binary installation ---

install_binary() {
    local script_dir
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    local service_dir
    service_dir="$(cd "$script_dir/.." && pwd)"

    sudo mkdir -p "$INSTALL_DIR"

    if [[ -f "$service_dir/agentd" ]]; then
        info "Installing pre-built binary to $INSTALL_DIR/$BINARY_NAME..."
    elif command -v go >/dev/null 2>&1 && [[ -f "$service_dir/go.mod" ]]; then
        info "Building agentd from source..."
        local hub_pkg="github.com/dokipen/claude-cadence/services/agents/internal/hub"
        (cd "$service_dir" && go build -ldflags "-X $hub_pkg.Version=$(git describe --tags --always --dirty 2>/dev/null || echo dev) -X $hub_pkg.CommitTime=$(git log -1 --format=%cI 2>/dev/null)" -o agentd ./cmd/agentd)
    else
        error "No agentd binary found and Go is not installed. Build first with 'make build'."
    fi

    # Copy to a temp name, then rename: never write the live file in place.
    # The running agentd and its PTY holders (`agentd __pty-holder`) execute
    # it. Linux refuses the write (ETXTBSY), and on macOS it invalidates the
    # code signature, so the next exec of that inode is SIGKILLed.
    # mktemp: an unpredictable name, so a planted symlink can't redirect the
    # root-owned copy when $INSTALL_DIR is writable by others.
    local tmp_bin
    tmp_bin="$(sudo mktemp "$INSTALL_DIR/.$BINARY_NAME.new.XXXXXX")" || error "Cannot create a temp file in $INSTALL_DIR."
    if ! { sudo cp "$service_dir/agentd" "$tmp_bin" && sudo chmod 755 "$tmp_bin" &&
        sudo mv -f "$tmp_bin" "$INSTALL_DIR/$BINARY_NAME"; }; then
        sudo rm -f "$tmp_bin"
        error "Failed to install $INSTALL_DIR/$BINARY_NAME."
    fi
    info "Binary installed to $INSTALL_DIR/$BINARY_NAME"
}

install_cleanup_binary() {
    local script_dir
    script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
    local plugin_scripts_dir
    # services/agents/install -> repo root is three levels up.
    local expected_scripts_dir="$script_dir/../../../skills/project-ops/scripts"
    plugin_scripts_dir="$(cd "$expected_scripts_dir" && pwd)" || plugin_scripts_dir=""
    local src_script="${plugin_scripts_dir:+$plugin_scripts_dir/cleanup-worktrees-scheduled.sh}"

    if [[ -n "$src_script" && -f "$src_script" ]]; then
        info "Installing cleanup script to $INSTALL_DIR/$CLEANUP_BINARY_NAME..."
        sudo cp "$src_script" "$INSTALL_DIR/$CLEANUP_BINARY_NAME"
    else
        error "Cleanup script not found (looked in: $expected_scripts_dir). Ensure you are running install.sh from the claude-cadence repo."
    fi

    sudo chmod 755 "$INSTALL_DIR/$CLEANUP_BINARY_NAME"
    info "Cleanup script installed to $INSTALL_DIR/$CLEANUP_BINARY_NAME"
}

# --- Template rendering ---

sed_escape() {
    # Escape characters special to sed replacement strings.
    printf '%s' "$1" | sed 's/[&/|\\]/\\&/g'
}

xml_encode() {
    # XML-encode all five predefined XML entities.
    # & must be encoded first to avoid double-encoding the ampersand in subsequent replacements.
    # The '"'"' sequence embeds a literal single-quote inside a single-quoted sed expression.
    printf '%s' "$1" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g; s/'"'"'/\&apos;/g; s/"/\&quot;/g'
}

render_template() {
    local template="$1" output="$2" use_xml="${3:-false}"
    local binary_path cleanup_script_path config_path env_path user group root_dir log_dir daemon_path
    if [[ "$use_xml" == "true" ]]; then
        binary_path=$(xml_encode "$INSTALL_DIR/$BINARY_NAME")
        cleanup_script_path=$(xml_encode "$INSTALL_DIR/$CLEANUP_BINARY_NAME")
        config_path=$(xml_encode "$AGENTD_CONFIG_DIR/config.yaml")
        env_path=$(xml_encode "$AGENTD_CONFIG_DIR/env")
        user=$(xml_encode "$AGENTD_USER")
        group=$(xml_encode "$AGENTD_GROUP")
        root_dir=$(xml_encode "$AGENTD_ROOT_DIR")
        log_dir=$(xml_encode "$AGENTD_LOG_DIR")
        daemon_path=$(xml_encode "$DAEMON_PATH")
    else
        binary_path="$INSTALL_DIR/$BINARY_NAME"
        cleanup_script_path="$INSTALL_DIR/$CLEANUP_BINARY_NAME"
        config_path="$AGENTD_CONFIG_DIR/config.yaml"
        env_path="$AGENTD_CONFIG_DIR/env"
        user="$AGENTD_USER"
        group="$AGENTD_GROUP"
        root_dir="$AGENTD_ROOT_DIR"
        log_dir="$AGENTD_LOG_DIR"
        daemon_path="$DAEMON_PATH"
    fi
    sed \
        -e "s|__BINARY_PATH__|$(sed_escape "$binary_path")|g" \
        -e "s|__CLEANUP_SCRIPT_PATH__|$(sed_escape "$cleanup_script_path")|g" \
        -e "s|__CONFIG_PATH__|$(sed_escape "$config_path")|g" \
        -e "s|__ENV_PATH__|$(sed_escape "$env_path")|g" \
        -e "s|__USER__|$(sed_escape "$user")|g" \
        -e "s|__GROUP__|$(sed_escape "$group")|g" \
        -e "s|__ROOT_DIR__|$(sed_escape "$root_dir")|g" \
        -e "s|__LOG_DIR__|$(sed_escape "$log_dir")|g" \
        -e "s|__DAEMON_PATH__|$(sed_escape "$daemon_path")|g" \
        -e "s|__HUB_AGENT_TOKEN__|$(sed_escape "$(xml_encode "${HUB_AGENT_TOKEN:-}")")|g" \
        "$template" > "$output"
}

# --- Service installation ---

install_launchd() {
    local script_dir
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    local plist_tmpl="$script_dir/agentd.plist.tmpl"
    local plist_dest="$HOME/Library/LaunchAgents/$LABEL.plist"

    if [[ ! -f "$plist_tmpl" ]]; then
        error "launchd template not found: $plist_tmpl"
    fi

    local gh_dir sys_path
    gh_dir="$(detect_gh_dir)"
    sys_path="/usr/bin:/bin:/usr/sbin:/sbin"
    if [[ -n "$gh_dir" ]]; then
        DAEMON_PATH="$gh_dir:$sys_path"
    else
        DAEMON_PATH="$sys_path"
    fi

    info "Installing launchd service..."
    mkdir -p "$HOME/Library/LaunchAgents"
    render_template "$plist_tmpl" "$plist_dest" "true"
    chmod 600 "$plist_dest"

    # Unload if already loaded, ignore errors.
    launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true

    launchctl bootstrap "gui/$(id -u)" "$plist_dest"
    info "launchd service installed and started."
}

install_systemd() {
    local script_dir
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    local unit_tmpl="$script_dir/agentd.service.tmpl"
    local unit_dest="/etc/systemd/system/agentd.service"

    if [[ ! -f "$unit_tmpl" ]]; then
        error "systemd template not found: $unit_tmpl"
    fi

    info "Installing systemd service..."
    local rendered
    rendered="$(mktemp)"
    render_template "$unit_tmpl" "$rendered"
    sudo cp "$rendered" "$unit_dest"
    rm -f "$rendered"

    # Reload BEFORE any restart: systemd stops a unit with the definition it has
    # loaded, so this is what makes the restart below use KillMode=process and
    # spare session children even on a host whose old unit lacked it (#701).
    sudo systemctl daemon-reload
    sudo systemctl enable agentd
    if systemctl is-active --quiet agentd; then
        # `start` is a no-op on a running service and would keep the old binary.
        sudo systemctl restart agentd
        info "systemd service installed, enabled, and restarted."
    else
        sudo systemctl start agentd
        info "systemd service installed, enabled, and started."
    fi
}

# --- Cleanup service installation ---

install_cleanup_launchd() {
    local script_dir
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    local plist_tmpl="$script_dir/com.cadence.agentd-cleanup.plist.tmpl"
    local plist_dest="$HOME/Library/LaunchAgents/$CLEANUP_LABEL.plist"

    if [[ ! -f "$plist_tmpl" ]]; then
        error "launchd cleanup template not found: $plist_tmpl"
    fi

    info "Installing launchd cleanup timer..."
    mkdir -p "$HOME/Library/LaunchAgents"
    render_template "$plist_tmpl" "$plist_dest" "true"
    chmod 600 "$plist_dest"

    launchctl bootout "gui/$(id -u)/$CLEANUP_LABEL" 2>/dev/null || true
    launchctl bootstrap "gui/$(id -u)" "$plist_dest"
    info "launchd cleanup timer installed and loaded."
}

install_cleanup_systemd() {
    local script_dir
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    local service_tmpl="$script_dir/agentd-cleanup.service.tmpl"
    local timer_tmpl="$script_dir/agentd-cleanup.timer.tmpl"
    local service_dest="/etc/systemd/system/agentd-cleanup.service"
    local timer_dest="/etc/systemd/system/agentd-cleanup.timer"

    if [[ ! -f "$service_tmpl" ]]; then
        error "systemd cleanup service template not found: $service_tmpl"
    fi
    if [[ ! -f "$timer_tmpl" ]]; then
        error "systemd cleanup timer template not found: $timer_tmpl"
    fi

    info "Installing systemd cleanup timer..."
    local rendered_service rendered_timer
    rendered_service="$(mktemp)"
    rendered_timer="$(mktemp)"
    render_template "$service_tmpl" "$rendered_service"
    render_template "$timer_tmpl" "$rendered_timer"
    sudo cp "$rendered_service" "$service_dest"
    sudo cp "$rendered_timer" "$timer_dest"
    rm -f "$rendered_service" "$rendered_timer"

    sudo systemctl daemon-reload
    sudo systemctl enable agentd-cleanup.timer
    sudo systemctl start agentd-cleanup.timer
    info "systemd cleanup timer installed, enabled, and started."
}

# --- Health check ---

# Asks the service manager, not the process table: every session's PTY holder
# is `agentd __pty-holder` (comm `agentd`) and outlives a stopped or
# crash-looping agentd, so `pgrep -x agentd` would pass with no service up (#796).
service_running() {
    local os="$1"
    case "$os" in
        darwin)
            local job
            job="$(launchctl print "gui/$(id -u)/$LABEL" 2>/dev/null || true)"
            grep -qE '^[[:space:]]*pid = [0-9]+' <<< "$job"
            ;;
        linux)
            local main_pid
            systemctl is-active --quiet agentd || return 1
            # `MainPID=N`; parsed here because `--value` needs systemd >= 230.
            main_pid="$(systemctl show -p MainPID agentd 2>/dev/null || true)"
            main_pid="${main_pid#MainPID=}"
            [[ "$main_pid" =~ ^[0-9]+$ && "$main_pid" != "0" ]]
            ;;
        *) return 1 ;;
    esac
}

health_check() {
    local os="$1"
    info "Waiting for service to start..."
    local retries=10
    while [[ $retries -gt 0 ]]; do
        if service_running "$os"; then
            info "Service is running."
            return 0
        fi
        retries=$((retries - 1))
        sleep 1
    done

    warn "Could not verify service health. Check logs at $AGENTD_LOG_DIR/"
    return 1
}

# --- Main ---

main() {
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --force) FORCE="true"; shift ;;
            -h|--help)
                echo "Usage: $(basename "$0") [--force]"
                echo "  --force  Proceed even if live sessions without a PTY holder exist (the restart"
                echo "           closes their terminal; Claude Code exits). Sessions with a live holder"
                echo "           keep running and never block."
                exit 0
                ;;
            *) error "Unknown argument: $1" ;;
        esac
    done

    info "agentd installer"
    echo

    local os
    os="$(detect_os)"
    info "Detected platform: $os"

    check_prerequisites
    setup_user "$os"

    setup_directories "$os"
    check_live_sessions "$os"
    setup_hub
    install_binary
    install_cleanup_binary
    generate_config "$os"

    case "$os" in
        darwin)
            install_launchd
            install_cleanup_launchd
            ;;
        linux)
            install_systemd
            install_cleanup_systemd
            ;;
    esac

    health_check "$os" || true

    if [[ "$os" == "darwin" && -n "$HUB_URL" ]] && is_lan_url "$HUB_URL"; then
        echo
        warn "macOS Local Network permission may be required"
        info "macOS may silently block launchd agents from reaching LAN hosts."
        info "If the hub connection fails (\"no route to host\" in logs), open:"
        info "  System Settings > Privacy & Security > Local Network"
        info "and enable access for agentd (it may appear as 'a.out' in the list)."
    fi

    echo
    info "Installation complete!"
    info "Config: $AGENTD_CONFIG_DIR/config.yaml"
    info "Binary: $INSTALL_DIR/$BINARY_NAME"
    info "Root:   $AGENTD_ROOT_DIR"
    echo
    info "Next steps:"
    info "  1. Edit $AGENTD_CONFIG_DIR/config.yaml to add agent profiles"
    if [[ "${CONFIG_WRITTEN:-}" == "true" ]]; then
        info "     The generated 'shell' profile gives anyone who can start sessions here"
        info "     (via the hub, if connected) a login shell as $AGENTD_USER; remove it if unwanted."
    fi
    local next_step=2
    if [[ -n "$HUB_URL" ]]; then
        if [[ "$os" == "darwin" ]]; then
            info "  $next_step. To rotate the hub token, edit ~/Library/LaunchAgents/$LABEL.plist and reload the service."
        else
            info "  $next_step. To rotate the hub token, edit /etc/agentd/env and restart the service."
        fi
        next_step=$((next_step + 1))
    fi
    info "  $next_step. Restart the service after config changes:"
    if [[ "$os" == "darwin" ]]; then
        info "     launchctl kickstart -k gui/$(id -u)/$LABEL"
    else
        info "     sudo systemctl restart agentd"
    fi
}

# Sourcing (test-install.sh) defines the functions without running the installer.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
